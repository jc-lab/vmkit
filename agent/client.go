package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/jc-lab/vmkit/internal/link"
	"github.com/jc-lab/vmkit/transport"
)

// Client is a connection to the agent of one guest. Calls may run at the
// same time.
type Client struct {
	sess *link.Session
	mux  *yamux.Session
	info Info
}

// Connect connects to a guest's agent, once.
func Connect(ctx context.Context, d transport.Dialer) (*Client, error) {
	ch, err := d.Dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", d, err)
	}
	c, err := NewClient(ctx, ch)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", d, err)
	}
	return c, nil
}

// NewClient connects over an open channel and takes ownership of it.
func NewClient(ctx context.Context, rw io.ReadWriteCloser) (*Client, error) {
	sess, err := link.Dial(ctx, rw)
	if err != nil {
		return nil, fmt.Errorf("the agent does not answer: %w", err)
	}
	mux, err := yamux.Client(sess, muxConfig())
	if err != nil {
		sess.Close()
		return nil, err
	}
	c := &Client{sess: sess, mux: mux}
	i, err := c.Info(ctx)
	if err == nil && i.Protocol != ProtocolVersion {
		err = fmt.Errorf("the agent (%s) speaks protocol %d, this vmkit %d: update the agent", i.Agent, i.Protocol, ProtocolVersion)
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	c.info = *i
	return c, nil
}

// Wait connects, retrying until the agent answers or ctx ends.
func Wait(ctx context.Context, d transport.Dialer) (*Client, error) {
	var last error
	for {
		try, cancel := context.WithTimeout(ctx, 5*time.Second)
		c, err := Connect(try, d)
		cancel()
		if err == nil {
			return c, nil
		}
		if ctx.Err() == nil || last == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			hint := ""
			if d.Kind() == transport.VirtioSerial {
				hint = "; this channel carries one connection at a time, another one may be open"
			}
			return nil, fmt.Errorf("%w (last error: %w%s)", ctx.Err(), last, hint)
		case <-time.After(time.Second):
		}
	}
}

// Close ends the connection. Commands started by it are stopped.
func (c *Client) Close() error {
	c.mux.Close()
	return c.sess.Close()
}

// Initial returns the guest information read when connecting.
func (c *Client) Initial() Info { return c.info }

// cancelTimeout is how long a canceled call may take to end.
const cancelTimeout = 2 * time.Second

func (c *Client) open(ctx context.Context, r request) (*chunks, func(), error) {
	st, err := c.mux.OpenStream()
	if err != nil {
		return nil, nil, err
	}
	finished := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		// yamux cannot end a read whose data stopped in the middle of a
		// message. The connection is broken then.
		t := time.AfterFunc(cancelTimeout, func() {
			select {
			case <-finished:
			default:
				c.sess.Close()
			}
		})
		st.SetDeadline(time.Now())
		st.Close()
		<-finished
		t.Stop()
	})
	ch := &chunks{rw: st}
	if err := ch.writeJSON(r); err != nil {
		close(finished)
		stop()
		st.Close()
		return nil, nil, ctxErr(ctx, err)
	}
	return ch, func() { close(finished); stop(); st.Close() }, nil
}

func ctxErr(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (c *Client) call(ctx context.Context, r request) (*response, error) {
	ch, done, err := c.open(ctx, r)
	if err != nil {
		return nil, err
	}
	defer done()
	var resp response
	if err := ch.readJSON(&resp); err != nil {
		return nil, ctxErr(ctx, err)
	}
	return &resp, resp.err()
}

// Info returns the guest's current state.
func (c *Client) Info(ctx context.Context) (*Info, error) {
	r, err := c.call(ctx, request{Op: "info"})
	if err != nil {
		return nil, err
	}
	if r.Info == nil {
		return nil, errors.New("agent protocol: no information")
	}
	return r.Info, nil
}

// IO connects a command's standard streams. Nil streams are discarded.
type IO struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Exec runs a command and returns its exit code. The error is about running
// it; a non-zero exit code is not an error. Ending ctx stops the command.
func (c *Client) Exec(ctx context.Context, r ExecRequest, s IO) (int, error) {
	r.Stdin = s.Stdin != nil
	ch, done, err := c.open(ctx, request{Op: "exec", Exec: &r})
	if err != nil {
		return -1, err
	}
	defer done()
	if s.Stdin != nil {
		go func() {
			io.Copy(sender{ch, chunkData}, s.Stdin)
			ch.write(chunkEnd, nil)
		}()
	}
	for {
		t, b, err := ch.read()
		if err != nil {
			return -1, ctxErr(ctx, fmt.Errorf("the connection ended while the command was running: %w", err))
		}
		switch t {
		case chunkStdout:
			if s.Stdout != nil {
				if _, err := s.Stdout.Write(b); err != nil {
					return -1, err
				}
			}
		case chunkStderr:
			if s.Stderr != nil {
				if _, err := s.Stderr.Write(b); err != nil {
					return -1, err
				}
			}
		case chunkExit:
			if len(b) != 4 {
				return -1, errors.New("agent protocol: bad exit code")
			}
			return int(int32(binary.LittleEndian.Uint32(b))), nil
		case chunkJSON:
			var resp response
			if err := json.Unmarshal(b, &resp); err != nil {
				return -1, err
			}
			return -1, resp.err()
		}
	}
}

// ExitError is a command that failed.
type ExitError struct {
	Code   int
	Output string
}

func (e *ExitError) Error() string {
	out := e.Output
	if len(out) > 2000 {
		out = "..." + out[len(out)-2000:]
	}
	return fmt.Sprintf("exit code %d (%#x): %s", e.Code, uint32(e.Code), out)
}

// Output runs a command and returns its combined output. A non-zero exit
// code is an [*ExitError].
func (c *Client) Output(ctx context.Context, r ExecRequest) (string, error) {
	var b bytes.Buffer
	code, err := c.Exec(ctx, r, IO{Stdout: &b, Stderr: &b})
	if err == nil && code != 0 {
		err = &ExitError{Code: code, Output: b.String()}
	}
	return b.String(), err
}

// Cmd runs a cmd.exe command line; see [Client.Output].
func (c *Client) Cmd(ctx context.Context, line string) (string, error) {
	return c.Output(ctx, ExecRequest{Shell: ShellCmd, Line: line})
}

// PowerShell runs a PowerShell script; see [Client.Output].
func (c *Client) PowerShell(ctx context.Context, script string) (string, error) {
	return c.Output(ctx, ExecRequest{Shell: ShellPowerShell, Line: script})
}

// Put writes a file of a known size (-1 = unknown) into the guest. The
// target appears only when it is complete.
func (c *Client) Put(ctx context.Context, src io.Reader, size int64, mtime time.Time, path string) error {
	return c.send(ctx, request{Op: "put", File: &fileRequest{Path: path, Size: size, MTime: mtime}}, func(w io.Writer) error {
		_, err := io.Copy(w, src)
		return err
	})
}

func (c *Client) send(ctx context.Context, r request, body func(io.Writer) error) error {
	ch, done, err := c.open(ctx, r)
	if err != nil {
		return err
	}
	defer done()
	if err := body(sender{ch, chunkData}); err != nil {
		return ctxErr(ctx, err)
	}
	if err := ch.write(chunkEnd, nil); err != nil {
		return ctxErr(ctx, err)
	}
	var resp response
	if err := ch.readJSON(&resp); err != nil {
		return ctxErr(ctx, err)
	}
	return resp.err()
}

// PutBytes writes data to a file in the guest.
func (c *Client) PutBytes(ctx context.Context, data []byte, path string) error {
	return c.Put(ctx, bytes.NewReader(data), int64(len(data)), time.Time{}, path)
}

// Get copies a guest file to w.
func (c *Client) Get(ctx context.Context, path string, w io.Writer) (*FileInfo, error) {
	ch, done, err := c.open(ctx, request{Op: "get", File: &fileRequest{Path: path}})
	if err != nil {
		return nil, err
	}
	defer done()
	var resp response
	if err := ch.readJSON(&resp); err != nil {
		return nil, ctxErr(ctx, err)
	}
	if err := resp.err(); err != nil {
		return nil, err
	}
	n, err := io.Copy(w, &receiver{c: ch})
	if err != nil {
		return nil, ctxErr(ctx, err)
	}
	if resp.File == nil {
		return nil, errors.New("agent protocol: no file information")
	}
	resp.File.Size = n
	return resp.File, nil
}

// GetBytes returns the contents of a guest file.
func (c *Client) GetBytes(ctx context.Context, path string) ([]byte, error) {
	var b bytes.Buffer
	_, err := c.Get(ctx, path, &b)
	return b.Bytes(), err
}

// Upload copies a host file or directory tree into the guest.
func (c *Client) Upload(ctx context.Context, local, remote string) error {
	st, err := os.Stat(local)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return c.send(ctx, request{Op: "putdir", File: &fileRequest{Path: remote}}, func(w io.Writer) error {
			return tarDir(w, local)
		})
	}
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	return c.Put(ctx, f, st.Size(), st.ModTime(), remote)
}

// Download copies a guest file or directory tree to the host.
func (c *Client) Download(ctx context.Context, remote, local string) error {
	st, err := c.Stat(ctx, remote)
	if err != nil {
		return err
	}
	if !st.Dir {
		r, w := io.Pipe()
		go func() {
			_, err := c.Get(ctx, remote, w)
			w.CloseWithError(err)
		}()
		defer r.Close()
		return writeFile(r, local, st.MTime, -1)
	}
	ch, done, err := c.open(ctx, request{Op: "getdir", File: &fileRequest{Path: remote}})
	if err != nil {
		return err
	}
	defer done()
	src := &receiver{c: ch}
	if err := untar(src, local); err != nil {
		return ctxErr(ctx, err)
	}
	if src.err != nil && src.err != io.EOF { // hidden from tar by its end marker
		return ctxErr(ctx, src.err)
	}
	return nil
}

// Stat describes a guest file.
func (c *Client) Stat(ctx context.Context, path string) (*FileInfo, error) {
	r, err := c.call(ctx, request{Op: "stat", File: &fileRequest{Path: path}})
	if err != nil {
		return nil, err
	}
	return r.File, nil
}

// List describes the entries of a guest directory.
func (c *Client) List(ctx context.Context, path string) ([]FileInfo, error) {
	r, err := c.call(ctx, request{Op: "list", File: &fileRequest{Path: path}})
	if err != nil {
		return nil, err
	}
	return r.Files, nil
}

// Mkdir creates a guest directory and its parents.
func (c *Client) Mkdir(ctx context.Context, path string) error {
	_, err := c.call(ctx, request{Op: "mkdir", File: &fileRequest{Path: path}})
	return err
}

// Remove deletes a guest file, or a tree when all is set.
func (c *Client) Remove(ctx context.Context, path string, all bool) error {
	_, err := c.call(ctx, request{Op: "remove", File: &fileRequest{Path: path, All: all}})
	return err
}

// Shutdown shuts the guest down or restarts it.
func (c *Client) Shutdown(ctx context.Context, reboot, force bool) error {
	_, err := c.call(ctx, request{Op: "power", Power: &powerRequest{Reboot: reboot, Force: force}})
	return err
}

func isDir(p string) bool { st, err := os.Stat(p); return err == nil && st.IsDir() }

// LocalTarget resolves a copy target like cp does: into an existing
// directory, or to the name itself.
func LocalTarget(local, remoteBase string) string {
	if isDir(local) {
		return filepath.Join(local, remoteBase)
	}
	return local
}
