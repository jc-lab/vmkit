// Package wim reads Windows Imaging (WIM) files and adds files to an image,
// in pure Go: no DISM, no wimlib, no mount and no administrator rights.
//
// It understands what boot.wim files use (uncompressed and LZX resources in
// 32 KiB chunks). The image list ([File.Images]) is also available for solid
// (.esd) files, whose contents it cannot read.
package wim

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf16"

	"github.com/Microsoft/go-winio/wim/lzx"
)

const (
	headerSize = 208
	entrySize  = 50 // lookup table entry
	chunkSize  = 32768

	resMetadata   = 0x02
	resCompressed = 0x04
	resSpanned    = 0x08
	resSolid      = 0x10

	hdrCompressLZX = 0x00040000

	versionDefault = 0x00010d00
)

// ErrUnsupported is returned for compression formats this package cannot read.
var ErrUnsupported = errors.New("unsupported WIM compression")

// resource locates a blob in the file.
type resource struct {
	Size   int64 // stored size
	Flags  byte
	Offset int64
	Orig   int64 // uncompressed size
}

func parseResource(b []byte) resource {
	v := binary.LittleEndian.Uint64(b)
	return resource{
		Size:   int64(v & (1<<56 - 1)),
		Flags:  byte(v >> 56),
		Offset: int64(binary.LittleEndian.Uint64(b[8:])),
		Orig:   int64(binary.LittleEndian.Uint64(b[16:])),
	}
}

func (r resource) put(b []byte) {
	binary.LittleEndian.PutUint64(b, uint64(r.Size)|uint64(r.Flags)<<56)
	binary.LittleEndian.PutUint64(b[8:], uint64(r.Offset))
	binary.LittleEndian.PutUint64(b[16:], uint64(r.Orig))
}

type hash = [20]byte

type blob struct {
	res  resource
	part uint16
	refs uint32
	hash hash
}

// File is an open WIM file.
type File struct {
	r       io.ReaderAt
	c       io.Closer
	hdr     [headerSize]byte
	version uint32
	flags   uint32
	images  int
	boot    int
	table   resource
	xml     resource
	blobs   []blob
	byHash  map[hash]int
	meta    []int // blob index of each image's metadata, in image order
}

// Open opens a WIM file.
func Open(path string) (*File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	w, err := New(f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	w.c = f
	return w, nil
}

// New reads a WIM from r (for example a file inside an ISO).
func New(r io.ReaderAt) (*File, error) {
	w := &File{r: r, byHash: map[hash]int{}}
	if _, err := r.ReadAt(w.hdr[:], 0); err != nil {
		return nil, fmt.Errorf("WIM header: %w", err)
	}
	if string(w.hdr[:8]) != "MSWIM\x00\x00\x00" {
		return nil, errors.New("not a WIM file")
	}
	le := binary.LittleEndian
	w.version = le.Uint32(w.hdr[12:])
	w.flags = le.Uint32(w.hdr[16:])
	w.images = int(le.Uint32(w.hdr[44:]))
	w.table = parseResource(w.hdr[48:])
	w.xml = parseResource(w.hdr[72:])
	w.boot = int(le.Uint32(w.hdr[120:]))
	if w.version != versionDefault {
		return w, nil // solid (.esd): only the XML is usable
	}
	tab, err := w.read(w.table)
	if err != nil {
		return nil, fmt.Errorf("lookup table: %w", err)
	}
	for ; len(tab) >= entrySize; tab = tab[entrySize:] {
		b := blob{res: parseResource(tab), part: le.Uint16(tab[24:]), refs: le.Uint32(tab[26:])}
		copy(b.hash[:], tab[30:50])
		if b.res.Flags&resMetadata != 0 {
			w.meta = append(w.meta, len(w.blobs))
		} else {
			w.byHash[b.hash] = len(w.blobs)
		}
		w.blobs = append(w.blobs, b)
	}
	return w, nil
}

// Close closes the file opened by Open.
func (w *File) Close() error {
	if w.c == nil {
		return nil
	}
	return w.c.Close()
}

// BootIndex is the 1-based index of the bootable image, 0 if there is none.
func (w *File) BootIndex() int { return w.boot }

// ImageInfo describes one image, from the WIM's XML data.
type ImageInfo struct {
	Index       int    `xml:"INDEX,attr" json:"index"`
	Name        string `xml:"NAME" json:"name"`
	Description string `xml:"DESCRIPTION" json:"description,omitempty"`
	TotalBytes  int64  `xml:"TOTALBYTES" json:"totalBytes"`
	Edition     string `xml:"WINDOWS>EDITIONID" json:"edition,omitempty"`
	Arch        int    `xml:"WINDOWS>ARCH" json:"arch"` // 0 x86, 9 amd64, 12 arm64
	Build       int    `xml:"WINDOWS>VERSION>BUILD" json:"build,omitempty"`
	Revision    int    `xml:"WINDOWS>VERSION>SPBUILD" json:"revision,omitempty"`
	Language    string `xml:"WINDOWS>LANGUAGES>DEFAULT" json:"language,omitempty"`
}

// ArchName returns the architecture as Go names it, except "x86".
func (i ImageInfo) ArchName() string {
	switch i.Arch {
	case 0:
		return "x86"
	case 5:
		return "arm"
	case 9:
		return "amd64"
	case 12:
		return "arm64"
	}
	return fmt.Sprintf("arch%d", i.Arch)
}

// Images lists the images.
func (w *File) Images() ([]ImageInfo, error) {
	b, err := w.read(w.xml)
	if err != nil {
		return nil, fmt.Errorf("WIM XML: %w", err)
	}
	var doc struct {
		Images []ImageInfo `xml:"IMAGE"`
	}
	if err := xml.Unmarshal([]byte(strings.TrimPrefix(fromUTF16(b), "\ufeff")), &doc); err != nil {
		return nil, fmt.Errorf("WIM XML: %w", err)
	}
	return doc.Images, nil
}

// read returns a whole resource uncompressed.
func (w *File) read(r resource) ([]byte, error) {
	rd, err := w.open(r)
	if err != nil {
		return nil, err
	}
	out := make([]byte, r.Orig)
	if _, err := io.ReadFull(rd, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (w *File) open(r resource) (io.Reader, error) {
	if r.Flags&(resSpanned|resSolid) != 0 {
		return nil, ErrUnsupported
	}
	sec := io.NewSectionReader(w.r, r.Offset, r.Size)
	if r.Flags&resCompressed == 0 {
		return sec, nil
	}
	if w.flags&hdrCompressLZX == 0 {
		return nil, fmt.Errorf("%w (header flags %#x)", ErrUnsupported, w.flags)
	}
	n := int((r.Orig + chunkSize - 1) / chunkSize)
	width := int64(4)
	if r.Orig > 1<<32-1 {
		width = 8
	}
	if n == 0 {
		return bytes.NewReader(nil), nil
	}
	tab := make([]byte, int64(n-1)*width)
	if _, err := sec.ReadAt(tab, 0); err != nil && len(tab) > 0 {
		return nil, err
	}
	offs := make([]int64, n+1)
	for i := 1; i < n; i++ {
		if width == 4 {
			offs[i] = int64(binary.LittleEndian.Uint32(tab[(i-1)*4:]))
		} else {
			offs[i] = int64(binary.LittleEndian.Uint64(tab[(i-1)*8:]))
		}
	}
	base := int64(len(tab))
	offs[n] = r.Size - base
	return &chunkReader{sec: sec, base: base, offs: offs, orig: r.Orig}, nil
}

type chunkReader struct {
	sec  *io.SectionReader
	base int64
	offs []int64
	orig int64
	next int
	buf  []byte
}

func (c *chunkReader) Read(p []byte) (int, error) {
	for len(c.buf) == 0 {
		if c.next >= len(c.offs)-1 {
			return 0, io.EOF
		}
		size := c.offs[c.next+1] - c.offs[c.next]
		want := min(c.orig-int64(c.next)*chunkSize, chunkSize)
		if size < 0 || size > want {
			return 0, errors.New("corrupt chunk table")
		}
		raw := make([]byte, size)
		if _, err := c.sec.ReadAt(raw, c.base+c.offs[c.next]); err != nil && err != io.EOF {
			return 0, err
		}
		if size < want {
			d, err := lzx.NewReader(bytes.NewReader(raw), int(want))
			if err != nil {
				return 0, err
			}
			out := make([]byte, want)
			_, err = io.ReadFull(d, out)
			d.Close()
			if err != nil {
				return 0, err
			}
			raw = out
		}
		c.buf = raw
		c.next++
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

func fromUTF16(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}

func toUTF16(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2*i:], c)
	}
	return b
}
