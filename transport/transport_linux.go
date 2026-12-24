package transport

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/mdlayher/vsock"
)

func dialHVSock(context.Context, string) (io.ReadWriteCloser, error) {
	return nil, fmt.Errorf("hvsock from a Linux host: %w", ErrNotSupported)
}

func listenHVSock() (Listener, error) { return nil, ErrNotSupported }

func dialVSock(ctx context.Context, cid, port uint32) (io.ReadWriteCloser, error) {
	type result struct {
		c   *vsock.Conn
		err error
	}
	ch := make(chan result, 1)
	go func() {
		c, err := vsock.Dial(cid, port, nil)
		ch <- result{c, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, r.err
		}
		return r.c, nil
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.err == nil {
				r.c.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

type vsockListener struct{ *vsock.Listener }

func (l vsockListener) Accept() (io.ReadWriteCloser, error) { return l.Listener.Accept() }

func listenVSock(port uint32) (Listener, error) {
	l, err := vsock.Listen(port, nil)
	if err != nil {
		return nil, err
	}
	return vsockListener{l}, nil
}

func listenSerial(name string) (Listener, error) {
	return newPortListener(func() (io.ReadWriteCloser, error) {
		return os.OpenFile("/dev/virtio-ports/"+name, os.O_RDWR, 0)
	})
}
