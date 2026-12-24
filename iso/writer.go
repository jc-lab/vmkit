package iso

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf16"
)

// Builder collects the files of a new ISO image. The image has ISO 9660
// names (as given, uppercase) and Joliet names, and boots through UEFI when
// EFIBoot is set.
type Builder struct {
	Label   string // volume label, up to 16 characters
	EFIBoot string // path in the image of a FAT boot image (such as efisys.bin)

	files map[string]*item
}

type item struct {
	name     string
	dir      bool
	size     int64
	open     func() (io.ReadCloser, error)
	kids     []*item
	sorted   [2][]*item // kids in primary and Joliet order
	parent   *item
	lba      int64
	pdir     [2]int64 // directory extent, primary and Joliet
	pdirSize [2]int64
	num      [2]int
}

// AddBytes adds a file with the given contents. Slashes separate folders.
func (b *Builder) AddBytes(name string, data []byte) {
	b.Add(name, int64(len(data)), func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil })
}

// AddFile adds a host file.
func (b *Builder) AddFile(name, src string) error {
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	b.Add(name, st.Size(), func() (io.ReadCloser, error) { return os.Open(src) })
	return nil
}

// Add adds a file of a known size read from open.
func (b *Builder) Add(name string, size int64, open func() (io.ReadCloser, error)) {
	if b.files == nil {
		b.files = map[string]*item{}
	}
	name = strings.Trim(path.Clean("/"+strings.ReplaceAll(name, `\`, "/")), "/")
	b.files[strings.ToLower(name)] = &item{name: name, size: size, open: open}
}

func (b *Builder) tree() (*item, []*item, error) {
	root := &item{dir: true}
	root.parent = root
	dirs := map[string]*item{"": root}
	var get func(p string) *item
	get = func(p string) *item {
		k := strings.ToLower(p)
		if d := dirs[k]; d != nil {
			return d
		}
		pp := path.Dir(p)
		if pp == "." {
			pp = ""
		}
		d := &item{name: path.Base(p), dir: true, parent: get(pp)}
		d.parent.kids = append(d.parent.kids, d)
		dirs[k] = d
		return d
	}
	var files []*item
	for _, f := range b.files {
		if f.size >= 4<<30 {
			return nil, nil, fmt.Errorf("%s: files of 4 GiB and more are not supported", f.name)
		}
		pp := path.Dir(f.name)
		if pp == "." {
			pp = ""
		}
		c := *f
		c.name, c.parent = path.Base(f.name), get(pp)
		c.parent.kids = append(c.parent.kids, &c)
		files = append(files, &c)
	}
	sort.Slice(files, func(i, j int) bool { return fullName(files[i]) < fullName(files[j]) })
	return root, files, nil
}

func fullName(i *item) string {
	if i.parent == i {
		return ""
	}
	return fullName(i.parent) + "/" + strings.ToLower(i.name)
}

func encName(s string, joliet bool) []byte {
	if !joliet {
		return []byte(strings.ToUpper(s))
	}
	u := utf16.Encode([]rune(s))
	out := make([]byte, 2*len(u))
	for i, c := range u {
		binary.BigEndian.PutUint16(out[2*i:], c)
	}
	return out
}

func sectors(n int64) int64 { return (n + sector - 1) / sector }

func recordLen(n int) int { return (33 + n + 1) &^ 1 }

// layoutDir returns the size of a directory's records.
func layoutDir(d *item, v int) int64 {
	off := 2 * recordLen(1)
	for _, k := range d.sorted[v] {
		n := recordLen(len(encName(k.name, v == 1)))
		if off%sector+n > sector {
			off = (off/sector + 1) * sector
		}
		off += n
	}
	return sectors(int64(off)) * sector
}

func both32(b []byte, v uint32) {
	binary.LittleEndian.PutUint32(b, v)
	binary.BigEndian.PutUint32(b[4:], v)
}

func both16(b []byte, v uint16) {
	binary.LittleEndian.PutUint16(b, v)
	binary.BigEndian.PutUint16(b[2:], v)
}

func record(name []byte, lba, size int64, dir bool, t time.Time) []byte {
	b := make([]byte, recordLen(len(name)))
	b[0] = byte(len(b))
	both32(b[2:], uint32(lba))
	both32(b[10:], uint32(size))
	copy(b[18:], []byte{byte(t.Year() - 1900), byte(t.Month()), byte(t.Day()), byte(t.Hour()), byte(t.Minute()), byte(t.Second()), 0})
	if dir {
		b[25] = 2
	}
	both16(b[28:], 1)
	b[32] = byte(len(name))
	copy(b[33:], name)
	return b
}

// WriteFile writes the image to a new file.
func (b *Builder) WriteFile(name string) (err error) {
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	f, err := os.Create(name)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(name)
		}
	}()
	w := bufio.NewWriterSize(f, 1<<20)
	if err := b.Write(w); err != nil {
		return err
	}
	return w.Flush()
}

// Write writes the image.
func (b *Builder) Write(w io.Writer) error {
	root, files, err := b.tree()
	if err != nil {
		return err
	}
	now := time.Now().UTC()

	// Directories in path table order (breadth first, sorted by name).
	var dirs [2][]*item
	for v := 0; v < 2; v++ {
		queue := []*item{root}
		for len(queue) > 0 {
			d := queue[0]
			queue = queue[1:]
			dirs[v] = append(dirs[v], d)
			d.num[v] = len(dirs[v])
			kids := append([]*item(nil), d.kids...)
			sort.Slice(kids, func(i, j int) bool {
				return bytes.Compare(encName(kids[i].name, v == 1), encName(kids[j].name, v == 1)) < 0
			})
			d.sorted[v] = kids
			for _, k := range kids {
				if k.dir {
					queue = append(queue, k)
				} else if len(encName(k.name, v == 1)) > 200 {
					return fmt.Errorf("%s: name too long", k.name)
				}
			}
		}
	}
	pathTable := func(v int, order binary.ByteOrder) []byte {
		var out []byte
		for _, d := range dirs[v] {
			name := encName(d.name, v == 1)
			if d == root {
				name = []byte{0}
			}
			e := make([]byte, 8+(len(name)+1)&^1)
			e[0] = byte(len(name))
			order.PutUint32(e[2:], uint32(d.pdir[v]))
			order.PutUint16(e[6:], uint16(d.parent.num[v]))
			copy(e[8:], name)
			out = append(out, e...)
		}
		return out
	}

	// Layout: system area, descriptors, boot catalog, path tables,
	// directories, files.
	const pvdLBA, bootLBA, svdLBA, endLBA, catLBA = 16, 17, 18, 19, 20
	next := int64(21)
	var ptSize, ptL, ptM [2]int64
	for v := 0; v < 2; v++ {
		ptSize[v] = int64(len(pathTable(v, binary.LittleEndian)))
		ptL[v] = next
		next += sectors(ptSize[v])
		ptM[v] = next
		next += sectors(ptSize[v])
	}
	for v := 0; v < 2; v++ {
		for _, d := range dirs[v] {
			d.pdir[v], d.pdirSize[v] = next, layoutDir(d, v)
			next += sectors(d.pdirSize[v])
		}
	}
	var boot *item
	for _, f := range files {
		f.lba = next
		next += sectors(f.size)
		if b.EFIBoot != "" && fullName(f) == strings.ToLower(path.Clean("/"+b.EFIBoot)) {
			boot = f
		}
	}
	if b.EFIBoot != "" && boot == nil {
		return fmt.Errorf("boot image %s is not in the ISO", b.EFIBoot)
	}
	total := next

	o := &out{w: w}
	o.pad(16)
	desc := func(v int) []byte {
		d := make([]byte, sector)
		d[0] = byte(v + 1)
		copy(d[1:], "CD001\x01")
		text := func(off, n int, s string) {
			if v == 0 {
				copy(d[off:off+n], bytes.Repeat([]byte{' '}, n))
				copy(d[off:off+n], strings.ToUpper(s))
				return
			}
			for i := 0; i+1 < n; i += 2 {
				d[off+i+1] = ' '
			}
			copy(d[off:off+n&^1], encName(s, true))
		}
		text(8, 32, "")
		label := b.Label
		if r := []rune(label); len(r) > 16 {
			label = string(r[:16])
		}
		text(40, 32, label)
		both32(d[80:], uint32(total))
		if v == 1 {
			copy(d[88:], "%/E")
		}
		both16(d[120:], 1)
		both16(d[124:], 1)
		both16(d[128:], sector)
		both32(d[132:], uint32(ptSize[v]))
		binary.LittleEndian.PutUint32(d[140:], uint32(ptL[v]))
		binary.BigEndian.PutUint32(d[148:], uint32(ptM[v]))
		copy(d[156:], record([]byte{0}, root.pdir[v], root.pdirSize[v], true, now))
		for _, f := range [][2]int{{190, 128}, {318, 128}, {446, 128}, {574, 128}, {702, 37}, {739, 37}, {776, 37}} {
			text(f[0], f[1], "")
		}
		ts := now.Format("20060102150405") + "00"
		for _, off := range []int{813, 830} {
			copy(d[off:], ts)
		}
		for _, off := range []int{847, 864} {
			copy(d[off:], strings.Repeat("0", 16))
		}
		d[881] = 1
		return d
	}
	o.write(desc(0))
	br := make([]byte, sector)
	copy(br[1:], "CD001\x01")
	if boot != nil {
		copy(br[7:], "EL TORITO SPECIFICATION")
		binary.LittleEndian.PutUint32(br[71:], catLBA)
	}
	o.write(br)
	o.write(desc(1))
	end := make([]byte, sector)
	end[0] = 255
	copy(end[1:], "CD001\x01")
	o.write(end)
	cat := make([]byte, sector)
	if boot != nil {
		cat[0], cat[1] = 1, 0xEF // validation entry, platform EFI
		cat[30], cat[31] = 0x55, 0xAA
		var sum uint16
		for i := 0; i < 32; i += 2 {
			sum += binary.LittleEndian.Uint16(cat[i:])
		}
		binary.LittleEndian.PutUint16(cat[28:], -sum)
		cat[32] = 0x88 // bootable, no emulation
		binary.LittleEndian.PutUint16(cat[38:], uint16(min((boot.size+511)/512, 0xffff)))
		binary.LittleEndian.PutUint32(cat[40:], uint32(boot.lba))
	}
	o.write(cat)
	for v := 0; v < 2; v++ {
		o.write(pathTable(v, binary.LittleEndian))
		o.align()
		o.write(pathTable(v, binary.BigEndian))
		o.align()
	}
	for v := 0; v < 2; v++ {
		for _, d := range dirs[v] {
			buf := make([]byte, 0, d.pdirSize[v])
			buf = append(buf, record([]byte{0}, d.pdir[v], d.pdirSize[v], true, now)...)
			buf = append(buf, record([]byte{1}, d.parent.pdir[v], d.parent.pdirSize[v], true, now)...)
			for _, k := range d.sorted[v] {
				lba, size := k.lba, k.size
				if k.dir {
					lba, size = k.pdir[v], k.pdirSize[v]
				}
				r := record(encName(k.name, v == 1), lba, size, k.dir, now)
				if len(buf)%sector+len(r) > sector {
					buf = append(buf, make([]byte, sector-len(buf)%sector)...)
				}
				buf = append(buf, r...)
			}
			o.write(buf)
			o.align()
		}
	}
	for _, f := range files {
		if o.err != nil {
			break
		}
		if o.n != f.lba*sector {
			return errors.New("internal error: layout mismatch")
		}
		r, err := f.open()
		if err != nil {
			return err
		}
		n, err := io.Copy(o, r)
		r.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
		if n != f.size {
			return fmt.Errorf("%s: size changed (%d, expected %d)", f.name, n, f.size)
		}
		o.align()
	}
	return o.err
}

type out struct {
	w   io.Writer
	n   int64
	err error
}

func (o *out) Write(p []byte) (int, error) {
	n, err := o.w.Write(p)
	o.n += int64(n)
	return n, err
}

func (o *out) write(p []byte) {
	if o.err == nil {
		_, o.err = o.Write(p)
	}
}

func (o *out) align() {
	if r := o.n % sector; r != 0 {
		o.write(make([]byte, sector-r))
	}
}

func (o *out) pad(n int) { o.write(make([]byte, n*sector)) }
