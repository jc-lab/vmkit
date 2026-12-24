package transport

import (
	"errors"
	"io"
	"os"
	"testing"
	"time"
)

// lossy never completes its first write, not even when it is closed.
type lossy struct {
	n      int
	closed bool
	cancel chan struct{}
}

func (l *lossy) Read([]byte) (int, error) { <-l.cancel; return 0, os.ErrDeadlineExceeded }
func (l *lossy) SetReadDeadline(t time.Time) error {
	if t.IsZero() {
		l.cancel = make(chan struct{})
	} else {
		close(l.cancel)
	}
	return nil
}
func (l *lossy) Write(b []byte) (int, error) {
	if l.n++; l.n == 1 {
		select {}
	}
	return len(b), nil
}
func (l *lossy) Close() error { l.closed = true; return nil }

func TestLostWrite(t *testing.T) {
	f := &lossy{}
	var kept *portFile
	release := func(p *portFile) { kept = p }
	c := newPortConn(&portFile{f: f}, release)
	ends := make(chan error, 2)
	go func() { _, err := c.Read(make([]byte, 1)); ends <- err }()
	go func() { _, err := c.Write([]byte("x")); ends <- err }()
	time.Sleep(20 * time.Millisecond)
	c.Close()
	c.Close()
	for range 2 {
		select {
		case err := <-ends:
			if err != io.EOF && !errors.Is(err, os.ErrClosed) {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Close did not end the pending calls")
		}
	}
	if kept == nil || f.closed {
		t.Fatal("the file was closed, which hangs")
	}
	c = newPortConn(kept, release)
	if n, err := c.Write([]byte("abc")); n != 3 || err != nil {
		t.Error("the next conn cannot write:", n, err)
	}
	c.Close()
}

func TestSendAll(t *testing.T) {
	var got []byte
	calls := 0
	send := func(b []byte) (int, bool, error) {
		if calls++; calls%2 == 0 {
			return 0, true, errors.New("full")
		}
		n := min(len(b), 3)
		got = append(got, b[:n]...)
		return n, false, nil
	}
	if n, err := sendAll([]byte("0123456789"), nil, send); n != 10 || err != nil || string(got) != "0123456789" {
		t.Errorf("sent %d %q, %v", n, got, err)
	}
	full := func([]byte) (int, bool, error) { return 0, true, errors.New("full") }
	shut := make(chan struct{})
	time.AfterFunc(20*time.Millisecond, func() { close(shut) })
	if _, err := sendAll([]byte("x"), shut, full); !errors.Is(err, os.ErrClosed) {
		t.Error(err)
	}
	broken := errors.New("broken")
	if _, err := sendAll([]byte("x"), nil, func([]byte) (int, bool, error) { return 0, false, broken }); err != broken {
		t.Error(err)
	}
}
