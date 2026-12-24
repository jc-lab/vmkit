package agent

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/jc-lab/vmkit/internal/link"
	"github.com/jc-lab/vmkit/transport"
)

// Version is the agent's version, set at build time.
var Version = "dev"

// Server is the guest side.
type Server struct {
	// Transports to listen on; nil means all that exist in this guest.
	Transports []transport.Kind
	// Logf receives messages; nil discards them.
	Logf func(format string, args ...any)

	peReady atomic.Bool
}

// SetPEReady marks WinPE as initialized (drivers and network).
func (s *Server) SetPEReady() { s.peReady.Store(true) }

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

// Run listens until ctx ends. A channel that is missing now is retried,
// because its driver may be loaded later.
func (s *Server) Run(ctx context.Context) error {
	kinds := s.Transports
	if len(kinds) == 0 {
		kinds = transport.Kinds
	}
	for _, k := range kinds {
		go s.listen(ctx, k)
	}
	<-ctx.Done()
	return ctx.Err()
}

func (s *Server) listen(ctx context.Context, k transport.Kind) {
	last := ""
	wait := func(err error) bool {
		if err.Error() != last {
			last = err.Error()
			s.logf("%s: %v", k, err)
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(2 * time.Second):
			return true
		}
	}
	for ctx.Err() == nil {
		l, err := transport.Listen(k)
		if errors.Is(err, transport.ErrNotSupported) {
			return
		}
		if err != nil {
			if !wait(err) {
				return
			}
			continue
		}
		s.logf("%s: listening", k)
		stop := context.AfterFunc(ctx, func() { l.Close() })
		for {
			c, err := l.Accept()
			if err != nil {
				l.Close()
				if stop(); !wait(err) {
					return
				}
				break
			}
			go func() {
				s.ServeChannel(c)
				c.Close()
			}()
		}
	}
}

// ServeChannel serves the sessions of one channel until it fails.
func (s *Server) ServeChannel(rw io.ReadWriteCloser) error {
	return link.Serve(rw, func(sess *link.Session) {
		defer sess.Close()
		mux, err := yamux.Server(sess, muxConfig())
		if err != nil {
			return
		}
		defer mux.Close()
		for {
			st, err := mux.AcceptStream()
			if err != nil {
				return
			}
			go func() {
				defer st.Close()
				s.handle(&chunks{rw: st}, st)
			}()
		}
	})
}

func fail(err error) response {
	return response{Error: err.Error(), NotExist: errors.Is(err, fs.ErrNotExist)}
}

func (s *Server) handle(c *chunks, st io.Closer) {
	var req request
	if err := c.readJSON(&req); err != nil {
		return
	}
	reply := func(r response, err error) {
		if err != nil {
			r = fail(err)
		}
		c.writeJSON(r)
	}
	if req.File == nil {
		req.File = &fileRequest{}
	}
	path := req.File.Path
	switch req.Op {
	case "info":
		i := guestInfo()
		i.Protocol, i.Agent, i.OS, i.Arch = ProtocolVersion, Version, runtime.GOOS, runtime.GOARCH
		i.Hostname, _ = os.Hostname()
		i.PEReady = i.WinPE && s.peReady.Load()
		reply(response{Info: &i}, nil)
	case "exec":
		if req.Exec == nil {
			reply(response{}, errors.New("no command"))
			return
		}
		s.exec(c, st, req.Exec)
	case "put":
		reply(response{}, put(c, req.File))
	case "get":
		get(c, path)
	case "putdir":
		reply(response{}, untar(&receiver{c: c}, path))
	case "getdir":
		if err := tarDir(sender{c, chunkData}, path); err != nil {
			reply(response{}, err)
			return
		}
		c.write(chunkEnd, nil)
	case "stat":
		fi, err := os.Stat(path)
		if err != nil {
			reply(response{}, err)
			return
		}
		f := fileInfo(fi)
		reply(response{File: &f}, nil)
	case "list":
		es, err := os.ReadDir(path)
		r := response{}
		for _, e := range es {
			if fi, err := e.Info(); err == nil {
				r.Files = append(r.Files, fileInfo(fi))
			}
		}
		reply(r, err)
	case "mkdir":
		reply(response{}, os.MkdirAll(path, 0o755))
	case "remove":
		if req.File.All {
			reply(response{}, os.RemoveAll(path))
		} else {
			reply(response{}, os.Remove(path))
		}
	case "power":
		if req.Power == nil {
			req.Power = &powerRequest{}
		}
		reply(response{}, power(req.Power.Reboot, req.Power.Force))
	default:
		reply(response{}, fmt.Errorf("the agent does not know %q; it may be older than vmkit", req.Op))
	}
}

func fileInfo(fi fs.FileInfo) FileInfo {
	return FileInfo{Name: fi.Name(), Size: fi.Size(), Dir: fi.IsDir(), MTime: fi.ModTime()}
}

// put writes next to the target and renames, so a broken transfer never
// leaves half a file under the final name.
func put(c *chunks, r *fileRequest) error {
	src := &receiver{c: c}
	err := writeFile(src, r.Path, r.MTime, r.Size)
	if err != nil {
		io.Copy(io.Discard, src) // the client reads the reply after sending
	}
	return err
}

func writeFile(src io.Reader, path string, mtime time.Time, size int64) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".vmkit-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	n, err := io.Copy(f, src)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && size >= 0 && n != size {
		err = fmt.Errorf("received %d of %d bytes", n, size)
	}
	if err == nil {
		os.Chmod(tmp, 0o755)
		if !mtime.IsZero() {
			os.Chtimes(tmp, mtime, mtime)
		}
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

func get(c *chunks, path string) {
	f, err := os.Open(path)
	if err == nil {
		defer f.Close()
		var fi fs.FileInfo
		if fi, err = f.Stat(); err == nil {
			if fi.IsDir() {
				err = fmt.Errorf("%s is a directory", path)
			} else {
				i := fileInfo(fi)
				if c.writeJSON(response{File: &i}) != nil {
					return
				}
				if _, err = io.Copy(sender{c, chunkData}, f); err == nil {
					c.write(chunkEnd, nil)
					return
				}
			}
		}
	}
	c.writeJSON(fail(err))
}

func tarDir(w io.Writer, root string) error {
	st, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", root)
	}
	t := tar.NewWriter(w)
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == "." {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if !fi.IsDir() && !fi.Mode().IsRegular() {
			return nil // links and junctions
		}
		h := &tar.Header{Name: filepath.ToSlash(rel), ModTime: fi.ModTime(), Mode: 0o755, Typeflag: tar.TypeDir}
		if fi.IsDir() {
			return t.WriteHeader(h)
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		h.Typeflag, h.Size = tar.TypeReg, fi.Size()
		if err := t.WriteHeader(h); err != nil {
			return err
		}
		// A file that grows meanwhile is cut at its announced size.
		_, err = io.CopyN(t, f, h.Size)
		return err
	})
	if err != nil {
		return err
	}
	return t.Close()
}

func untar(r io.Reader, root string) error {
	err := func() error {
		if err := os.MkdirAll(root, 0o755); err != nil {
			return err
		}
		t := tar.NewReader(r)
		for {
			h, err := t.Next()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if !filepath.IsLocal(filepath.FromSlash(h.Name)) {
				return fmt.Errorf("unsafe path %q", h.Name)
			}
			p := filepath.Join(root, filepath.FromSlash(h.Name))
			switch h.Typeflag {
			case tar.TypeDir:
				err = os.MkdirAll(p, 0o755)
			case tar.TypeReg:
				err = writeFile(t, p, h.ModTime, h.Size)
			}
			if err != nil {
				return err
			}
		}
	}()
	io.Copy(io.Discard, r)
	return err
}

func (s *Server) exec(c *chunks, st io.Closer, r *ExecRequest) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if r.Timeout > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, r.Timeout)
		defer stop()
	}
	cmd, err := command(ctx, r)
	if err != nil {
		c.writeJSON(fail(err))
		return
	}
	defer cmd.release()
	stdout, stderr := io.Writer(sender{c, chunkStdout}), io.Writer(sender{c, chunkStderr})
	var flush []func()
	if !r.Raw {
		o, e := newDecoder(stdout), newDecoder(stderr)
		stdout, stderr = o, e
		flush = append(flush, o.flush, e.flush)
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// Do not wait for grandchildren that keep the pipes open.
	cmd.WaitDelay = 3 * time.Second
	var stdin io.WriteCloser
	if r.Stdin {
		if stdin, err = cmd.StdinPipe(); err != nil {
			c.writeJSON(fail(err))
			return
		}
	}
	if err := cmd.start(); err != nil {
		c.writeJSON(fail(err))
		return
	}
	// Input chunks, and the end of the connection, which stops the command.
	go func() {
		for {
			t, b, err := c.read()
			if err != nil {
				cancel()
				return
			}
			if stdin == nil {
				continue
			}
			switch t {
			case chunkData:
				stdin.Write(b)
			case chunkEnd:
				stdin.Close()
			}
		}
	}()
	err = cmd.Wait()
	for _, f := range flush {
		f()
	}
	if ctx.Err() == context.DeadlineExceeded {
		c.writeJSON(response{Error: fmt.Sprintf("the command was stopped after %s", r.Timeout)})
		return
	}
	code := 0
	if err != nil {
		var ee *exec.ExitError
		switch {
		case errors.As(err, &ee):
			code = ee.ExitCode()
		case errors.Is(err, exec.ErrWaitDelay):
			code = cmd.ProcessState.ExitCode()
		default:
			c.writeJSON(fail(err))
			return
		}
	}
	u := uint32(code)
	c.write(chunkExit, []byte{byte(u), byte(u >> 8), byte(u >> 16), byte(u >> 24)})
}
