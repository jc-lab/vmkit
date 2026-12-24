// Package transport connects the host to the agent in a guest.
//
// The guest listens and the host dials, so the host needs no background
// process. Three channels are available:
//
//   - hvsock: Hyper-V sockets (Windows host, Hyper-V guest);
//   - vsock: virtio sockets (Linux host; the guest needs the viosock driver);
//   - virtio-serial: a named port behind a socket of the hypervisor (the
//     guest needs the vioserial driver). It carries one connection at a time.
package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
)

// Kind names a channel.
type Kind string

const (
	HVSock       Kind = "hvsock"
	VSock        Kind = "vsock"
	VirtioSerial Kind = "virtio-serial"
)

// Kinds are all channels, in the order a guest tries them.
var Kinds = []Kind{HVSock, VSock, VirtioSerial}

// ParseKind checks a channel name.
func ParseKind(s string) (Kind, error) {
	for _, k := range Kinds {
		if string(k) == s {
			return k, nil
		}
	}
	return "", fmt.Errorf("unknown transport %q (hvsock, vsock or virtio-serial)", s)
}

const (
	// Port is the vsock port of the agent. Over Hyper-V sockets it maps to
	// the service ID 00006464-facb-11e6-bd58-64006a7986d3.
	Port = 25700
	// PortName is the name of the agent's virtio-serial port.
	PortName = "org.vmkit.agent.0"
)

// ErrNotSupported is returned for a channel this system does not have.
var ErrNotSupported = errors.New("transport is not supported on this system")

// Dialer opens the channel to one VM's agent.
type Dialer interface {
	Dial(ctx context.Context) (io.ReadWriteCloser, error)
	Kind() Kind
	String() string
}

// Listener accepts channels in the guest.
type Listener interface {
	Accept() (io.ReadWriteCloser, error)
	Close() error
}

// HVSockDialer dials a Hyper-V VM by its ID.
type HVSockDialer struct{ VMID string }

func (d HVSockDialer) Kind() Kind     { return HVSock }
func (d HVSockDialer) String() string { return "hvsock:" + d.VMID }
func (d HVSockDialer) Dial(ctx context.Context) (io.ReadWriteCloser, error) {
	return dialHVSock(ctx, d.VMID)
}

// VSockDialer dials a guest by its context ID.
type VSockDialer struct {
	CID  uint32
	Port uint32 // 0 = Port
}

func (d VSockDialer) Kind() Kind     { return VSock }
func (d VSockDialer) String() string { return fmt.Sprintf("vsock:%d", d.CID) }
func (d VSockDialer) Dial(ctx context.Context) (io.ReadWriteCloser, error) {
	port := d.Port
	if port == 0 {
		port = Port
	}
	return dialVSock(ctx, d.CID, port)
}

// SerialDialer dials the socket behind a virtio-serial port.
type SerialDialer struct {
	Network string // "unix" or "tcp"
	Address string
}

func (d SerialDialer) Kind() Kind     { return VirtioSerial }
func (d SerialDialer) String() string { return "virtio-serial:" + d.Address }
func (d SerialDialer) Dial(ctx context.Context) (io.ReadWriteCloser, error) {
	var nd net.Dialer
	return nd.DialContext(ctx, d.Network, d.Address)
}

// Listen starts to listen in the guest. It fails while the device or its
// driver is missing; callers retry.
func Listen(k Kind) (Listener, error) {
	switch k {
	case HVSock:
		return listenHVSock()
	case VSock:
		return listenVSock(Port)
	case VirtioSerial:
		return listenSerial(PortName)
	}
	return nil, fmt.Errorf("%s: %w", k, ErrNotSupported)
}

// portListener hands out a device that can be open only once.
type portListener struct {
	open func() (io.ReadWriteCloser, error)
	free chan struct{}
	stop chan struct{}
}

func newPortListener(open func() (io.ReadWriteCloser, error)) (*portListener, error) {
	first, err := open()
	if err != nil {
		return nil, err
	}
	first.Close()
	l := &portListener{open: open, free: make(chan struct{}, 1), stop: make(chan struct{})}
	l.free <- struct{}{}
	return l, nil
}

func (l *portListener) Accept() (io.ReadWriteCloser, error) {
	select {
	case <-l.free:
	case <-l.stop:
		return nil, net.ErrClosed
	}
	c, err := l.open()
	if err != nil {
		l.free <- struct{}{}
		return nil, err
	}
	return &portUse{ReadWriteCloser: c, l: l}, nil
}

func (l *portListener) Close() error { close(l.stop); return nil }

type portUse struct {
	io.ReadWriteCloser
	l    *portListener
	once sync.Once
}

func (c *portUse) Close() (err error) {
	c.once.Do(func() {
		err = c.ReadWriteCloser.Close()
		c.l.free <- struct{}{}
	})
	return err
}
