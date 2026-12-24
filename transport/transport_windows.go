package transport

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"sync"
	"syscall"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"github.com/Microsoft/go-winio/pkg/guid"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const servicesKey = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\Virtualization\GuestCommunicationServices\`

// registerHVSock makes the agent's service known to the host, which Hyper-V
// requires before a guest may use it.
func registerHVSock() error {
	key := servicesKey + winio.VsockServiceID(Port).String()
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, key, registry.QUERY_VALUE); err == nil {
		k.Close()
		return nil
	}
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, key, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("register the Hyper-V socket service (administrator rights are needed once): %w", err)
	}
	defer k.Close()
	return k.SetStringValue("ElementName", "vmkit agent")
}

func dialHVSock(ctx context.Context, vmid string) (io.ReadWriteCloser, error) {
	id, err := guid.FromString(vmid)
	if err != nil {
		return nil, fmt.Errorf("VM ID %q: %w", vmid, err)
	}
	if err := registerHVSock(); err != nil {
		return nil, err
	}
	c, err := winio.Dial(ctx, &winio.HvsockAddr{VMID: id, ServiceID: winio.VsockServiceID(Port)})
	if err != nil {
		return nil, err
	}
	return c, nil
}

type hvListener struct{ *winio.HvsockListener }

func (l hvListener) Accept() (io.ReadWriteCloser, error) { return l.HvsockListener.Accept() }

func listenHVSock() (Listener, error) {
	l, err := winio.ListenHvsock(&winio.HvsockAddr{VMID: winio.HvsockGUIDParent(), ServiceID: winio.VsockServiceID(Port)})
	if err != nil {
		return nil, err
	}
	return hvListener{l}, nil
}

func dialVSock(context.Context, uint32, uint32) (io.ReadWriteCloser, error) {
	return nil, fmt.Errorf("vsock from a Windows host: %w", ErrNotSupported)
}

// ---- virtio-serial (vioserial driver) ----

func listenSerial(name string) (Listener, error) {
	path, err := windows.UTF16PtrFromString(`\\.\Global\` + name)
	if err != nil {
		return nil, err
	}
	return newPortListener(func() (io.ReadWriteCloser, error) {
		keptPorts.Lock()
		defer keptPorts.Unlock()
		p := keptPorts.m[name]
		if p == nil {
			h, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil,
				windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OVERLAPPED, 0)
			if err != nil {
				return nil, fmt.Errorf("virtio-serial port %s: %w", name, err)
			}
			f, err := winio.NewOpenFile(h)
			if err != nil {
				windows.CloseHandle(h)
				return nil, err
			}
			p = &portFile{f: f.(overlapped)}
		}
		return newPortConn(p, func(p *portFile) {
			keptPorts.Lock()
			defer keptPorts.Unlock()
			keptPorts.m[name] = p
		}), nil
	})
}

// keptPorts are files of ports that cannot be closed, see portFile.
var keptPorts = struct {
	sync.Mutex
	m map[string]*portFile
}{m: map[string]*portFile{}}

// ---- vsock (viosock driver) ----

var (
	ws2         = windows.NewLazySystemDLL("ws2_32.dll")
	procSocket  = ws2.NewProc("WSASocketW")
	procBind    = ws2.NewProc("bind")
	procListen  = ws2.NewProc("listen")
	procAccept  = ws2.NewProc("accept")
	procRecv    = ws2.NewProc("recv")
	procSend    = ws2.NewProc("send")
	procShut    = ws2.NewProc("shutdown")
	procClose   = ws2.NewProc("closesocket")
	viosockOnce sync.Once
)

const (
	ioctlGetAF    = 0x0801300C
	invalidSocket = ^uintptr(0)
	cidAny        = 0xffffffff
	cidHost       = 2
)

// viosockAF asks the driver for its address family number.
func viosockAF() (uint16, error) {
	h, err := windows.CreateFile(windows.StringToUTF16Ptr(`\\.\Viosock`), windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return 0, fmt.Errorf("viosock device: %w", err)
	}
	defer windows.CloseHandle(h)
	var af, n uint32
	if err := windows.DeviceIoControl(h, ioctlGetAF, nil, 0, (*byte)(unsafe.Pointer(&af)), 4, &n, nil); err != nil {
		return 0, fmt.Errorf("viosock address family: %w", err)
	}
	return uint16(af), nil
}

func sockaddrVM(af uint16, cid, port uint32) []byte {
	b := make([]byte, 16) // the provider asks for sockaddr_in's size at most
	binary.LittleEndian.PutUint16(b, af)
	binary.LittleEndian.PutUint32(b[4:], port)
	binary.LittleEndian.PutUint32(b[8:], cid)
	return b[:12]
}

// installViosockProvider registers the driver's Winsock provider. A service
// of the driver package does it at boot; in WinPE nothing starts it.
func installViosockProvider() error {
	d, err := windows.LoadDLL("viosocklib.dll")
	if err != nil {
		return err
	}
	p, err := d.FindProc("InstallProtocol")
	if err != nil {
		return err
	}
	if r, _, err := p.Call(); r == 0 {
		return fmt.Errorf("InstallProtocol: %w", err)
	}
	return nil
}

func listenVSock(port uint32) (Listener, error) {
	af, err := viosockAF()
	if err != nil {
		return nil, err
	}
	var data windows.WSAData
	if err := windows.WSAStartup(0x202, &data); err != nil {
		return nil, err
	}
	socket := func() (uintptr, error) {
		s, _, err := procSocket.Call(uintptr(af), windows.SOCK_STREAM, 0, 0, 0, windows.WSA_FLAG_OVERLAPPED)
		if s == invalidSocket {
			return 0, err
		}
		return s, nil
	}
	s, err := socket()
	if err != nil {
		var ierr error
		viosockOnce.Do(func() { ierr = installViosockProvider() })
		if ierr != nil {
			return nil, fmt.Errorf("vsock socket: %w; provider: %w", err, ierr)
		}
		if s, err = socket(); err != nil {
			return nil, fmt.Errorf("vsock socket: %w", err)
		}
	}
	a := sockaddrVM(af, cidAny, port)
	if r, _, err := procBind.Call(s, uintptr(unsafe.Pointer(&a[0])), uintptr(len(a))); int32(r) != 0 {
		procClose.Call(s)
		return nil, fmt.Errorf("vsock bind: %w", err)
	}
	if r, _, err := procListen.Call(s, 8); int32(r) != 0 {
		procClose.Call(s)
		return nil, fmt.Errorf("vsock listen: %w", err)
	}
	return &vsockListener{s: s}, nil
}

type vsockListener struct {
	s    uintptr
	once sync.Once
}

func (l *vsockListener) Accept() (io.ReadWriteCloser, error) {
	for {
		a := make([]byte, 16)
		n := int32(len(a))
		c, _, err := procAccept.Call(l.s, uintptr(unsafe.Pointer(&a[0])), uintptr(unsafe.Pointer(&n)))
		if c == invalidSocket {
			return nil, fmt.Errorf("vsock accept: %w", err)
		}
		if n >= 12 && binary.LittleEndian.Uint32(a[8:]) != cidHost {
			procClose.Call(c) // only the host may control the guest
			continue
		}
		return &vsockConn{s: c, shut: make(chan struct{})}, nil
	}
}

func (l *vsockListener) Close() error {
	l.once.Do(func() { procClose.Call(l.s) })
	return nil
}

type vsockConn struct {
	s    uintptr
	shut chan struct{}
	once sync.Once
}

func (c *vsockConn) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	n, _, err := procRecv.Call(c.s, uintptr(unsafe.Pointer(&b[0])), uintptr(min(len(b), 1<<20)), 0)
	switch {
	case int32(n) < 0:
		return 0, fmt.Errorf("vsock recv: %w", err)
	case n == 0:
		return 0, io.EOF
	}
	return int(int32(n)), nil
}

func (c *vsockConn) Write(b []byte) (int, error) {
	return sendAll(b, c.shut, func(b []byte) (int, bool, error) {
		n, _, err := procSend.Call(c.s, uintptr(unsafe.Pointer(&b[0])), uintptr(min(len(b), 1<<16)), 0)
		if int32(n) < 0 {
			return 0, err == statusBufferTooSmall || err == windows.WSAEWOULDBLOCK, fmt.Errorf("vsock send: %w", err)
		}
		return int(int32(n)), false, nil
	})
}

// statusBufferTooSmall is what send fails with, even on a blocking socket, when
// the host's receive buffer is full: drivers up to 0.1.302 at least return the
// NTSTATUS instead of waiting.
const statusBufferTooSmall = syscall.Errno(0xC0000023)

func (c *vsockConn) Close() error {
	c.once.Do(func() {
		close(c.shut)
		procShut.Call(c.s, 2)
		procClose.Call(c.s)
	})
	return nil
}
