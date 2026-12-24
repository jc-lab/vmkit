package transport

import (
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// overlapped is a file whose reads and writes may run at the same time.
type overlapped interface {
	io.ReadWriteCloser
	SetReadDeadline(time.Time) error
}

// portFile is a virtio-serial port of the guest, which one conn at a time
// uses.
//
// QEMU loses a write that is under way when the host's program is killed, and
// the Windows driver neither completes nor cancels it then. Closing the file
// would wait for it for ever, and the port can be open only once. So the file
// stays open and the next conn goes on with it. Every lost write occupies the
// driver's queue (128 entries) until the guest restarts.
type portFile struct {
	f       overlapped
	reading sync.Mutex
	writes  atomic.Int32 // under way or lost
}

// portConn is one use of a portFile.
type portConn struct {
	p    *portFile
	shut chan struct{}
	once sync.Once
	// release gets the file when it cannot be closed, and nil otherwise.
	release func(*portFile)
}

func newPortConn(p *portFile, release func(*portFile)) *portConn {
	p.reading.Lock() // the previous conn's read has ended
	p.f.SetReadDeadline(time.Time{})
	p.reading.Unlock()
	return &portConn{p: p, shut: make(chan struct{}), release: release}
}

// Read hides that the driver completes reads empty or with an error while no
// host is connected.
func (c *portConn) Read(b []byte) (int, error) {
	c.p.reading.Lock()
	defer c.p.reading.Unlock()
	fails := 0
	for {
		select {
		case <-c.shut:
			return 0, io.EOF
		default:
		}
		n, err := c.p.f.Read(b)
		if n > 0 {
			return n, nil
		}
		if err != nil && err != io.EOF {
			if fails++; fails > 50 {
				return 0, err
			}
		}
		select {
		case <-c.shut:
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Write returns when the data is written or the conn is closed. b must not be
// changed after an error.
func (c *portConn) Write(b []byte) (int, error) {
	select {
	case <-c.shut:
		return 0, os.ErrClosed
	default:
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	c.p.writes.Add(1)
	go func() {
		n, err := c.p.f.Write(b)
		c.p.writes.Add(-1)
		done <- result{n, err}
	}()
	select {
	case r := <-done:
		return r.n, r.err
	case <-c.shut:
		return 0, os.ErrClosed
	}
}

func (c *portConn) Close() (err error) {
	c.once.Do(func() {
		close(c.shut)
		c.p.f.SetReadDeadline(time.Now())
		for i := 0; i < 20 && c.p.writes.Load() > 0; i++ {
			time.Sleep(10 * time.Millisecond)
		}
		if c.p.writes.Load() > 0 {
			c.release(c.p)
			return
		}
		err = c.p.f.Close()
		c.release(nil)
	})
	return err
}

// sendAll sends b with a function that reports whether an error only means
// that the receiver has no space now.
func sendAll(b []byte, shut <-chan struct{}, send func([]byte) (n int, full bool, err error)) (int, error) {
	done, wait := 0, time.Millisecond
	for done < len(b) {
		n, full, err := send(b[done:])
		switch {
		case err != nil && !full:
			return done, err
		case n > 0:
			done += n
			wait = time.Millisecond
			continue
		}
		select {
		case <-shut:
			return done, os.ErrClosed
		case <-time.After(wait):
			wait = min(2*wait, 20*time.Millisecond)
		}
	}
	return done, nil
}
