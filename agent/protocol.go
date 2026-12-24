// Package agent runs commands and moves files in a guest. [Client] is the
// host side; [Server] runs in the guest, as a Windows service or in WinPE.
//
// The same client works for an installed Windows and for WinPE, over every
// channel of package transport.
package agent

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

// ProtocolVersion changes when host and guest can no longer talk.
const ProtocolVersion = 1

type request struct {
	Op    string        `json:"op"`
	Exec  *ExecRequest  `json:"exec,omitempty"`
	File  *fileRequest  `json:"file,omitempty"`
	Power *powerRequest `json:"power,omitempty"`
}

type fileRequest struct {
	Path  string    `json:"path"`
	Size  int64     `json:"size,omitempty"`
	MTime time.Time `json:"mtime,omitzero"`
	All   bool      `json:"all,omitempty"` // remove recursively
}

type powerRequest struct {
	Reboot bool `json:"reboot,omitempty"`
	Force  bool `json:"force,omitempty"`
}

type response struct {
	Error    string     `json:"error,omitempty"`
	NotExist bool       `json:"notExist,omitempty"`
	Info     *Info      `json:"info,omitempty"`
	File     *FileInfo  `json:"file,omitempty"`
	Files    []FileInfo `json:"files,omitempty"`
}

// ErrNotExist reports a missing file in the guest.
var ErrNotExist = errors.New("file does not exist in the guest")

func (r *response) err() error {
	switch {
	case r.Error == "":
		return nil
	case r.NotExist:
		return fmt.Errorf("%w: %s", ErrNotExist, r.Error)
	}
	return errors.New(r.Error)
}

// Shell selects how a command line is run.
type Shell string

const (
	ShellNone       Shell = ""           // Args is a program and its arguments
	ShellCmd        Shell = "cmd"        // Line is run by cmd.exe /c (sh -c on Linux)
	ShellPowerShell Shell = "powershell" // Line is a PowerShell script
)

// ExecRequest is a command to run in the guest.
type ExecRequest struct {
	Args  []string `json:"args,omitempty"`
	Shell Shell    `json:"shell,omitempty"`
	Line  string   `json:"line,omitempty"`
	Dir   string   `json:"dir,omitempty"`
	Env   []string `json:"env,omitempty"` // KEY=value, added to the environment
	// AsUser runs the command in the session of the user signed in at the
	// console instead of as the agent's account.
	AsUser bool `json:"asUser,omitempty"`
	// Raw passes output through. Otherwise console output that is not UTF-8
	// is converted from the guest's OEM code page.
	Raw     bool          `json:"raw,omitempty"`
	Timeout time.Duration `json:"timeout,omitempty"` // 0 = none
	Stdin   bool          `json:"stdin,omitempty"`   // the client sends input
}

// Info describes the guest.
type Info struct {
	Protocol   int    `json:"protocol"`
	Agent      string `json:"agent"`
	OS         string `json:"os"` // "windows" or "linux"
	Arch       string `json:"arch"`
	Hostname   string `json:"hostname"`
	WinPE      bool   `json:"winpe"`
	PEReady    bool   `json:"peReady"` // WinPE: wpeinit and drivers are done
	Build      int    `json:"build,omitempty"`
	Revision   int    `json:"revision,omitempty"`
	Product    string `json:"product,omitempty"`
	Edition    string `json:"edition,omitempty"`
	SetupPhase bool   `json:"setupPhase"` // Windows Setup or OOBE is running
	// ConsoleUser is the user signed in at the console ("" = nobody), and
	// DesktopReady tells whether their shell runs.
	ConsoleUser  string    `json:"consoleUser,omitempty"`
	DesktopReady bool      `json:"desktopReady"`
	BootTime     time.Time `json:"bootTime"`
}

// FileInfo describes a file in the guest.
type FileInfo struct {
	Name  string    `json:"name"`
	Size  int64     `json:"size"`
	Dir   bool      `json:"dir,omitempty"`
	MTime time.Time `json:"mtime"`
}

// Messages on a stream are chunks: one type byte, a 32-bit length, data.
const (
	chunkJSON   = 'j'
	chunkData   = 'd'
	chunkStdout = 'o'
	chunkStderr = 'e'
	chunkExit   = 'x' // int32 exit code
	chunkEnd    = '.'

	maxChunk = 1 << 20
)

type chunks struct {
	rw  io.ReadWriter
	wmu sync.Mutex
}

func (c *chunks) write(typ byte, p []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	b := make([]byte, 5+len(p))
	b[0] = typ
	binary.LittleEndian.PutUint32(b[1:], uint32(len(p)))
	copy(b[5:], p)
	_, err := c.rw.Write(b)
	return err
}

func (c *chunks) read() (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(c.rw, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.LittleEndian.Uint32(h[1:])
	if n > maxChunk {
		return 0, nil, errors.New("agent protocol: oversized chunk")
	}
	b := make([]byte, n)
	_, err := io.ReadFull(c.rw, b)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return h[0], b, err
}

func (c *chunks) writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.write(chunkJSON, b)
}

func (c *chunks) readJSON(v any) error {
	t, b, err := c.read()
	if err != nil {
		return err
	}
	if t != chunkJSON {
		return fmt.Errorf("agent protocol: unexpected chunk %q", t)
	}
	return json.Unmarshal(b, v)
}

// sender writes data chunks of one type.
type sender struct {
	c   *chunks
	typ byte
}

func (s sender) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		k := min(len(p), 64<<10)
		if err := s.c.write(s.typ, p[:k]); err != nil {
			return n, err
		}
		n += k
		p = p[k:]
	}
	return n, nil
}

// receiver reads data chunks until chunkEnd. An error of the peer arrives as
// a JSON response.
type receiver struct {
	c    *chunks
	rest []byte
	err  error
}

func (r *receiver) Read(p []byte) (int, error) {
	for len(r.rest) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		t, b, err := r.c.read()
		switch {
		case err == io.EOF: // cut off: a complete transfer has chunkEnd
			r.err = io.ErrUnexpectedEOF
		case err != nil:
			r.err = err
		case t == chunkData:
			r.rest = b
		case t == chunkEnd:
			r.err = io.EOF
		case t == chunkJSON:
			var resp response
			if err := json.Unmarshal(b, &resp); err != nil {
				r.err = err
			} else if r.err = resp.err(); r.err == nil {
				r.err = io.ErrUnexpectedEOF
			}
		default:
			r.err = fmt.Errorf("agent protocol: unexpected chunk %q", t)
		}
	}
	n := copy(p, r.rest)
	r.rest = r.rest[n:]
	return n, nil
}

func muxConfig() *yamux.Config {
	c := yamux.DefaultConfig()
	c.LogOutput = io.Discard
	c.KeepAliveInterval = 15 * time.Second
	// Also the time to wait for an answer to a keepalive. A busy guest may
	// stand still for a while, and that must not end its commands.
	c.ConnectionWriteTimeout = 5 * time.Minute
	c.MaxStreamWindowSize = 4 << 20
	c.StreamCloseTimeout = 0
	return c
}
