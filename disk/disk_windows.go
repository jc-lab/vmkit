package disk

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/Microsoft/go-winio/pkg/guid"
	"github.com/Microsoft/go-winio/vhd"
	"golang.org/x/sys/windows"
)

var (
	virtdisk    = windows.NewLazySystemDLL("virtdisk.dll")
	procCreate  = virtdisk.NewProc("CreateVirtualDisk")
	procGetInfo = virtdisk.NewProc("GetVirtualDiskInformation")
)

func utf16String(u []uint16) string { return string(utf16.Decode(u)) }

func nativeFormat(f string) bool { return f == "vhdx" || f == "vpc" }

func createNative(path string, o CreateOptions) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	// VIRTUAL_STORAGE_TYPE_VENDOR_MICROSOFT
	st := vhd.VirtualStorageType{DeviceID: 3, VendorID: guid.GUID{Data1: 0xec984aec, Data2: 0xa0f9, Data3: 0x47e9, Data4: [8]byte{0x90, 0x1f, 0x71, 0x41, 0x5a, 0x66, 0x34, 0x5b}}}
	if Format(path) == "vpc" {
		st.DeviceID = 2
	}
	id, err := guid.NewV4()
	if err != nil {
		return err
	}
	param := vhd.CreateVirtualDiskParameters{Version: 2, Version2: vhd.CreateVersion2{UniqueID: id, MaximumSize: uint64(o.Size)}}
	if o.Parent != "" {
		parent, err := filepath.Abs(o.Parent)
		if err != nil {
			return err
		}
		if o.Size != 0 {
			return errors.New("a disk with a parent takes the parent's size")
		}
		if param.Version2.ParentPath, err = windows.UTF16PtrFromString(parent); err != nil {
			return err
		}
	} else if o.Size%512 != 0 {
		return fmt.Errorf("the size %d is not a multiple of 512", o.Size)
	}
	var h windows.Handle
	r, _, _ := procCreate.Call(uintptr(unsafe.Pointer(&st)), uintptr(unsafe.Pointer(p)), 0, 0, 0, 0,
		uintptr(unsafe.Pointer(&param)), 0, uintptr(unsafe.Pointer(&h)))
	if r != 0 {
		return fmt.Errorf("create %s: %w", path, syscall.Errno(r))
	}
	return windows.CloseHandle(h)
}

func statNative(path, format string) (Info, error) {
	i := Info{Path: path, Format: format}
	h, err := vhd.OpenVirtualDiskWithParameters(path, vhd.VirtualDiskAccessNone, vhd.OpenVirtualDiskFlagNone,
		&vhd.OpenVirtualDiskParameters{Version: 2, Version2: vhd.OpenVersion2{GetInfoOnly: true, ReadOnly: true}})
	if err != nil {
		// Without its parent a disk has at least this information.
		if h, err = vhd.OpenVirtualDiskWithParameters(path, vhd.VirtualDiskAccessNone, vhd.OpenVirtualDiskFlagNoParents,
			&vhd.OpenVirtualDiskParameters{Version: 2, Version2: vhd.OpenVersion2{GetInfoOnly: true, ReadOnly: true}}); err != nil {
			return i, fmt.Errorf("%s: %w", path, err)
		}
	}
	defer syscall.CloseHandle(h)
	get := func(version uint32, b []byte) error {
		binary.LittleEndian.PutUint32(b, version)
		n := uint32(len(b))
		if r, _, _ := procGetInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&b[0])), 0); r != 0 {
			return syscall.Errno(r)
		}
		return nil
	}
	b := make([]byte, 40)
	if err := get(1, b); err != nil { // GET_VIRTUAL_DISK_INFO_SIZE
		return i, fmt.Errorf("%s: %w", path, err)
	}
	i.VirtualSize = int64(binary.LittleEndian.Uint64(b[8:]))
	i.ActualSize = int64(binary.LittleEndian.Uint64(b[16:]))
	b = make([]byte, 8192)
	if get(3, b) == nil { // GET_VIRTUAL_DISK_INFO_PARENT_LOCATION; fails without a parent
		var u []uint16
		for o := 12; o+1 < len(b); o += 2 {
			c := binary.LittleEndian.Uint16(b[o:])
			if c == 0 {
				break // the first of several candidates
			}
			u = append(u, c)
		}
		i.Parent = utf16String(u)
	}
	return i, nil
}

// attached is a disk that Windows shows as a physical drive.
type attached struct {
	h      syscall.Handle
	device string
	number uint32
}

func (a *attached) attach(ctx context.Context, path string, o AttachOptions) error {
	if !nativeFormat(Format(path)) {
		return fmt.Errorf("Windows attaches only .vhd and .vhdx (convert the disk first): %w", errors.ErrUnsupported)
	}
	h, err := vhd.OpenVirtualDiskWithParameters(path, vhd.VirtualDiskAccessNone, vhd.OpenVirtualDiskFlagNone,
		&vhd.OpenVirtualDiskParameters{Version: 2, Version2: vhd.OpenVersion2{ReadOnly: o.ReadOnly}})
	if err != nil {
		return err
	}
	flags := vhd.AttachVirtualDiskFlagNoDriveLetter
	if o.ReadOnly {
		flags |= vhd.AttachVirtualDiskFlagReadOnly
	}
	// The disk is detached when the handle closes, also if this process dies.
	if err := vhd.AttachVirtualDisk(h, flags, &vhd.AttachVirtualDiskParameters{Version: 2}); err != nil {
		syscall.CloseHandle(h)
		return err
	}
	a.h = h
	for { // the device appears a moment later
		a.device, err = vhd.GetVirtualDiskPhysicalPath(h)
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			a.detach()
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(a.device), `\\.\physicaldrive`), 10, 32)
	if err != nil {
		a.detach()
		return fmt.Errorf("unexpected device %s", a.device)
	}
	a.number = uint32(n)
	return nil
}

func (a *attached) detach() error {
	err := vhd.DetachVirtualDisk(a.h)
	if cerr := syscall.CloseHandle(a.h); err == nil {
		err = cerr
	}
	return err
}

// mount finds the volume of a partition; Windows mounts it by itself.
func (a *attached) mount(ctx context.Context, p Partition, o AttachOptions) (*Volume, error) {
	deadline := time.Now().Add(20 * time.Second)
	for {
		root, err := a.volume(p.Offset)
		if err != nil {
			return nil, err
		}
		if root != "" {
			return &Volume{Root: root, unmount: func() error { return flush(root, o.ReadOnly) }}, nil
		}
		if time.Now().After(deadline) {
			return nil, errors.New("Windows shows no volume for it; the disk may be offline because a disk with the same identifier is attached")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (a *attached) volume(offset int64) (string, error) {
	buf := make([]uint16, 260)
	f, err := windows.FindFirstVolume(&buf[0], uint32(len(buf)))
	if err != nil {
		return "", err
	}
	defer windows.FindVolumeClose(f)
	for {
		name := windows.UTF16ToString(buf) // \\?\Volume{...}\
		if n, off, ok := extent(strings.TrimSuffix(name, `\`)); ok && n == a.number && off == offset {
			return name, nil
		}
		if err := windows.FindNextVolume(f, &buf[0], uint32(len(buf))); err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				return "", nil
			}
			return "", err
		}
	}
}

func extent(volume string) (disk uint32, offset int64, ok bool) {
	p, err := windows.UTF16PtrFromString(volume)
	if err != nil {
		return 0, 0, false
	}
	h, err := windows.CreateFile(p, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return 0, 0, false
	}
	defer windows.CloseHandle(h)
	const ioctlVolumeGetVolumeDiskExtents = 0x560000
	b := make([]byte, 256)
	var n uint32
	if err := windows.DeviceIoControl(h, ioctlVolumeGetVolumeDiskExtents, nil, 0, &b[0], uint32(len(b)), &n, nil); err != nil || n < 32 {
		return 0, 0, false
	}
	return binary.LittleEndian.Uint32(b[8:]), int64(binary.LittleEndian.Uint64(b[16:])), true
}

func flush(root string, readOnly bool) error {
	if readOnly {
		return nil
	}
	p, err := windows.UTF16PtrFromString(strings.TrimSuffix(root, `\`))
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return windows.FlushFileBuffers(h)
}
