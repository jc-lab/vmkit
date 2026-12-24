package link

import (
	"bytes"
	"context"
	"io"
	"math/rand"
	"net"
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
