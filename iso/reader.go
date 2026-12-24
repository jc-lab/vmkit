// Package iso reads files from ISO images (UDF and ISO 9660/Joliet) and
// writes UEFI-bootable ones, in pure Go: no mounting, no external tools, no
// administrator rights.
package iso

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf16"
)

const sector = 2048

// FS is the content of an ISO image. It implements [fs.FS], [fs.ReadDirFS]
// and [fs.StatFS]; names are matched case-insensitively. Opened files also
// implement [io.ReaderAt] and [io.Seeker].
type FS struct {
	r    io.ReaderAt
	c    io.Closer
	root *entry
	kids func(*entry) ([]*entry, error)
	kind string
}

type extent struct{ off, size int64 }

type entry struct {
	name    string
	dir     bool
	size    int64
	mtime   time.Time
	extents []extent
	data    []byte // embedded in the UDF file entry
	loaded  bool
	entries []*entry
}

// Open opens an ISO file.
func Open(name string) (*FS, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	i, err := New(f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	i.c = f
	return i, nil
}

// New reads an ISO from r. UDF is preferred, because Windows media keep only
// a readme in their ISO 9660 part.
func New(r io.ReaderAt) (*FS, error) {
	i := &FS{r: r}
	uerr := i.openUDF()
	if uerr == nil {
		i.kind = "udf"
		return i, nil
	}
	if err := i.openISO9660(); err != nil {
		return nil, fmt.Errorf("not a readable ISO (udf: %v; iso9660: %w)", uerr, err)
	}
	return i, nil
}

// Kind is "udf", "joliet" or "iso9660".
func (i *FS) Kind() string { return i.kind }

// Close closes the file opened by Open.
func (i *FS) Close() error {
	if i.c == nil {
		return nil
	}
	return i.c.Close()
}

func (i *FS) children(e *entry) ([]*entry, error) {
	if !e.loaded {
		k, err := i.kids(e)
		if err != nil {
			return nil, err
		}
		e.entries, e.loaded = k, true
	}
	return e.entries, nil
}

func (i *FS) find(op, name string) (*entry, error) {
	name = strings.ReplaceAll(name, `\`, "/")
	name = strings.TrimPrefix(path.Clean("/"+name), "/")
	e := i.root
	if name == "" {
		return e, nil
	}
next:
	for _, p := range strings.Split(name, "/") {
		if !e.dir {
			return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
		}
		kids, err := i.children(e)
		if err != nil {
			return nil, &fs.PathError{Op: op, Path: name, Err: err}
		}
		for _, k := range kids {
			if strings.EqualFold(k.name, p) {
				e = k
				continue next
			}
		}
		return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	}
	return e, nil
}

// Open implements [fs.FS] and takes only valid fs paths; the other methods
// also accept Windows style paths.
func (i *FS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) || strings.Contains(name, `\`) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	e, err := i.find("open", name)
	if err != nil {
		return nil, err
	}
	return &File{fs: i, e: e}, nil
}

// OpenFile opens a regular file for random access.
func (i *FS) OpenFile(name string) (*File, error) {
	e, err := i.find("open", name)
	if err != nil {
		return nil, err
	}
	if e.dir {
		return nil, &fs.PathError{Op: "open", Path: name, Err: errors.New("is a directory")}
	}
	return &File{fs: i, e: e}, nil
}

// Stat implements [fs.StatFS].
func (i *FS) Stat(name string) (fs.FileInfo, error) {
	e, err := i.find("stat", name)
	if err != nil {
		return nil, err
	}
	return info{e}, nil
}

// ReadDir implements [fs.ReadDirFS].
func (i *FS) ReadDir(name string) ([]fs.DirEntry, error) {
	e, err := i.find("readdir", name)
	if err != nil {
		return nil, err
	}
	if !e.dir {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: errors.New("not a directory")}
	}
	kids, err := i.children(e)
	if err != nil {
		return nil, err
	}
	out := make([]fs.DirEntry, len(kids))
	for n, k := range kids {
		out[n] = fs.FileInfoToDirEntry(info{k})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name() < out[b].Name() })
	return out, nil
}

type info struct{ e *entry }

func (n info) Name() string {
	if n.e.name == "" {
		return "."
	}
	return n.e.name
}
func (n info) Size() int64        { return n.e.size }
func (n info) ModTime() time.Time { return n.e.mtime }
func (n info) IsDir() bool        { return n.e.dir }
func (n info) Sys() any           { return nil }
func (n info) Mode() fs.FileMode {
	if n.e.dir {
		return fs.ModeDir | 0o555
	}
	return 0o444
}

// File is an open file of an ISO image.
type File struct {
	fs  *FS
	e   *entry
	pos int64
	lst int
}

func (f *File) Stat() (fs.FileInfo, error) { return info{f.e}, nil }
func (f *File) Close() error               { return nil }

// Size returns the file size.
func (f *File) Size() int64 { return f.e.size }

func (f *File) Read(p []byte) (int, error) {
	n, err := f.ReadAt(p, f.pos)
	f.pos += int64(n)
	if n > 0 && err == io.EOF {
		err = nil
	}
	return n, err
}

func (f *File) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		off += f.pos
	case io.SeekEnd:
		off += f.e.size
	}
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	f.pos = off
	return off, nil
}

func (f *File) ReadDir(n int) ([]fs.DirEntry, error) {
	kids, err := f.fs.children(f.e)
	if err != nil {
		return nil, err
	}
	rest := kids[f.lst:]
	if n > 0 {
		if len(rest) == 0 {
			return nil, io.EOF
		}
		rest = rest[:min(n, len(rest))]
	}
	f.lst += len(rest)
	out := make([]fs.DirEntry, len(rest))
	for i, k := range rest {
		out[i] = fs.FileInfoToDirEntry(info{k})
	}
	return out, nil
}

func (f *File) ReadAt(p []byte, off int64) (int, error) {
	if f.e.dir {
		return 0, errors.New("is a directory")
	}
	if off >= f.e.size {
		return 0, io.EOF
	}
	short := false
	if rest := f.e.size - off; int64(len(p)) > rest {
		p, short = p[:rest], true
	}
	n, err := readExtents(f.fs.r, f.e, p, off)
	if err == nil && short {
		err = io.EOF
	}
	return n, err
}

func readExtents(r io.ReaderAt, e *entry, p []byte, off int64) (int, error) {
	if e.data != nil {
		return copy(p, e.data[min(off, int64(len(e.data))):]), nil
	}
	done := 0
	for _, x := range e.extents {
		if off >= x.size {
			off -= x.size
			continue
		}
		n := int(min(int64(len(p)-done), x.size-off))
		if x.off < 0 { // not recorded
			clear(p[done : done+n])
		} else if _, err := r.ReadAt(p[done:done+n], x.off+off); err != nil {
			return done, err
		}
		done += n
		off = 0
		if done == len(p) {
			return done, nil
		}
	}
	if done < len(p) {
		return done, io.ErrUnexpectedEOF
	}
	return done, nil
}

// ---- UDF ----

type udf struct {
	i    *FS
	part int64 // partition start in bytes
}

func tag(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }

func (i *FS) sectorAt(n int64) ([]byte, error) {
	b := make([]byte, sector)
	_, err := i.r.ReadAt(b, n*sector)
	return b, err
}

func (i *FS) openUDF() error {
	le := binary.LittleEndian
	b, err := i.sectorAt(256)
	if err != nil {
		return err
	}
	if tag(b) != 2 {
		return errors.New("no anchor descriptor")
	}
	vds, n := int64(le.Uint32(b[20:])), int64(le.Uint32(b[16:]))/sector
	u := &udf{i: i, part: -1}
	fsd := int64(-1)
	for s := vds; s < vds+n; s++ {
		if b, err = i.sectorAt(s); err != nil {
			return err
		}
		switch tag(b) {
		case 5:
			u.part = int64(le.Uint32(b[188:])) * sector
		case 6:
			if le.Uint32(b[212:]) != sector {
				return fmt.Errorf("block size %d", le.Uint32(b[212:]))
			}
			if maps := le.Uint32(b[268:]); maps != 1 || b[440] != 1 {
				return errors.New("unsupported partition map")
			}
			fsd = int64(le.Uint32(b[252:]))
		case 8:
			s = vds + n
		}
	}
	if u.part < 0 || fsd < 0 {
		return errors.New("no partition or volume descriptor")
	}
	if b, err = i.sectorAt(u.part/sector + fsd); err != nil {
		return err
	}
	if tag(b) != 256 {
		return errors.New("no file set descriptor")
	}
	root := &entry{}
	if err := u.load(root, int64(le.Uint32(b[404:]))); err != nil {
		return err
	}
	i.root, i.kids = root, u.list
	return nil
}

// load fills e from the file entry at logical block lbn.
func (u *udf) load(e *entry, lbn int64) error {
	le := binary.LittleEndian
	b, err := u.i.sectorAt(u.part/sector + lbn)
	if err != nil {
		return err
	}
	var base, eaLen, adLen int64
	switch tag(b) {
	case 261:
		base, eaLen, adLen = 176, int64(le.Uint32(b[168:])), int64(le.Uint32(b[172:]))
		e.mtime = udfTime(b[84:])
	case 266:
		base, eaLen, adLen = 216, int64(le.Uint32(b[208:])), int64(le.Uint32(b[212:]))
		e.mtime = udfTime(b[92:])
	default:
		return fmt.Errorf("unexpected descriptor %d", tag(b))
	}
	e.dir = b[16+11] == 4
	e.size = int64(le.Uint64(b[56:]))
	if base+eaLen+adLen > sector {
		return errors.New("file entry larger than a block")
	}
	ads := b[base+eaLen : base+eaLen+adLen]
	step := 0
	switch le.Uint16(b[16+18:]) & 7 {
	case 0:
		step = 8
	case 1:
		step = 16
	case 3:
		e.data = append([]byte{}, ads...)
		return nil
	default:
		return errors.New("unsupported allocation descriptors")
	}
	for hops := 0; len(ads) >= step; {
		l := le.Uint32(ads)
		size, kind, pos := int64(l&0x3fffffff), l>>30, int64(le.Uint32(ads[4:]))
		ads = ads[step:]
		if size == 0 {
			break
		}
		if kind == 3 { // continued in another block
			if hops++; hops > 1000 {
				return errors.New("allocation descriptor loop")
			}
			nb, err := u.i.sectorAt(u.part/sector + pos)
			if err != nil {
				return err
			}
			if tag(nb) != 258 {
				return errors.New("bad allocation extent")
			}
			n := int64(le.Uint32(nb[20:]))
			if 24+n > sector {
				return errors.New("bad allocation extent")
			}
			ads = nb[24 : 24+n]
			continue
		}
		off := u.part + pos*sector
		if kind != 0 {
			off = -1
		}
		e.extents = append(e.extents, extent{off, size})
	}
	return nil
}

func (u *udf) list(dir *entry) ([]*entry, error) {
	le := binary.LittleEndian
	b := make([]byte, dir.size)
	if _, err := readExtents(u.i.r, dir, b, 0); err != nil {
		return nil, err
	}
	var out []*entry
	for len(b) >= 38 {
		if tag(b) != 257 {
			return nil, errors.New("corrupt directory")
		}
		flags, nameLen, implLen := b[18], int(b[19]), int(le.Uint16(b[36:]))
		size := (38 + implLen + nameLen + 3) &^ 3
		if size > len(b) {
			return nil, errors.New("corrupt directory")
		}
		if flags&0x0c == 0 && nameLen > 1 { // neither deleted nor the parent
			e := &entry{}
			if err := u.load(e, int64(le.Uint32(b[24:]))); err != nil {
				return nil, err
			}
			e.name = dstring(b[38+implLen : 38+implLen+nameLen])
			out = append(out, e)
		}
		b = b[size:]
	}
	return out, nil
}

func dstring(b []byte) string {
	if b[0] == 16 {
		return utf16be(b[1:])
	}
	r := make([]rune, 0, len(b))
	for _, c := range b[1:] {
		r = append(r, rune(c))
	}
	return string(r)
}

func utf16be(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.BigEndian.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}

func udfTime(b []byte) time.Time {
	y := int(int16(binary.LittleEndian.Uint16(b[2:])))
	if y == 0 {
		return time.Time{}
	}
	tz := int(int16(binary.LittleEndian.Uint16(b)<<4)) >> 4
	if tz == -2047 {
		tz = 0
	}
	return time.Date(y, time.Month(b[4]), int(b[5]), int(b[6]), int(b[7]), int(b[8]), 0, time.FixedZone("", tz*60))
}

// ---- ISO 9660 / Joliet ----

func (i *FS) openISO9660() error {
	var pvd, svd []byte
	for s := int64(16); s < 64; s++ {
		b, err := i.sectorAt(s)
		if err != nil {
			return err
		}
		if string(b[1:6]) != "CD001" {
			return errors.New("no volume descriptor")
		}
		if b[0] == 1 && pvd == nil {
			pvd = b
		}
		if b[0] == 2 && b[88] == '%' && b[89] == '/' {
			svd = b
		}
		if b[0] == 255 {
			break
		}
	}
	d, joliet := pvd, false
	i.kind = "iso9660"
	if svd != nil {
		d, joliet, i.kind = svd, true, "joliet"
	}
	if d == nil {
		return errors.New("no primary volume descriptor")
	}
	root, _ := dirRecord(d[156:190], joliet)
	root.name = ""
	i.root = root
	i.kids = func(e *entry) ([]*entry, error) {
		b := make([]byte, e.size)
		if _, err := readExtents(i.r, e, b, 0); err != nil {
			return nil, err
		}
		var out []*entry
		var open *entry // a file continued in the next record
		for off := 0; off < len(b); {
			n := int(b[off])
			if n == 0 { // records do not cross sectors
				off = (off/sector + 1) * sector
				continue
			}
			if n < 34 || off+n > len(b) {
				return nil, errors.New("corrupt directory")
			}
			rec := b[off : off+n]
			off += n
			if rec[32] == 1 && rec[33] <= 1 { // . and ..
				continue
			}
			k, more := dirRecord(rec, joliet)
			if open != nil {
				open.extents = append(open.extents, k.extents...)
				open.size += k.size
			} else {
				out = append(out, k)
				open = k
			}
			if !more {
				open = nil
			}
		}
		return out, nil
	}
	return nil
}

func dirRecord(b []byte, joliet bool) (*entry, bool) {
	le := binary.LittleEndian
	e := &entry{size: int64(le.Uint32(b[10:])), dir: b[25]&2 != 0}
	e.extents = []extent{{int64(le.Uint32(b[2:])) * sector, e.size}}
	e.mtime = time.Date(1900+int(b[18]), time.Month(b[19]), int(b[20]), int(b[21]), int(b[22]), int(b[23]), 0,
		time.FixedZone("", int(int8(b[24]))*15*60))
	raw := b[33 : 33+int(b[32])]
	if joliet {
		e.name = utf16be(raw)
	} else {
		e.name = string(raw)
	}
	if n, _, ok := strings.Cut(e.name, ";"); ok {
		e.name = strings.TrimSuffix(n, ".")
	}
	return e, b[25]&0x80 != 0
}
