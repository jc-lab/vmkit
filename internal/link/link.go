// Package link runs sessions over a byte channel that may have no notion of
// a connection.
//
// A virtio-serial port is one endless pipe: when the host process goes away
// in the middle of a message, the next one inherits the rest of it, on both
// sides. link puts checksummed frames on the channel. The host starts a
// session with a random number that the guest echoes, after enough padding to
// complete any frame that was cut off, so both sides always find the start of
// the new session. Sockets work the same way, with one session per
// connection.
//
// QEMU never completes a guest's write that is under way when the host closes
// the socket of a virtio-serial port, and the guest's driver then waits for
// ever. So the host closes only after the guest said that it writes no more.
// That does not help when the host process is killed: a guest that cannot
// answer a new session closes the channel, to be opened again by its owner.
package link

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

const (
	headerLen  = 20
	maxPayload = 32 << 10
	maxFrame   = headerLen + maxPayload + 4

	typeSyn  = 1 // host: start session
	typeAck  = 2 // guest: session started
	typeData = 3
	typeFin  = 4 // either: session over
	typeBye  = 5 // guest: answer to typeFin; nothing of the session follows
)

var (
	byeTimeout   = 2 * time.Second // host: wait for typeBye
	stallTimeout = 3 * time.Second // guest: wait until typeAck is written
)

var magic = [4]byte{0xF5, 'V', 'M', 'K'}

// ErrClosed is returned by operations on an ended session.
var ErrClosed = errors.New("link: session closed")

type frame struct {
	typ     byte
	session uint32
	payload []byte
}

func encode(f frame) []byte {
	b := make([]byte, headerLen+len(f.payload)+4)
	copy(b, magic[:])
	b[4] = f.typ
	binary.LittleEndian.PutUint32(b[8:], f.session)
	binary.LittleEndian.PutUint32(b[12:], uint32(len(f.payload)))
	binary.LittleEndian.PutUint32(b[16:], crc32.ChecksumIEEE(b[:16]))
	copy(b[headerLen:], f.payload)
	binary.LittleEndian.PutUint32(b[headerLen+len(f.payload):], crc32.ChecksumIEEE(f.payload))
	return b
}

// readFrame returns the next intact frame, skipping anything else.
func readFrame(r *bufio.Reader) (frame, error) {
	for {
		h, err := r.Peek(headerLen)
		if err != nil {
			return frame{}, err
		}
		if !bytes.Equal(h[:4], magic[:]) {
			skip := bytes.IndexByte(h[1:], magic[0]) + 1
			if skip == 0 {
				skip = len(h)
			}
			r.Discard(skip)
			continue
		}
		n := binary.LittleEndian.Uint32(h[12:])
		if crc32.ChecksumIEEE(h[:16]) != binary.LittleEndian.Uint32(h[16:]) || n > maxPayload {
			r.Discard(1)
			continue
		}
		f := frame{typ: h[4], session: binary.LittleEndian.Uint32(h[8:])}
		r.Discard(headerLen)
		body := make([]byte, n+4)
		if _, err := io.ReadFull(r, body); err != nil {
			return frame{}, err
		}
		f.payload = body[:n]
		if crc32.ChecksumIEEE(f.payload) != binary.LittleEndian.Uint32(body[n:]) {
			continue
		}
		return f, nil
	}
}

type channel struct {
	rw  io.ReadWriteCloser
	wmu sync.Mutex
}

func (c *channel) send(f frame) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.write(f)
}

// write needs wmu. A frame that is written in part would make the other side
// wait for the rest for ever, so an error closes the channel.
func (c *channel) write(f frame) error {
	_, err := c.rw.Write(encode(f))
	if err != nil {
		c.rw.Close()
	}
	return err
}

// sendFor sends a frame of a session unless the session is over by the time
// the channel is free.
func (c *channel) sendFor(s *Session, f frame) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	select {
	case <-s.done:
		return ErrClosed
	default:
	}
	return c.write(f)
}

// Session is one session; it implements [io.ReadWriteCloser].
type Session struct {
	ch    *channel
	id    uint32
	onEnd func()        // host: closes the channel
	bye   chan struct{} // host: the guest writes no more, or the channel failed

	in    chan []byte
	rest  []byte
	done  chan struct{}
	once  sync.Once
	close sync.Once
	last  bool // guest: the last frame was written; guarded by ch.wmu

	acking atomic.Bool // guest: typeAck is being written
	start  sync.Once   // guest: calls the handler
}

func newSession(ch *channel, id uint32) *Session {
	return &Session{ch: ch, id: id, in: make(chan []byte, 16), done: make(chan struct{})}
}

// end reports whether the session was alive.
func (s *Session) end() (first bool) {
	s.once.Do(func() { close(s.done); first = true })
	return first
}

// finish writes the guest's last frame of the session.
func (s *Session) finish(typ byte) {
	s.ch.wmu.Lock()
	defer s.ch.wmu.Unlock()
	if !s.last {
		s.last = true
		s.ch.write(frame{typ: typ, session: s.id})
	}
}

// deliver passes received data on and reports whether the session lives.
func (s *Session) deliver(p []byte) bool {
	select {
	case s.in <- p:
		return true
	case <-s.done:
		return false
	}
}

func (s *Session) Read(p []byte) (int, error) {
	if len(s.rest) == 0 {
		select {
		case s.rest = <-s.in:
		default:
			select {
			case s.rest = <-s.in:
			case <-s.done:
				select { // data that arrived before the end
				case s.rest = <-s.in:
				default:
					return 0, io.EOF
				}
			}
		}
	}
	n := copy(p, s.rest)
	s.rest = s.rest[n:]
	return n, nil
}

func (s *Session) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		select {
		case <-s.done:
			return n, ErrClosed
		default:
		}
		k := min(len(p), maxPayload)
		if err := s.ch.sendFor(s, frame{typeData, s.id, p[:k]}); err != nil {
			return n, err
		}
		n += k
		p = p[k:]
	}
	return n, nil
}

// Close ends the session. On the host it also closes the channel.
func (s *Session) Close() error {
	s.close.Do(func() {
		alive := s.end() // from now on nothing is written and received data is dropped
		if s.onEnd == nil {
			if alive {
				go s.finish(typeFin)
			}
			return
		}
		if alive {
			// Do not hang when the guest no longer reads or answers.
			go s.ch.send(frame{typ: typeFin, session: s.id})
			select {
			case <-s.bye:
			case <-time.After(byeTimeout):
			}
		}
		s.onEnd()
	})
	return nil
}

// Dial starts a session from the host side. The session owns rw.
func Dial(ctx context.Context, rw io.ReadWriteCloser) (*Session, error) {
	var idb [4]byte
	rand.Read(idb[:])
	ch := &channel{rw: rw}
	s := newSession(ch, binary.LittleEndian.Uint32(idb[:])|1)
	var closeOnce sync.Once
	s.bye = make(chan struct{})
	s.onEnd = func() { closeOnce.Do(func() { rw.Close() }) }

	acked := make(chan struct{})
	failed := make(chan error, 2)
	go func() {
		defer close(s.bye)
		defer s.end()
		r := bufio.NewReaderSize(rw, 2*maxFrame)
		up := false
		for {
			f, err := readFrame(r)
			if err != nil {
				failed <- err
				return
			}
			if f.session != s.id {
				continue
			}
			switch f.typ {
			case typeAck:
				if !up {
					up = true
					close(acked)
				}
			case typeData:
				if up {
					s.deliver(f.payload)
				}
			case typeFin:
				s.end()
			case typeBye:
				return
			}
		}
	}()
	go func() {
		ch.wmu.Lock()
		_, err := rw.Write(make([]byte, maxFrame))
		ch.wmu.Unlock()
		for err == nil {
			if err = ch.send(frame{typ: typeSyn, session: s.id}); err != nil {
				break
			}
			select {
			case <-acked:
				return
			case <-s.done:
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
		failed <- err
	}()
	select {
	case <-acked:
		return s, nil
	case err := <-failed:
		s.end()
		s.onEnd()
		return nil, err
	case <-ctx.Done():
		s.end()
		s.onEnd()
		return nil, ctx.Err()
	}
}

// Serve accepts sessions on the guest side and calls handle for each in its
// own goroutine. A new session ends the previous one. Serve returns when rw
// fails; it closes rw only when it cannot write.
func Serve(rw io.ReadWriteCloser, handle func(*Session)) error {
	ch := &channel{rw: rw}
	r := bufio.NewReaderSize(rw, 2*maxFrame)
	var cur *Session
	defer func() {
		if cur != nil {
			cur.end()
		}
	}()
	var gone uint32 // unknown session whose host was told
	// Answers are written apart from the reading, which must go on when a
	// write hangs.
	ack := func(s *Session) {
		t := time.AfterFunc(stallTimeout, func() { rw.Close() })
		err := ch.sendFor(s, frame{typ: typeAck, session: s.id})
		t.Stop()
		s.acking.Store(false)
		if err == nil {
			s.start.Do(func() { handle(s) })
		}
	}
	for {
		f, err := readFrame(r)
		if err != nil {
			return err
		}
		switch f.typ {
		case typeSyn:
			if cur == nil || cur.id != f.session {
				if cur != nil {
					cur.end()
				}
				cur = newSession(ch, f.session)
			}
			// The host repeats typeSyn until it gets the answer.
			if cur.acking.CompareAndSwap(false, true) {
				go ack(cur)
			}
		case typeData:
			if cur != nil && cur.id == f.session {
				cur.deliver(f.payload)
			} else if f.session != gone {
				// The session began before this guest did: tell the host, which
				// cannot see a restart through a serial port.
				gone = f.session
				go ch.send(frame{typ: typeFin, session: gone})
			}
		case typeFin:
			s := cur
			if s == nil || s.id != f.session {
				s = newSession(ch, f.session)
			}
			s.end()
			go s.finish(typeBye)
		}
	}
}
