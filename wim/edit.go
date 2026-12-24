package wim

import (
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Change is one modification of an image. Path uses either slash.
type Change struct {
	Path   string
	Data   []byte // new contents, unless Source is set
	Source string // host file to add
	Delete bool   // remove the file or directory
}

// Edit copies the WIM src to dst with changes made to one image (0 = the
// bootable image). Missing directories are created; new entries take their
// parent directory's security descriptor. The original file is not modified.
//
// New data is stored uncompressed, which Windows and its boot loader accept
// in a compressed WIM.
func Edit(src, dst string, image int, changes []Change) error {
	r, err := os.Open(src)
	if err != nil {
		return err
	}
	defer r.Close()
	st, err := r.Stat()
	if err != nil {
		return err
	}
	return EditReader(r, st.Size(), dst, image, changes)
}

// EditReader is Edit for a WIM read from r, for example inside an ISO.
func EditReader(r io.ReaderAt, size int64, dst string, image int, changes []Change) (err error) {
	w, err := New(r)
	if err != nil {
		return err
	}
	if image == 0 {
		image = w.boot
	}
	if image == 0 {
		return errors.New("the WIM has no bootable image; choose an image index")
	}
	img, err := w.Image(image)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(dst)
		}
	}()
	if _, err := io.Copy(f, io.NewSectionReader(r, 0, size)); err != nil {
		return err
	}
	e := &editor{w: w, img: img, f: f, pos: size}
	for _, c := range changes {
		if err := e.apply(c); err != nil {
			return fmt.Errorf("%s: %w", c.Path, err)
		}
	}
	return e.finish()
}

type editor struct {
	w   *File
	img *Image
	f   *os.File
	pos int64
}

// append writes b at the end of the file, 8-byte aligned.
func (e *editor) append(b []byte) (resource, error) {
	e.pos = align8(e.pos)
	res := resource{Size: int64(len(b)), Orig: int64(len(b)), Offset: e.pos}
	if _, err := e.f.WriteAt(b, e.pos); err != nil {
		return res, err
	}
	e.pos += int64(len(b))
	return res, nil
}

func (e *editor) apply(c Change) error {
	parts := splitPath(c.Path)
	if len(parts) == 0 {
		return errors.New("empty path")
	}
	now := filetime(time.Now())
	dir := e.img.root
	for _, p := range parts[:len(parts)-1] {
		next := dir.child(p)
		if next == nil {
			if c.Delete {
				return nil
			}
			next = &node{name: p, attrs: attrDirectory, security: dir.security, times: now}
			dir.children = append(dir.children, next)
		}
		if next.attrs&attrDirectory == 0 {
			return fmt.Errorf("%s is a file", p)
		}
		dir = next
	}
	name := parts[len(parts)-1]
	cur := dir.child(name)
	if c.Delete {
		for i, n := range dir.children {
			if n == cur && cur != nil {
				dir.children = append(dir.children[:i], dir.children[i+1:]...)
				break
			}
		}
		return nil
	}
	data := c.Data
	if c.Source != "" {
		b, err := os.ReadFile(c.Source)
		if err != nil {
			return err
		}
		data = b
	}
	if cur != nil && cur.attrs&attrDirectory != 0 {
		return errors.New("is a directory")
	}
	n := &node{name: name, attrs: attrArchive, security: dir.security, times: now}
	if cur != nil {
		n.name, n.short, n.attrs, n.security = cur.name, cur.short, cur.attrs&^attrReparse, cur.security
	}
	if len(data) > 0 {
		h := sha1.Sum(data)
		if i, ok := e.w.byHash[h]; ok {
			e.w.blobs[i].refs++
		} else {
			res, err := e.append(data)
			if err != nil {
				return err
			}
			e.w.byHash[h] = len(e.w.blobs)
			e.w.blobs = append(e.w.blobs, blob{res: res, part: 1, refs: 1, hash: h})
		}
		n.hash = h
	}
	if cur != nil {
		*cur = *n // drops alternate streams and hard links of the old file
	} else {
		dir.children = append(dir.children, n)
	}
	return nil
}

func (e *editor) finish() error {
	meta := e.img.marshal()
	res, err := e.append(meta)
	if err != nil {
		return err
	}
	res.Flags = resMetadata
	m := &e.w.blobs[e.w.meta[e.img.index-1]]
	m.res, m.hash = res, sha1.Sum(meta)

	tab := make([]byte, entrySize*len(e.w.blobs))
	for i, b := range e.w.blobs {
		t := tab[i*entrySize:]
		b.res.put(t)
		binary.LittleEndian.PutUint16(t[24:], b.part)
		binary.LittleEndian.PutUint32(t[26:], b.refs)
		copy(t[30:], b.hash[:])
	}
	tres, err := e.append(tab)
	if err != nil {
		return err
	}
	tres.Flags = e.w.table.Flags &^ resCompressed

	hdr := e.w.hdr
	tres.put(hdr[48:])
	if e.w.boot == e.img.index {
		res.put(hdr[96:])
	}
	clear(hdr[124:148]) // the integrity table no longer matches
	_, err = e.f.WriteAt(hdr[:], 0)
	return err
}

func filetime(t time.Time) (out [24]byte) {
	v := uint64(t.UnixNano()/100 + 116444736000000000)
	for i := 0; i < 3; i++ {
		binary.LittleEndian.PutUint64(out[8*i:], v)
	}
	return out
}
