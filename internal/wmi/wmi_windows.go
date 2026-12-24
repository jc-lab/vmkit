// Package wmi calls WMI on this computer through its COM interfaces.
package wmi

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	ole32    = windows.NewLazySystemDLL("ole32.dll")
	oleaut32 = windows.NewLazySystemDLL("oleaut32.dll")

	procIncrementMTAUsage = ole32.NewProc("CoIncrementMTAUsage")
	procCreateInstance    = ole32.NewProc("CoCreateInstance")
	procSetProxyBlanket   = ole32.NewProc("CoSetProxyBlanket")

	procSysAllocString   = oleaut32.NewProc("SysAllocString")
	procSysFreeString    = oleaut32.NewProc("SysFreeString")
	procVariantClear     = oleaut32.NewProc("VariantClear")
	procArrayCreate      = oleaut32.NewProc("SafeArrayCreateVector")
	procArrayPutElement  = oleaut32.NewProc("SafeArrayPutElement")
	procArrayAccess      = oleaut32.NewProc("SafeArrayAccessData")
	procArrayUnaccess    = oleaut32.NewProc("SafeArrayUnaccessData")
	procArrayUpperBound  = oleaut32.NewProc("SafeArrayGetUBound")
	procArrayLowerBound  = oleaut32.NewProc("SafeArrayGetLBound")
	procArrayElementSize = oleaut32.NewProc("SafeArrayGetElemsize")

	clsidLocator = windows.GUID{Data1: 0x4590f811, Data2: 0x1d3a, Data3: 0x11d0, Data4: [8]byte{0x89, 0x1f, 0, 0xaa, 0, 0x4b, 0x2e, 0x24}}
	iidLocator   = windows.GUID{Data1: 0xdc12a687, Data2: 0x737f, Data3: 0x11cf, Data4: [8]byte{0x88, 0x4d, 0, 0xaa, 0, 0x4b, 0x2e, 0x24}}
	clsidText    = windows.GUID{Data1: 0x8d1c559d, Data2: 0x84f0, Data3: 0x4bb3, Data4: [8]byte{0xa7, 0xd5, 0x56, 0xa7, 0x43, 0x5a, 0x9b, 0xa6}}
	iidText      = windows.GUID{Data1: 0xbfbf883a, Data2: 0xcad7, Data3: 0x11d3, Data4: [8]byte{0xa1, 0x1b, 0, 0x10, 0x5a, 0x1f, 0x51, 0x5a}}
)

// Error is a WMI or COM error code.
type Error uint32

const (
	ErrNotFound         Error = 0x80041002
	ErrAccessDenied     Error = 0x80041003
	ErrInvalidNamespace Error = 0x8004100e
	ErrInvalidClass     Error = 0x80041010
)

func (e Error) Error() string {
	switch e {
	case ErrNotFound:
		return "not found (WMI)"
	case ErrAccessDenied:
		return "access denied (WMI)"
	case ErrInvalidNamespace:
		return "the WMI namespace does not exist"
	case ErrInvalidClass:
		return "the WMI class does not exist"
	}
	if e>>16 == 0x8004 { // Windows has no text for the codes of WMI
		return fmt.Sprintf("WMI error 0x%08x", uint32(e))
	}
	return fmt.Sprintf("%v (0x%08x)", syscall.Errno(e), uint32(e))
}

func check(hr uintptr) error {
	if int32(hr) < 0 {
		return Error(uint32(hr))
	}
	return nil
}

// unknown is a COM object.
type unknown struct{ vtbl *[32]uintptr }

// Places of the methods in the interfaces.
const (
	release = 2

	locatorConnectServer = 3
	enumNext             = 4
	textGetText          = 3
	resultGetObject      = 3
	resultGetStatus      = 6

	servicesGetObject  = 6
	servicesExecQuery  = 20
	servicesExecMethod = 24

	objectGet           = 4
	objectPut           = 5
	objectSpawnInstance = 15
	objectGetMethod     = 19
)

//go:uintptrescapes
func (u *unknown) call(method int, args ...uintptr) error {
	hr, _, _ := syscall.SyscallN(u.vtbl[method], append([]uintptr{uintptr(unsafe.Pointer(u))}, args...)...)
	runtime.KeepAlive(u)
	return check(hr)
}

func (u *unknown) release() {
	if u != nil {
		syscall.SyscallN(u.vtbl[release], uintptr(unsafe.Pointer(u)))
	}
}

func create(class, iid *windows.GUID) (*unknown, error) {
	var u *unknown
	hr, _, _ := procCreateInstance.Call(uintptr(unsafe.Pointer(class)), 0, 1 /* CLSCTX_INPROC_SERVER */, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&u)))
	return u, check(hr)
}

// impersonate lets WMI act as the user, which its providers need. A process
// that does not set this for all of COM must set it for each proxy.
func impersonate(u *unknown) error {
	// An object that is not a proxy needs no such setting.
	hr, _, _ := procSetProxyBlanket.Call(uintptr(unsafe.Pointer(u)),
		0xffffffff /* RPC_C_AUTHN_DEFAULT */, 0xffffffff /* RPC_C_AUTHZ_DEFAULT */, ^uintptr(0), /* COLE_DEFAULT_PRINCIPAL */
		0 /* RPC_C_AUTHN_LEVEL_DEFAULT */, 3 /* RPC_C_IMP_LEVEL_IMPERSONATE */, 0, 0x800 /* EOAC_DEFAULT */)
	if uint32(hr) == 0x80004002 { // E_NOINTERFACE
		return nil
	}
	return check(hr)
}

// bstr is a string for COM; the caller frees it.
func bstr(s string) (uintptr, error) {
	p, err := windows.UTF16PtrFromString(s)
	if err != nil {
		return 0, err
	}
	b, _, _ := procSysAllocString.Call(uintptr(unsafe.Pointer(p)))
	if b == 0 {
		return 0, windows.ERROR_NOT_ENOUGH_MEMORY
	}
	return b, nil
}

func free(b uintptr) { procSysFreeString.Call(b) }

// Conn is a connection to a namespace. It and its objects are valid until the
// function given to [Do] returns.
type Conn struct {
	ctx  context.Context
	svc  *unknown
	text *unknown
	objs []*unknown
	in   map[string]*unknown // the parameters of methods
}

// keepMTA keeps COM loaded between the calls of [Do].
var keepMTA = sync.OnceFunc(func() {
	var cookie uintptr
	procIncrementMTAUsage.Call(uintptr(unsafe.Pointer(&cookie)))
})

// Do connects to a namespace and runs f. A connection takes a few milliseconds,
// and a new one for each task does not mind a restart of the WMI service.
func Do(ctx context.Context, namespace string, f func(c *Conn) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	keepMTA()
	err := windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED)
	if errors.Is(err, syscall.Errno(windows.RPC_E_CHANGED_MODE)) {
		// The caller's thread belongs to a window or the like: use another one.
		done := make(chan error)
		go func() { done <- Do(ctx, namespace, f) }()
		return <-done
	}
	if err != nil && !errors.Is(err, syscall.Errno(windows.S_FALSE)) {
		return fmt.Errorf("COM: %w", err)
	}
	defer windows.CoUninitialize()

	c := &Conn{ctx: ctx, in: map[string]*unknown{}}
	defer c.close()
	loc, err := create(&clsidLocator, &iidLocator)
	if err != nil {
		return fmt.Errorf("WMI: %w", err)
	}
	defer loc.release()
	ns, err := bstr(namespace)
	if err != nil {
		return err
	}
	defer free(ns)
	if err := loc.call(locatorConnectServer, ns, 0, 0, 0, 0x80 /* WBEM_FLAG_CONNECT_USE_MAX_WAIT */, 0, 0, uintptr(unsafe.Pointer(&c.svc))); err != nil {
		return fmt.Errorf("connect to %s: %w", namespace, err)
	}
	if err := impersonate(c.svc); err != nil {
		return fmt.Errorf("connect to %s: %w", namespace, err)
	}
	return f(c)
}

func (c *Conn) close() {
	for _, o := range c.objs {
		o.release()
	}
	c.text.release()
	c.svc.release()
}

// Context is the one given to [Do].
func (c *Conn) Context() context.Context { return c.ctx }

func (c *Conn) object(u *unknown) *Object {
	c.objs = append(c.objs, u)
	return &Object{c: c, u: u}
}

// Query returns the objects that a WQL query finds.
func (c *Conn) Query(wql string) ([]*Object, error) {
	lang, err := bstr("WQL")
	if err != nil {
		return nil, err
	}
	defer free(lang)
	q, err := bstr(wql)
	if err != nil {
		return nil, err
	}
	defer free(q)
	var e *unknown
	if err := c.svc.call(servicesExecQuery, lang, q, returnImmediately|0x20 /* forward only */, 0, uintptr(unsafe.Pointer(&e))); err != nil {
		return nil, fmt.Errorf("%s: %w", wql, err)
	}
	defer e.release()
	if err := impersonate(e); err != nil {
		return nil, err
	}
	var out []*Object
	for {
		if err := c.ctx.Err(); err != nil {
			return nil, err
		}
		var u [64]*unknown
		var n uint32
		hr, _, _ := syscall.SyscallN(e.vtbl[enumNext], uintptr(unsafe.Pointer(e)), 500 /* ms */, uintptr(len(u)), uintptr(unsafe.Pointer(&u[0])), uintptr(unsafe.Pointer(&n)))
		for _, o := range u[:n] {
			out = append(out, c.object(o))
		}
		if err := check(hr); err != nil {
			return nil, fmt.Errorf("%s: %w", wql, err)
		}
		if uint32(hr) == 1 { // WBEM_S_FALSE: the end, not the time limit
			return out, nil
		}
	}
}

// Get returns the object with a path, which may be a class.
func (c *Conn) Get(path string) (*Object, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	p, err := bstr(path)
	if err != nil {
		return nil, err
	}
	defer free(p)
	var r *unknown
	err = c.svc.call(servicesGetObject, p, returnImmediately, 0, 0, uintptr(unsafe.Pointer(&r)))
	o, err := c.result(r, err)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return o, nil
}

const returnImmediately = 0x10

// result waits for the object that a call returns, but not longer than the
// context lasts: a provider that hangs must not hang its callers.
func (c *Conn) result(r *unknown, err error) (*Object, error) {
	if err != nil {
		return nil, err
	}
	defer r.release()
	if err := impersonate(r); err != nil {
		return nil, err
	}
	for {
		var status uint32
		hr, _, _ := syscall.SyscallN(r.vtbl[resultGetStatus], uintptr(unsafe.Pointer(r)), 200 /* ms */, uintptr(unsafe.Pointer(&status)))
		if err := check(hr); err != nil {
			return nil, err
		}
		if uint32(hr) == 0 {
			if err := check(uintptr(status)); err != nil {
				return nil, err
			}
			break
		}
		if err := c.ctx.Err(); err != nil {
			return nil, err
		}
	}
	var u *unknown
	if err := r.call(resultGetObject, 0, uintptr(unsafe.Pointer(&u))); err != nil {
		return nil, err
	}
	if u == nil {
		return nil, errors.New("WMI returned nothing")
	}
	return c.object(u), nil
}

// New makes an object of a class. It exists only here.
func (c *Conn) New(class string) (*Object, error) {
	o, err := c.Get(class)
	if err != nil {
		return nil, err
	}
	return o.spawn()
}

// Object is an object or a class.
type Object struct {
	c *Conn
	u *unknown
}

func (o *Object) spawn() (*Object, error) {
	var u *unknown
	if err := o.u.call(objectSpawnInstance, 0, uintptr(unsafe.Pointer(&u))); err != nil {
		return nil, err
	}
	return o.c.object(u), nil
}

// Related returns the objects of a class that are associated with this one.
func (o *Object) Related(class string) ([]*Object, error) {
	return o.c.Query("ASSOCIATORS OF {" + o.Path() + "} WHERE ResultClass = " + class)
}

// Path is the full path of the object.
func (o *Object) Path() string { return o.String("__PATH") }

// Get reads a property: nil, bool, int, string, []byte, []int, []string or
// *Object. 64-bit numbers and times are strings.
func (o *Object) Get(name string) (any, error) {
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	var v variant
	if err := o.u.call(objectGet, uintptr(unsafe.Pointer(n)), 0, uintptr(unsafe.Pointer(&v)), 0, 0); err != nil {
		return nil, fmt.Errorf("property %s: %w", name, err)
	}
	defer v.clear()
	x, err := v.value(o.c)
	if err != nil {
		return nil, fmt.Errorf("property %s: %w", name, err)
	}
	return x, nil
}

// value reads a property of a known type. One that is not set, or that this
// version of Windows does not have, is the zero value.
func value[T any](o *Object, name string) T {
	v, _ := o.Get(name)
	t, _ := v.(T)
	return t
}

func (o *Object) String(name string) string    { return value[string](o, name) }
func (o *Object) Strings(name string) []string { return value[[]string](o, name) }
func (o *Object) Bytes(name string) []byte     { return value[[]byte](o, name) }
func (o *Object) Bool(name string) bool        { return value[bool](o, name) }
func (o *Object) Ints(name string) []int       { return value[[]int](o, name) }
func (o *Object) Object(name string) *Object   { return value[*Object](o, name) }

// Int reads a number of any size.
func (o *Object) Int(name string) int {
	switch v, _ := o.Get(name); v := v.(type) {
	case int:
		return v
	case string:
		var n int
		fmt.Sscan(v, &n)
		return n
	}
	return 0
}

// Set changes a property of this copy of the object: bool, int, string, []byte,
// []string, *Object or []*Object.
func (o *Object) Set(name string, value any) error {
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	var v variant
	defer v.clear()
	if err := v.set(value); err != nil {
		return fmt.Errorf("property %s: %w", name, err)
	}
	if err := o.u.call(objectPut, uintptr(unsafe.Pointer(n)), 0, uintptr(unsafe.Pointer(&v)), 0); err != nil {
		return fmt.Errorf("property %s: %w", name, err)
	}
	return nil
}

// SetAll changes several properties.
func (o *Object) SetAll(values map[string]any) error {
	for k, v := range values {
		if err := o.Set(k, v); err != nil {
			return err
		}
	}
	return nil
}

// Text is the object as XML (CIM DTD 2.0), the form in which methods take
// embedded objects.
func (o *Object) Text() (string, error) {
	if o.c.text == nil {
		t, err := create(&clsidText, &iidText)
		if err != nil {
			return "", err
		}
		o.c.text = t
	}
	var v variant
	defer v.clear()
	if err := o.c.text.call(textGetText, 0, uintptr(unsafe.Pointer(o.u)), 1 /* WMI_OBJ_TEXT_CIM_DTD_2_0 */, 0, uintptr(unsafe.Pointer(&v.val))); err != nil {
		return "", err
	}
	v.vt = vtBSTR
	return v.str(), nil
}

// Call runs a method. The object may be a class if the method is static. The
// result has the out parameters and ReturnValue.
func (o *Object) Call(method string, args map[string]any) (*Object, error) {
	if err := o.c.ctx.Err(); err != nil {
		return nil, err
	}
	in, err := o.params(method, args)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	path, err := bstr(o.Path())
	if err != nil {
		return nil, err
	}
	defer free(path)
	name, err := bstr(method)
	if err != nil {
		return nil, err
	}
	defer free(name)
	var r *unknown
	err = o.c.svc.call(servicesExecMethod, path, name, returnImmediately, 0, uintptr(unsafe.Pointer(in)), 0, uintptr(unsafe.Pointer(&r)))
	out, err := o.c.result(r, err)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	return out, nil
}

func (o *Object) params(method string, args map[string]any) (*unknown, error) {
	key := o.String("__CLASS")
	def, ok := o.c.in[key+"."+method]
	if !ok {
		class, err := o.c.Get(key)
		if err != nil {
			return nil, err
		}
		n, err := windows.UTF16PtrFromString(method)
		if err != nil {
			return nil, err
		}
		if err := class.u.call(objectGetMethod, uintptr(unsafe.Pointer(n)), 0, uintptr(unsafe.Pointer(&def)), 0); err != nil {
			return nil, err
		}
		if def != nil {
			o.c.object(def)
		}
		o.c.in[key+"."+method] = def
	}
	if def == nil {
		return nil, nil
	}
	in, err := (&Object{c: o.c, u: def}).spawn()
	if err != nil {
		return nil, err
	}
	return in.u, in.SetAll(args)
}

// Quote makes a string literal for WQL.
func Quote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}
