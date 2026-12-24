package wmi

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	vtNull    = 1
	vtI2      = 2
	vtI4      = 3
	vtBSTR    = 8
	vtBool    = 11
	vtUnknown = 13
	vtUI1     = 17
	vtArray   = 0x2000
)

// variant is a VARIANT.
type variant struct {
	vt  uint16
	_   [3]uint16
	val [2]uintptr // not memory of Go
}

func (v *variant) clear() { procVariantClear.Call(uintptr(unsafe.Pointer(v))) }

// as reads the value as a C type.
func as[T any](v *variant) *T { return (*T)(unsafe.Pointer(&v.val)) }

func (v *variant) str() string { return windows.UTF16PtrToString(*as[*uint16](v)) }

func (v *variant) value(c *Conn) (any, error) {
	switch v.vt {
	case 0, vtNull:
		return nil, nil
	case vtBSTR:
		return v.str(), nil
	case vtBool:
		return *as[int16](v) != 0, nil
	case vtUI1:
		return int(*as[uint8](v)), nil
	case vtI2:
		return int(*as[int16](v)), nil
	case vtI4:
		return int(*as[int32](v)), nil
	case vtUnknown:
		u := *as[*unknown](v)
		if u == nil {
			return nil, nil
		}
		v.vt = 0 // the connection releases it, not the variant
		return c.object(u), nil
	case vtArray | vtUI1:
		return elements(v, func(x uint8) uint8 { return x })
	case vtArray | vtI2:
		return elements(v, func(x int16) int { return int(x) })
	case vtArray | vtI4:
		return elements(v, func(x int32) int { return int(x) })
	case vtArray | vtBSTR:
		return elements(v, func(x *uint16) string { return windows.UTF16PtrToString(x) })
	}
	return nil, fmt.Errorf("unknown type %d", v.vt)
}

// elements copies an array.
func elements[E, T any](v *variant, conv func(E) T) ([]T, error) {
	a := *as[uintptr](v)
	if a == 0 {
		return nil, nil
	}
	var lo, hi int32
	hr, _, _ := procArrayLowerBound.Call(a, 1, uintptr(unsafe.Pointer(&lo)))
	if err := check(hr); err != nil {
		return nil, err
	}
	if hr, _, _ = procArrayUpperBound.Call(a, 1, uintptr(unsafe.Pointer(&hi))); check(hr) != nil {
		return nil, check(hr)
	}
	var e E
	if n, _, _ := procArrayElementSize.Call(a); n != unsafe.Sizeof(e) {
		return nil, fmt.Errorf("elements of %d bytes", n)
	}
	out := make([]T, 0, hi-lo+1)
	if hi < lo {
		return out, nil
	}
	var p *E
	if hr, _, _ = procArrayAccess.Call(a, uintptr(unsafe.Pointer(&p))); check(hr) != nil {
		return nil, check(hr)
	}
	defer procArrayUnaccess.Call(a)
	for _, x := range unsafe.Slice(p, hi-lo+1) {
		out = append(out, conv(x))
	}
	return out, nil
}

func (v *variant) set(x any) error {
	switch x := x.(type) {
	case bool:
		v.vt = vtBool
		if x {
			*as[int16](v) = -1
		}
	case int:
		if int(int32(x)) != x { // WMI takes 64-bit numbers as text
			return v.set(fmt.Sprint(x))
		}
		v.vt, *as[int32](v) = vtI4, int32(x)
	case string:
		b, err := bstr(x)
		if err != nil {
			return err
		}
		v.vt, *as[uintptr](v) = vtBSTR, b
	case *Object:
		addRef(x.u)
		v.vt, *as[*unknown](v) = vtUnknown, x.u
	case []byte:
		if err := v.array(vtUI1, len(x), nil); err != nil || len(x) == 0 {
			return err
		}
		var p *byte
		a := *as[uintptr](v)
		if hr, _, _ := procArrayAccess.Call(a, uintptr(unsafe.Pointer(&p))); check(hr) != nil {
			return check(hr)
		}
		copy(unsafe.Slice(p, len(x)), x)
		procArrayUnaccess.Call(a)
	case []string:
		return v.array(vtBSTR, len(x), func(i int, put func(uintptr) error) error {
			b, err := bstr(x[i])
			if err != nil {
				return err
			}
			defer free(b) // the array copies it
			return put(b)
		})
	case []*Object:
		return v.array(vtUnknown, len(x), func(i int, put func(uintptr) error) error { return put(uintptr(unsafe.Pointer(x[i].u))) })
	default:
		return fmt.Errorf("cannot pass a %T", x)
	}
	return nil
}

func addRef(u *unknown) { syscall.SyscallN(u.vtbl[1], uintptr(unsafe.Pointer(u))) }

// array makes an array of n elements; item gives put what SafeArrayPutElement
// wants for an element.
func (v *variant) array(vt uint16, n int, item func(i int, put func(uintptr) error) error) error {
	a, _, _ := procArrayCreate.Call(uintptr(vt), 0, uintptr(n))
	if a == 0 {
		return windows.ERROR_NOT_ENOUGH_MEMORY
	}
	v.vt, *as[uintptr](v) = vtArray|vt, a
	if item == nil {
		return nil
	}
	for i := range n {
		err := item(i, func(p uintptr) error {
			idx := int32(i)
			hr, _, _ := procArrayPutElement.Call(a, uintptr(unsafe.Pointer(&idx)), p)
			return check(hr)
		})
		if err != nil {
			return err
		}
	}
	return nil
}
