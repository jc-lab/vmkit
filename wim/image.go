package wim

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
)

const (
	attrDirectory = 0x10
	attrArchive   = 0x20
	attrReparse   = 0x400

	dentryFixed = 102
	streamFixed = 38
)

type stream struct {
	name string
	hash hash
}

// node is a directory entry. The fields this package does not interpret are
// kept as they were read.
type node struct {
	name     string
	short    []byte
	attrs    uint32
	security uint32
	unused   [16]byte
	times    [24]byte
	hash     hash
	reparse  uint32
	link     uint64
	streams  []stream
	children []*node
}

func (n *node) dir() bool { return n.attrs&attrDirectory != 0 && n.attrs&attrReparse == 0 }

func (n *node) child(name string) *node {
	for _, c := range n.children {
		if strings.EqualFold(c.name, name) {
			return c
		}
	}
	return nil
}

// content is the hash of the unnamed data stream (zero for an empty file).
func (n *node) content() hash {
	if n.hash != (hash{}) {
		return n.hash
	}
	for _, s := range n.streams {
		if s.name == "" && s.hash != (hash{}) {
			return s.hash
		}
	}
	return hash{}
}

// Image is the file tree of one image.
type Image struct {
	w        *File
	index    int
	security []byte
	root     *node
}

// Image parses the file tree of image index (1-based).
func (w *File) Image(index int) (*Image, error) {
	if w.version != versionDefault {
		return nil, ErrUnsupported
	}
	if index < 1 || index > len(w.meta) {
		return nil, fmt.Errorf("image %d does not exist (%d images)", index, len(w.meta))
	}
	b, err := w.read(w.blobs[w.meta[index-1]].res)
	if err != nil {
		return nil, fmt.Errorf("image %d metadata: %w", index, err)
	}
	if len(b) < 8 {
		return nil, errors.New("short metadata")
	}
	secLen := align8(int64(max(binary.LittleEndian.Uint32(b), 8)))
	if secLen > int64(len(b)) {
		return nil, errors.New("corrupt security data")
	}
	img := &Image{w: w, index: index, security: b[:secLen]}
	roots, err := parseDir(b, secLen, 0)
	if err != nil {
		return nil, fmt.Errorf("image %d: %w", index, err)
	}
	if len(roots) != 1 {
		return nil, fmt.Errorf("image %d: %d root entries", index, len(roots))
	}
	img.root = roots[0]
	return img, nil
}

func parseDir(b []byte, off int64, depth int) ([]*node, error) {
	if depth > 256 {
		return nil, errors.New("directory tree too deep")
	}
	le := binary.LittleEndian
	var out []*node
	for {
		if off < 0 || off+8 > int64(len(b)) {
			return nil, errors.New("directory entry outside of the metadata")
		}
		length := int64(le.Uint64(b[off:]))
		if length <= 8 {
			return out, nil
		}
		if length < dentryFixed || off+length > int64(len(b)) {
			return nil, errors.New("corrupt directory entry")
		}
		d := b[off : off+length]
		n := &node{attrs: le.Uint32(d[8:]), security: le.Uint32(d[12:]), reparse: le.Uint32(d[84:]), link: le.Uint64(d[88:])}
		sub := int64(le.Uint64(d[16:]))
		copy(n.unused[:], d[24:40])
		copy(n.times[:], d[40:64])
		copy(n.hash[:], d[64:84])
		nstreams, nshort, nname := int(le.Uint16(d[96:])), int64(le.Uint16(d[98:])), int64(le.Uint16(d[100:]))
		p := int64(dentryFixed)
		if nname > 0 {
			if p+nname > length {
				return nil, errors.New("corrupt name")
			}
			n.name = fromUTF16(d[p : p+nname])
			p += nname + 2
		}
		if nshort > 0 {
			if p+nshort > length {
				return nil, errors.New("corrupt short name")
			}
			n.short = append([]byte(nil), d[p:p+nshort]...)
		}
		off += align8(length)
		for i := 0; i < nstreams; i++ {
			if off+streamFixed > int64(len(b)) {
				return nil, errors.New("corrupt stream entry")
			}
			sl := int64(le.Uint64(b[off:]))
			nn := int64(le.Uint16(b[off+36:]))
			if sl < streamFixed || off+sl > int64(len(b)) || streamFixed+nn > sl {
				return nil, errors.New("corrupt stream entry")
			}
			s := stream{name: fromUTF16(b[off+38 : off+38+nn])}
			copy(s.hash[:], b[off+16:off+36])
			n.streams = append(n.streams, s)
			off += align8(sl)
		}
		if n.attrs&attrDirectory != 0 && sub != 0 {
			kids, err := parseDir(b, sub, depth+1)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", n.name, err)
			}
			n.children = kids
		}
		out = append(out, n)
	}
}

func align8(n int64) int64 { return (n + 7) &^ 7 }

func dentrySize(n *node) int64 {
	s := int64(dentryFixed)
	if n.name != "" {
		s += int64(len(toUTF16(n.name))) + 2
	}
	if len(n.short) > 0 {
		s += int64(len(n.short)) + 2
	}
	s = align8(s)
	for _, st := range n.streams {
		s += streamSize(st)
	}
	return s
}

func streamSize(s stream) int64 {
	n := int64(streamFixed)
	if s.name != "" {
		n += int64(len(toUTF16(s.name))) + 2
	}
	return align8(n)
}

// marshal serializes the metadata resource.
func (img *Image) marshal() []byte {
	// Offsets first: the root, its terminator, then each directory's entries
	// followed by a terminator, depth first.
	sub := map[*node]int64{}
	pos := int64(len(img.security)) + dentrySize(img.root) + 8
	var layout func(n *node)
	layout = func(n *node) {
		if n.attrs&attrDirectory == 0 {
			return
		}
		sub[n] = pos
		for _, c := range n.children {
			pos += dentrySize(c)
		}
		pos += 8
		for _, c := range n.children {
			layout(c)
		}
	}
	layout(img.root)
	out := make([]byte, pos)
	copy(out, img.security)
	le := binary.LittleEndian
	put := func(off int64, n *node) int64 {
		total := dentrySize(n)
		d := out[off : off+total]
		length := total
		for _, s := range n.streams {
			length -= streamSize(s)
		}
		le.PutUint64(d, uint64(length))
		le.PutUint32(d[8:], n.attrs)
		le.PutUint32(d[12:], n.security)
		le.PutUint64(d[16:], uint64(sub[n]))
		copy(d[24:], n.unused[:])
		copy(d[40:], n.times[:])
		copy(d[64:], n.hash[:])
		le.PutUint32(d[84:], n.reparse)
		le.PutUint64(d[88:], n.link)
		le.PutUint16(d[96:], uint16(len(n.streams)))
		le.PutUint16(d[98:], uint16(len(n.short)))
		name := toUTF16(n.name)
		le.PutUint16(d[100:], uint16(len(name)))
		p := dentryFixed
		if len(name) > 0 {
			p += copy(d[p:], name) + 2
		}
		copy(d[p:], n.short)
		q := length
		for _, s := range n.streams {
			e := d[q:]
			sz := streamSize(s)
			le.PutUint64(e, uint64(sz))
			copy(e[16:], s.hash[:])
			sn := toUTF16(s.name)
			le.PutUint16(e[36:], uint16(len(sn)))
			copy(e[38:], sn)
			q += sz
		}
		return off + total
	}
	put(int64(len(img.security)), img.root)
	var emit func(n *node)
	emit = func(n *node) {
		if n.attrs&attrDirectory == 0 {
			return
		}
		off := sub[n]
		for _, c := range n.children {
			off = put(off, c)
		}
		for _, c := range n.children {
			emit(c)
		}
	}
	emit(img.root)
	return out
}

func splitPath(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool { return r == '\\' || r == '/' })
}

func (img *Image) lookup(p string) (*node, error) {
	n := img.root
	for _, e := range splitPath(p) {
		if n = n.child(e); n == nil {
			return nil, &fs.PathError{Op: "open", Path: p, Err: fs.ErrNotExist}
		}
	}
	return n, nil
}

// Exists reports whether a file or directory exists. Paths may use either
// slash and are case-insensitive.
func (img *Image) Exists(p string) bool {
	_, err := img.lookup(p)
	return err == nil
}

// List returns the names in a directory; directories end in "\".
func (img *Image) List(p string) ([]string, error) {
	n, err := img.lookup(p)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, c := range n.children {
		s := c.name
		if c.attrs&attrDirectory != 0 {
			s += `\`
		}
		out = append(out, s)
	}
	return out, nil
}

// ReadFile returns a file's contents.
func (img *Image) ReadFile(p string) ([]byte, error) {
	n, err := img.lookup(p)
	if err != nil {
		return nil, err
	}
	if n.attrs&attrDirectory != 0 {
		return nil, &fs.PathError{Op: "read", Path: p, Err: errors.New("is a directory")}
	}
	h := n.content()
	if h == (hash{}) {
		return nil, nil
	}
	i, ok := img.w.byHash[h]
	if !ok {
		return nil, fmt.Errorf("%s: data is not in this WIM", p)
	}
	b, err := img.w.read(img.w.blobs[i].res)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return b, nil
}

// Extract writes a file's contents to dst.
func (img *Image) Extract(p string, dst io.Writer) error {
	b, err := img.ReadFile(p)
	if err != nil {
		return err
	}
	_, err = dst.Write(b)
	return err
}
