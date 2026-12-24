// Package disk creates virtual disks and edits the files in them from the
// host, while no machine uses them.
//
// Windows attaches VHD and VHDX by itself. Linux attaches every format that
// QEMU knows through qemu-nbd and mounts the partitions; for NTFS the driver
// can be chosen. Both need administrator rights.
//
// Never attach a disk writable that is the parent of other disks: that
// breaks all disks that depend on it.
package disk

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// NTFS drivers of Linux.
const (
	NTFSAuto   = "auto"    // ntfs-3g if it is installed, else ntfs3, else ntfs
	NTFS3G     = "ntfs-3g" // FUSE, the most compatible one
	NTFS3      = "ntfs3"   // in the kernel since 5.15
	NTFSKernel = "ntfs"    // in the kernel; it can write since 7.1
)

// ErrReadOnly is returned when a volume that should be writable is not, for
// example because Windows is hibernated (fast startup) in it.
var ErrReadOnly = errors.New("the volume is read-only; Windows may be hibernated (fast startup) or was not shut down cleanly")

// Info describes a disk file.
type Info struct {
	Path        string `json:"path"`
	Format      string `json:"format"`
	VirtualSize int64  `json:"virtualSize"`
	ActualSize  int64  `json:"actualSize"`
	Parent      string `json:"parent,omitempty"`
}

// CreateOptions describe a new disk. The format follows from the extension:
// .vhdx, .vhd, .qcow2, .vmdk, .raw or .img.
type CreateOptions struct {
	Size   int64
	Parent string // store only the differences to this disk
}

// Format returns the disk format of a file name, "" if it is not known.
func Format(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".vhdx", ".avhdx":
		return "vhdx"
	case ".vhd", ".avhd":
		return "vpc"
	case ".qcow2":
		return "qcow2"
	case ".vmdk":
		return "vmdk"
	case ".raw", ".img":
		return "raw"
	}
	return ""
}

// Create makes a disk. It does not replace a file.
func Create(ctx context.Context, path string, o CreateOptions) error {
	f := Format(path)
	if f == "" {
		return fmt.Errorf("%s: unknown disk format", path)
	}
	if o.Parent == "" && o.Size <= 0 {
		return errors.New("a new disk needs a size")
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%s: %w", path, fs.ErrExist)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if nativeFormat(f) {
		return createNative(path, o)
	}
	args := []string{"create", "-q", "-f", f}
	if o.Parent != "" {
		if f != "qcow2" {
			return fmt.Errorf("a %s disk with a parent: %w", f, errors.ErrUnsupported)
		}
		p, err := filepath.Abs(o.Parent)
		if err != nil {
			return err
		}
		i, err := Stat(ctx, p)
		if err != nil {
			return err
		}
		args = append(args, "-b", p, "-F", i.Format)
	}
	args = append(args, path)
	if o.Size > 0 {
		args = append(args, fmt.Sprint(o.Size))
	}
	_, err := qemuImg(ctx, args...)
	return err
}

// Stat describes a disk.
func Stat(ctx context.Context, path string) (Info, error) {
	st, err := os.Stat(path)
	if err != nil {
		return Info{}, err
	}
	f := Format(path)
	if nativeFormat(f) {
		return statNative(path, f)
	}
	args := []string{"info", "--output=json", "-U"}
	if f == "raw" || st.Mode()&fs.ModeDevice != 0 {
		args = append(args, "-f", "raw") // the contents must not decide
	}
	out, err := qemuImg(ctx, append(args, path)...)
	if err != nil {
		return Info{}, err
	}
	var i struct {
		Format  string `json:"format"`
		Virtual int64  `json:"virtual-size"`
		Actual  int64  `json:"actual-size"`
		Backing string `json:"full-backing-filename"`
	}
	if err := json.Unmarshal(out, &i); err != nil {
		return Info{}, err
	}
	return Info{Path: path, Format: i.Format, VirtualSize: i.Virtual, ActualSize: i.Actual, Parent: i.Backing}, nil
}

// Convert copies a disk into another format with qemu-img.
func Convert(ctx context.Context, src, dst string) error {
	f := Format(dst)
	if f == "" {
		return fmt.Errorf("%s: unknown disk format", dst)
	}
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("%s: %w", dst, fs.ErrExist)
	}
	args := []string{"convert", "-O", f}
	if sf := Format(src); sf != "" {
		args = append(args, "-f", sf)
	}
	if f == "vhdx" {
		args = append(args, "-o", "subformat=dynamic")
	}
	if _, err := qemuImg(ctx, append(args, src, dst)...); err != nil {
		os.Remove(dst)
		return err
	}
	return nil
}

func qemuImg(ctx context.Context, args ...string) ([]byte, error) {
	name := "qemu-img"
	if _, err := exec.LookPath(name); err != nil {
		if p := filepath.Join(os.Getenv("ProgramFiles"), "qemu", "qemu-img.exe"); os.Getenv("ProgramFiles") != "" {
			name = p
		}
	}
	return output(ctx, name, args...)
}

func output(ctx context.Context, name string, args ...string) ([]byte, error) {
	var e bytes.Buffer
	c := exec.CommandContext(ctx, name, args...)
	c.Stderr = &e
	out, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %s", filepath.Base(name), err, strings.TrimSpace(e.String()))
	}
	return out, nil
}

// ---- partitions ----

// Partition is a partition of an attached disk.
type Partition struct {
	Number int    `json:"number"`
	Offset int64  `json:"offset"`
	Size   int64  `json:"size"`
	Type   string `json:"type"` // GPT type GUID or MBR type such as "0x07"
	Name   string `json:"name,omitempty"`
	// FS is the file system: ntfs, fat, refs, bitlocker, ext or "".
	FS string `json:"fs,omitempty"`
}

// readPartitions reads GPT, or MBR with its primary partitions.
func readPartitions(r io.ReaderAt) ([]Partition, error) {
	mbr := make([]byte, 4096)
	if _, err := r.ReadAt(mbr, 0); err != nil {
		return nil, fmt.Errorf("partition table: %w", err)
	}
	if mbr[510] != 0x55 || mbr[511] != 0xaa {
		return nil, errors.New("the disk has no partition table")
	}
	le := binary.LittleEndian
	var ps []Partition
	gpt := false
	for i := range 4 {
		e := mbr[446+16*i:]
		if e[4] == 0xee {
			gpt = true
		}
		if e[4] == 0 {
			continue
		}
		ps = append(ps, Partition{Number: i + 1, Offset: int64(le.Uint32(e[8:])) * 512, Size: int64(le.Uint32(e[12:])) * 512, Type: fmt.Sprintf("0x%02x", e[4])})
	}
	if gpt {
		var err error
		if ps, err = readGPT(r); err != nil {
			return nil, err
		}
	}
	for i := range ps {
		ps[i].FS = detectFS(r, ps[i].Offset)
	}
	return ps, nil
}

func readGPT(r io.ReaderAt) ([]Partition, error) {
	le := binary.LittleEndian
	for _, sector := range []int64{512, 4096} {
		h := make([]byte, 4096)
		if _, err := r.ReadAt(h, sector&^4095); err != nil {
			return nil, err
		}
		h = h[sector&4095:]
		if string(h[:8]) != "EFI PART" {
			continue
		}
		n, size := int(le.Uint32(h[80:])), int(le.Uint32(h[84:]))
		if n > 1024 || size < 128 || size > 4096 {
			return nil, errors.New("GPT: unusual entry table")
		}
		// Devices are read in whole blocks.
		start := int64(le.Uint64(h[72:])) * sector
		skip := int(start & 4095)
		buf := make([]byte, (skip+n*size+4095)&^4095)
		if _, err := r.ReadAt(buf, start-int64(skip)); err != nil {
			return nil, fmt.Errorf("GPT: %w", err)
		}
		var ps []Partition
		for i := range n {
			e := buf[skip+i*size:][:size]
			if bytes.Equal(e[:16], make([]byte, 16)) {
				continue
			}
			first, last := int64(le.Uint64(e[32:])), int64(le.Uint64(e[40:]))
			var name []uint16
			for j := 56; j < 128; j += 2 {
				if c := le.Uint16(e[j:]); c != 0 {
					name = append(name, c)
				} else {
					break
				}
			}
			ps = append(ps, Partition{Number: i + 1, Offset: first * sector, Size: (last - first + 1) * sector,
				Type: guidString(e[:16]), Name: utf16String(name)})
		}
		return ps, nil
	}
	return nil, errors.New("GPT: no header")
}

func guidString(b []byte) string {
	le := binary.LittleEndian
	return fmt.Sprintf("%08x-%04x-%04x-%x-%x", le.Uint32(b), le.Uint16(b[4:]), le.Uint16(b[6:]), b[8:10], b[10:16])
}

func detectFS(r io.ReaderAt, off int64) string {
	b := make([]byte, 4096)
	if _, err := r.ReadAt(b, off&^4095); err != nil || off&4095 != 0 {
		return ""
	}
	switch {
	case string(b[3:11]) == "NTFS    ":
		return "ntfs"
	case string(b[3:11]) == "-FVE-FS-":
		return "bitlocker"
	case string(b[3:7]) == "ReFS":
		return "refs"
	case string(b[82:87]) == "FAT32", string(b[54:57]) == "FAT":
		return "fat"
	case b[1080] == 0x53 && b[1081] == 0xef:
		return "ext"
	}
	return ""
}

// ---- volumes ----

// AttachOptions control access to a disk.
type AttachOptions struct {
	ReadOnly bool
	// NTFS is the driver to use on Linux; empty means NTFSAuto.
	NTFS string
}

// Disk is a disk attached to the host. Close it before a machine uses it.
type Disk struct {
	Partitions []Partition
	o          AttachOptions
	att        attached
	volumes    map[int]*Volume
}

// Attach makes the partitions of a disk accessible.
func Attach(ctx context.Context, path string, o AttachOptions) (*Disk, error) {
	switch o.NTFS {
	case "", NTFSAuto, NTFS3G, NTFS3, NTFSKernel:
	default:
		return nil, fmt.Errorf("unknown NTFS driver %q (auto, ntfs-3g, ntfs3 or ntfs)", o.NTFS)
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	d := &Disk{o: o, volumes: map[int]*Volume{}}
	if err := d.att.attach(ctx, path, o); err != nil {
		return nil, fmt.Errorf("attach %s: %w", path, err)
	}
	f, err := os.Open(d.att.device)
	if err == nil {
		d.Partitions, err = readPartitions(f)
		f.Close()
	}
	if err != nil {
		d.att.detach()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return d, nil
}

// Close unmounts the volumes and detaches the disk.
func (d *Disk) Close() error {
	var errs []error
	for n, v := range d.volumes {
		if err := v.unmount(); err != nil {
			errs = append(errs, fmt.Errorf("partition %d: %w", n, err))
			continue
		}
		delete(d.volumes, n)
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return d.att.detach()
}

// Volume gives access to the files of a partition.
type Volume struct {
	// Root is the host directory of the volume.
	Root    string
	unmount func() error
}

// Mount gives access to a partition by number.
func (d *Disk) Mount(ctx context.Context, number int) (*Volume, error) {
	if v := d.volumes[number]; v != nil {
		return v, nil
	}
	for _, p := range d.Partitions {
		if p.Number != number {
			continue
		}
		switch p.FS {
		case "":
			return nil, fmt.Errorf("partition %d has no known file system", number)
		case "bitlocker":
			return nil, fmt.Errorf("partition %d is encrypted with BitLocker", number)
		}
		v, err := d.att.mount(ctx, p, d.o)
		if err != nil {
			return nil, fmt.Errorf("mount partition %d (%s): %w", number, p.FS, err)
		}
		d.volumes[number] = v
		return v, nil
	}
	return nil, fmt.Errorf("the disk has no partition %d", number)
}

// Windows mounts the partition that has a Windows installation. If there is
// none, but only one NTFS partition, it takes that one.
func (d *Disk) Windows(ctx context.Context) (*Volume, error) {
	var ntfs []*Volume
	var last error
	for _, p := range d.Partitions {
		if p.FS != "ntfs" {
			continue
		}
		v, err := d.Mount(ctx, p.Number)
		if err != nil {
			last = err
			continue
		}
		ntfs = append(ntfs, v)
		if f, err := v.Path(`Windows\System32\config\SYSTEM`); err == nil && isFile(f) {
			return v, nil
		}
	}
	if len(ntfs) == 1 && last == nil {
		return ntfs[0], nil
	}
	if last != nil {
		return nil, last
	}
	return nil, errors.New("the disk has no Windows installation; choose a partition")
}

func isFile(p string) bool { st, err := os.Stat(p); return err == nil && st.Mode().IsRegular() }

// Path returns the host path of a path in the volume, such as
// C:\Windows\Temp. Case does not matter. Parts that do not exist are kept as
// they are. Links that lead out of the volume are refused.
func (v *Volume) Path(name string) (string, error) {
	name = strings.ReplaceAll(name, `\`, "/")
	if len(name) >= 2 && name[1] == ':' {
		name = name[2:]
	}
	p := v.Root
	missing := false
	for _, part := range strings.Split(name, "/") {
		switch part {
		case "", ".":
			continue
		case "..":
			return "", fmt.Errorf("%q: .. is not allowed", name)
		}
		if strings.ContainsAny(part, ":\x00") {
			return "", fmt.Errorf("%q: invalid name", name)
		}
		next := filepath.Join(p, part)
		if !missing {
			st, err := os.Lstat(next)
			if errors.Is(err, fs.ErrNotExist) {
				if found, ok := findFold(p, part); ok {
					next = filepath.Join(p, found)
					st, err = os.Lstat(next)
				}
			}
			switch {
			case errors.Is(err, fs.ErrNotExist):
				missing = true
			case err != nil:
				return "", err
			case st.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0:
				return "", fmt.Errorf("%s is a link; use the path it points to", next)
			}
		}
		p = next
	}
	return p, nil
}

func findFold(dir, name string) (string, bool) {
	es, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	for _, e := range es {
		if strings.EqualFold(e.Name(), name) {
			return e.Name(), true
		}
	}
	return "", false
}

// Put copies a host file or directory into the volume.
func (v *Volume) Put(local, name string) error {
	dst, err := v.Path(name)
	if err != nil {
		return err
	}
	return copyTree(local, dst)
}

// Get copies a file or directory of the volume to the host.
func (v *Volume) Get(name, local string) error {
	src, err := v.Path(name)
	if err != nil {
		return err
	}
	return copyTree(src, local)
}

// Remove deletes a file, or a directory with its contents.
func (v *Volume) Remove(name string) error {
	p, err := v.Path(name)
	if err != nil {
		return err
	}
	if p == v.Root {
		return errors.New("refusing to delete the whole volume")
	}
	if _, err := os.Lstat(p); err != nil {
		return err
	}
	return os.RemoveAll(p)
}

// List returns the entries of a directory.
func (v *Volume) List(name string) ([]fs.DirEntry, error) {
	p, err := v.Path(name)
	if err != nil {
		return nil, err
	}
	return os.ReadDir(p)
}

// copyTree copies files and directories and skips links.
func copyTree(src, dst string) error {
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return copyFile(src, dst, st)
	}
	return filepath.WalkDir(src, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		if e.IsDir() {
			return os.MkdirAll(to, 0o755)
		}
		if !e.Type().IsRegular() {
			return nil
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		return copyFile(p, to, fi)
	})
}

func copyFile(src, dst string, st fs.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Chtimes(dst, st.ModTime(), st.ModTime())
}
