package agent

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// limited fails or hangs when the guest has written n bytes, in the middle of
// a message.
type limited struct {
	net.Conn
	n    int
	hang bool
}

func (l *limited) Write(b []byte) (int, error) {
	if len(b) <= l.n {
		l.n -= len(b)
		return l.Conn.Write(b)
	}
	k, _ := l.Conn.Write(b[:l.n])
	l.n = 0
	if l.hang {
		select {}
	}
	return k, errors.New("no space")
}

func brokenGet(t *testing.T, hang bool, limit time.Duration) (error, time.Duration) {
	t.Helper()
	h, g := net.Pipe()
	go (&Server{}).ServeChannel(&limited{Conn: g, n: 300_000, hang: hang})
	c, err := NewClient(context.Background(), h)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	file := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(file, make([]byte, 2<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	start := time.Now()
	_, err = c.GetBytes(ctx, file)
	return err, time.Since(start)
}

// The host learns at once that the guest cannot write any more.
func TestFailedWrite(t *testing.T) {
	err, d := brokenGet(t, false, 20*time.Second)
	if err == nil || errors.Is(err, context.DeadlineExceeded) || d > 5*time.Second {
		t.Errorf("after %v: %v", d, err)
	}
}

// A canceled call ends although the guest stopped in the middle of a message.
func TestCancelStalled(t *testing.T) {
	err, d := brokenGet(t, true, 300*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || d > 8*time.Second {
		t.Errorf("after %v: %v", d, err)
	}
}

// A transfer that is cut off between two chunks is not a short file.
func TestCutOff(t *testing.T) {
	h, g := net.Pipe()
	go func() {
		(&chunks{rw: g}).write(chunkData, []byte("half"))
		g.Close()
	}()
	b, err := io.ReadAll(&receiver{c: &chunks{rw: h}})
	if string(b) != "half" || err != io.ErrUnexpectedEOF {
		t.Errorf("%q, %v", b, err)
	}
}
