package link

import (
	"bytes"
	"context"
	"io"
	"math/rand"
	"net"
	"os"
	"sync"
	"testing"
	"time"
)

type buffer struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func newBuffer() *buffer { r, w := io.Pipe(); return &buffer{r, w} }

type end struct {
	io.Reader
	io.Writer
	close func()
}

func (e end) Close() error { e.close(); return nil }

func echo(s *Session) {
	io.Copy(s, s)
	s.Close()
}

func TestEcho(t *testing.T) {
	h, g := net.Pipe()
	go Serve(g, echo)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := Dial(ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	want := make([]byte, 300000)
	rand.Read(want)
	go s.Write(want)
	got := make([]byte, len(want))
	if _, err := io.ReadFull(s, got); err != nil || !bytes.Equal(got, want) {
		t.Fatal("echo differs", err)
	}
	s.Close()
}

// The previous host process died in the middle of frames in both directions.
func TestResync(t *testing.T) {
	for cut := 0; cut < 60; cut += 7 {
		toGuest, toHost := newBuffer(), newBuffer()
		guest := end{toGuest.r, toHost.w, func() {}}
		go Serve(guest, echo)

		f := encode(frame{typeData, 5, bytes.Repeat([]byte{0xF5}, 30000)})
		toGuest.w.Write(f[:len(f)-cut-1]) // returns once the guest took it
		stale := io.MultiReader(bytes.NewReader(f[cut*400:]), toHost.r)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		s, err := Dial(ctx, end{stale, toGuest.w, func() {}})
		cancel()
		if err != nil {
			t.Fatalf("cut %d: %v", cut, err)
		}
		go s.Write([]byte("hello"))
		b := make([]byte, 5)
		if _, err := io.ReadFull(s, b); err != nil || string(b) != "hello" {
			t.Fatalf("cut %d: %q %v", cut, b, err)
		}
		s.end()
	}
}

func TestDialTimeout(t *testing.T) {
	h, g := net.Pipe()
	go io.Copy(io.Discard, g)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := Dial(ctx, h); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
}

// TestRestartedGuest checks that the host learns that the guest has forgotten
// its session.
func TestRestartedGuest(t *testing.T) {
	host, guest := net.Pipe()
	defer guest.Close()
	first := make(chan struct{})
	pr, pw := io.Pipe()
	go io.Copy(pw, guest)
	go Serve(struct {
		io.Reader
		io.WriteCloser
	}{pr, guest}, func(*Session) { close(first) })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := Dial(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	<-first
	// The same pipe, read by a new agent.
	pr2, pw2 := io.Pipe()
	pr.CloseWithError(io.EOF)
	go func() {
		b := make([]byte, 4096)
		for {
			n, err := guest.Read(b)
			if err != nil {
				return
			}
			pw2.Write(b[:n])
		}
	}()
	go Serve(struct {
		io.Reader
		io.WriteCloser
	}{pr2, guest}, func(*Session) { t.Error("a session started") })
	done := make(chan error, 1)
	go func() {
		_, err := s.Read(make([]byte, 1))
		done <- err
	}()
	for {
		s.Write([]byte("hello"))
		select {
		case err := <-done:
			if err == nil {
				t.Error("no error")
			}
			return
		case <-ctx.Done():
			t.Fatal("the session did not end")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// port is a virtio-serial port with QEMU's defect: a guest's write that is
// under way when the host closes its socket ends only when the guest closes
// the port.
type port struct {
	mu       sync.Mutex
	host     net.Conn // the guest's side of the current host connection
	attached chan struct{}
	stuck    int
}

func (p *port) attach() net.Conn {
	h, g := net.Pipe()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.host = g
	close(p.attached)
	p.attached = make(chan struct{})
	return h
}

func (p *port) current() (net.Conn, chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.host, p.attached
}

// file is the port, opened by the guest.
type file struct {
	*port
	closed chan struct{}
	once   sync.Once
}

func (f *file) Close() error { f.once.Do(func() { close(f.closed) }); return nil }

func (f *file) Read(b []byte) (int, error) {
	for {
		c, next := f.current()
		if c != nil {
			c.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
			if n, err := c.Read(b); n > 0 {
				return n, nil
			} else if err != nil && !os.IsTimeout(err) {
				select {
				case <-next:
				case <-f.closed:
				}
			}
		}
		select {
		case <-f.closed:
			return 0, io.EOF
		case <-time.After(time.Millisecond):
		}
	}
}

func (f *file) Write(b []byte) (int, error) {
	c, _ := f.current()
	if n, err := c.Write(b); err == nil {
		return n, nil
	}
	f.mu.Lock()
	f.stuck++
	f.mu.Unlock()
	<-f.closed
	return 0, io.ErrClosedPipe
}

// guest serves the port and opens it again whenever Serve ends.
func (p *port) guest(t *testing.T, handle func(*Session)) {
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for {
			f := &file{port: p, closed: make(chan struct{})}
			go func() {
				select {
				case <-stop:
				case <-f.closed:
				}
				f.Close()
			}()
			Serve(f, handle)
			f.Close()
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
}

// chatter writes for as long as the session lives.
func chatter(s *Session) {
	b := make([]byte, 20000)
	for {
		if _, err := s.Write(b); err != nil {
			return
		}
	}
}

func dialPort(t *testing.T, p *port) *Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := Dial(ctx, p.attach())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(s, make([]byte, 50000)); err != nil {
		t.Fatal(err)
	}
	return s
}

// The guest must have written everything before the host closes the channel.
func TestCloseWhileGuestWrites(t *testing.T) {
	p := &port{attached: make(chan struct{})}
	p.guest(t, chatter)
	for range 200 {
		dialPort(t, p).Close()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stuck > 0 {
		t.Errorf("%d writes of the guest were cut off", p.stuck)
	}
}

// A killed host process says no goodbye.
func TestKilledHost(t *testing.T) {
	defer func(d time.Duration) { stallTimeout = d }(stallTimeout)
	stallTimeout = 200 * time.Millisecond
	p := &port{attached: make(chan struct{})}
	p.guest(t, chatter)
	for range 5 {
		s := dialPort(t, p)
		s.onEnd()
	}
	dialPort(t, p).Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stuck == 0 {
		t.Error("the test did not cut off a write")
	}
}
