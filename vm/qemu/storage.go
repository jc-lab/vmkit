package qemu

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jc-lab/vmkit/vm"
)

// layer is a disk file of the machine. Snapshots freeze a layer and put a new
// one on top of it.
type layer struct {
	Parent string `json:"parent,omitempty"` // a path in Layers
	Format string `json:"format"`
	Owned  bool   `json:"owned"` // vmkit made the file
}

type snapshot struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Parent  string            `json:"parent,omitempty"`
	Created time.Time         `json:"created"`
	Disks   map[string]string `json:"disks"`  // drive ID → frozen layer
	Drives  []drive           `json:"drives"` // drives at that time
}

func (h *Host) img(ctx context.Context, args ...string) ([]byte, error) {
	var errOut strings.Builder
	c := exec.CommandContext(ctx, h.cfg.Img, args...)
	c.Stderr = &errOut
	out, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("qemu-img %s: %w: %s", args[0], err, strings.TrimSpace(errOut.String()))
	}
	return out, nil
}

// imageFormat detects the format of a disk file. Raw is the last resort of
// the detection and is only accepted for block devices and *.raw or *.img,
// because a guest could otherwise forge a header in a raw disk.
func (h *Host) imageFormat(ctx context.Context, path string) (string, error) {
	out, err := h.img(ctx, "info", "--output=json", "-U", path)
	if err != nil {
		return "", err
	}
	var i struct {
		Format string `json:"format"`
	}
	if err := json.Unmarshal(out, &i); err != nil {
		return "", err
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	ext := strings.ToLower(filepath.Ext(path))
	if st.Mode()&os.ModeDevice != 0 || ext == ".raw" || ext == ".img" {
		return "raw", nil
	}
	if i.Format == "raw" {
		return "", fmt.Errorf("%s: the disk format is not known; name raw disks *.raw or *.img", path)
	}
	return i.Format, nil
}

func formatOf(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".raw", ".img":
		return "raw"
	case ".vhdx":
		return "vhdx"
	case ".vhd":
		return "vpc"
	case ".vmdk":
		return "vmdk"
	}
	return "qcow2"
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

func (m *Machine) addDrive(ctx context.Context, c *config, d vm.DriveSpec) (*drive, error) {
	n := drive{ID: fmt.Sprintf("drive%d", c.NextDrive), Kind: d.Kind, Path: d.Path}
	if n.Path != "" {
		p, err := filepath.Abs(n.Path)
		if err != nil {
			return nil, err
		}
		n.Path = p
	}
	switch {
	case d.Kind == vm.CDROM:
		n.Format = "raw"
	case d.Creates():
		if n.Path == "" {
			n.Path = m.path(fmt.Sprintf("disk%d.qcow2", c.NextDrive))
		}
		if exists(n.Path) {
			return nil, fmt.Errorf("%s: %w", n.Path, os.ErrExist)
		}
		n.Format = formatOf(n.Path)
		args := []string{"create", "-q", "-f", n.Format}
		if d.Parent != "" {
			parent, err := filepath.Abs(d.Parent)
			if err != nil {
				return nil, err
			}
			f, err := m.h.imageFormat(ctx, parent)
			if err != nil {
				return nil, err
			}
			if n.Format != "qcow2" {
				return nil, fmt.Errorf("a disk with a parent must be qcow2, not %s", n.Format)
			}
			args = append(args, "-b", parent, "-F", f)
		}
		args = append(args, n.Path)
		if d.Size > 0 {
			args = append(args, fmt.Sprint(d.Size))
		}
		if _, err := m.h.img(ctx, args...); err != nil {
			return nil, err
		}
		c.Layers[n.Path] = layer{Format: n.Format, Owned: true}
	default:
		f, err := m.h.imageFormat(ctx, n.Path)
		if err != nil {
			return nil, err
		}
		n.Format = f
		c.Layers[n.Path] = layer{Format: f}
	}
	c.NextDrive++
	c.Drives = append(c.Drives, n)
	return &c.Drives[len(c.Drives)-1], nil
}

func (d drive) public() vm.Drive { return vm.Drive{ID: d.ID, Kind: d.Kind, Path: d.Path} }

func (m *Machine) Drives(context.Context) ([]vm.Drive, error) {
	c, err := m.h.load(m.name)
	if err != nil {
		return nil, err
	}
	var out []vm.Drive
	for _, d := range c.Drives {
		out = append(out, d.public())
	}
	return out, nil
}

// changeCD puts a medium into a running machine's drive; "" ejects.
func (m *Machine) changeCD(ctx context.Context, id, path string) error {
	return m.monitor(ctx, func(q *qmp) error {
		if path == "" {
			return q.call("eject", map[string]any{"id": "dev-" + id, "force": true}, nil)
		}
		return q.call("blockdev-change-medium", map[string]any{"id": "dev-" + id, "filename": path, "format": "raw", "force": true}, nil)
	})
}

func (m *Machine) AttachDrive(ctx context.Context, d vm.DriveSpec) (vm.Drive, error) {
	var out vm.Drive
	if err := d.Check(); err != nil {
		return out, err
	}
	err := m.update("attach a drive to", func(c *config) error {
		s, err := m.state(ctx)
		if err != nil {
			return err
		}
		if d.Kind == vm.CDROM {
			for i := range c.Drives {
				e := &c.Drives[i]
				if e.Kind != vm.CDROM || e.Path != "" {
					continue
				}
				if d.Path != "" {
					p, err := filepath.Abs(d.Path)
					if err != nil {
						return err
					}
					if s != vm.Off {
						if err := m.changeCD(ctx, e.ID, p); err != nil {
							return err
						}
					}
					e.Path = p
				}
				out = e.public()
				return nil
			}
		}
		if s != vm.Off {
			return fmt.Errorf("a running machine takes only a CD into an empty drive: %w", vm.ErrInvalidState)
		}
		n, err := m.addDrive(ctx, c, d)
		if err == nil {
			out = n.public()
		}
		return err
	})
	return out, err
}

func (m *Machine) DetachDrive(ctx context.Context, id string) error {
	return m.update("detach a drive from", func(c *config) error {
		i := slices.IndexFunc(c.Drives, func(d drive) bool { return d.ID == id })
		if i < 0 {
			return fmt.Errorf("drive %s: %w", id, vm.ErrNotFound)
		}
		s, err := m.state(ctx)
		if err != nil {
			return err
		}
		if s != vm.Off {
			if c.Drives[i].Kind != vm.CDROM {
				return vm.ErrInvalidState
			}
			if err := m.changeCD(ctx, id, ""); err != nil {
				return err
			}
			c.Drives[i].Path = ""
			return nil
		}
		// The disk file stays, and Delete still removes it if vmkit made it.
		c.Drives = slices.Delete(c.Drives, i, i+1)
		return nil
	})
}

func (m *Machine) SetBootOrder(ctx context.Context, ids ...string) error {
	return m.update("set the boot order of", func(c *config) error {
		if err := m.needOff(ctx); err != nil {
			return err
		}
		var first []drive
		rest := slices.Clone(c.Drives)
		for _, id := range ids {
			i := slices.IndexFunc(rest, func(d drive) bool { return d.ID == id })
			if i < 0 {
				return fmt.Errorf("drive %s: %w", id, vm.ErrNotFound)
			}
			first = append(first, rest[i])
			rest = slices.Delete(rest, i, i+1)
		}
		c.Drives = append(first, rest...)
		return nil
	})
}

// ---- snapshots ----

func (c *config) public(s snapshot) vm.Snapshot {
	out := vm.Snapshot{ID: s.ID, Name: s.Name, Parent: s.Parent, Created: s.Created, Current: s.ID == c.Current}
	for _, d := range s.Drives {
		if p := s.Disks[d.ID]; p != "" {
			out.Disks = append(out.Disks, p)
		}
	}
	return out
}

func (c *config) list() []vm.Snapshot {
	var out []vm.Snapshot
	for _, s := range c.Snapshots {
		out = append(out, c.public(s))
	}
	return out
}

func (m *Machine) Snapshots(context.Context) ([]vm.Snapshot, error) {
	c, err := m.h.load(m.name)
	if err != nil {
		return nil, err
	}
	return c.list(), nil
}

// overlay makes a new layer on a frozen one.
func (m *Machine) overlay(ctx context.Context, c *config, id, base string) (string, error) {
	var b [4]byte
	rand.Read(b[:])
	p := m.path(id + "-" + hex.EncodeToString(b[:]) + ".qcow2")
	if _, err := m.h.img(ctx, "create", "-q", "-f", "qcow2", "-b", base, "-F", c.Layers[base].Format, p); err != nil {
		return "", err
	}
	c.Layers[p] = layer{Parent: base, Format: "qcow2", Owned: true}
	return p, nil
}

// copyState copies the UEFI variables and the TPM's state.
func copyState(from, to string) error {
	if err := copyFile(filepath.Join(from, "vars.fd"), filepath.Join(to, "vars.fd")); err != nil {
		return err
	}
	src, dst := filepath.Join(from, "tpm"), filepath.Join(to, "tpm")
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if !exists(src) {
		return nil
	}
	return os.CopyFS(dst, os.DirFS(src))
}

// CreateSnapshot needs a machine that is off.
func (m *Machine) CreateSnapshot(ctx context.Context, name string) (out vm.Snapshot, err error) {
	if name == "" {
		return out, errors.New("a snapshot needs a name")
	}
	err = m.update("snapshot", func(c *config) error {
		if err := m.needOff(ctx); err != nil {
			return err
		}
		if err := vm.FreeSnapshotName(c.list(), name); err != nil {
			return err
		}
		id := newUUID()
		s := snapshot{ID: id, Name: name, Parent: c.Current, Created: time.Now().UTC().Truncate(time.Second),
			Disks: map[string]string{}, Drives: slices.Clone(c.Drives)}
		dir := m.path("snapshot-" + id)
		if err := os.Mkdir(dir, 0o700); err != nil {
			return err
		}
		if err := copyState(m.h.dir(m.name), dir); err != nil {
			os.RemoveAll(dir)
			return err
		}
		var made []string
		for i, d := range c.Drives {
			if d.Kind != vm.Disk {
				continue
			}
			p, err := m.overlay(ctx, c, d.ID, d.Path)
			if err != nil {
				for _, p := range made {
					os.Remove(p)
				}
				os.RemoveAll(dir)
				return err
			}
			made = append(made, p)
			s.Disks[d.ID] = d.Path
			c.Drives[i].Path, c.Drives[i].Format = p, "qcow2"
		}
		c.Snapshots, c.Current = append(c.Snapshots, s), id
		out = c.public(s)
		return nil
	})
	return out, err
}

func (m *Machine) RenameSnapshot(ctx context.Context, name, newName string) error {
	return m.update("rename a snapshot of", func(c *config) error {
		s, err := vm.FindSnapshot(c.list(), name)
		if err != nil {
			return err
		}
		if !strings.EqualFold(s.Name, newName) {
			if err := vm.FreeSnapshotName(c.list(), newName); err != nil {
				return err
			}
		}
		c.Snapshots[slices.IndexFunc(c.Snapshots, func(x snapshot) bool { return x.ID == s.ID })].Name = newName
		return nil
	})
}

func (m *Machine) RevertSnapshot(ctx context.Context, name string) error {
	return m.changeSnapshots(ctx, "revert", name, func(c *config, i int) error {
		s := c.Snapshots[i]
		drives := slices.Clone(s.Drives)
		for j, d := range drives {
			if d.Kind != vm.Disk {
				continue
			}
			p, err := m.overlay(ctx, c, d.ID, s.Disks[d.ID])
			if err != nil {
				return err
			}
			drives[j].Path, drives[j].Format = p, "qcow2"
		}
		if err := copyState(m.path("snapshot-"+s.ID), m.h.dir(m.name)); err != nil {
			return err
		}
		c.Drives, c.Current = drives, s.ID
		return nil
	})
}

func (m *Machine) DeleteSnapshot(ctx context.Context, name string) error {
	return m.changeSnapshots(ctx, "delete a snapshot of", name, func(c *config, i int) error {
		s := c.Snapshots[i]
		c.Snapshots = slices.Delete(c.Snapshots, i, i+1)
		for j := range c.Snapshots {
			if c.Snapshots[j].Parent == s.ID {
				c.Snapshots[j].Parent = s.Parent
			}
		}
		if c.Current == s.ID {
			c.Current = s.Parent
		}
		return os.RemoveAll(m.path("snapshot-" + s.ID))
	})
}

func (m *Machine) changeSnapshots(ctx context.Context, what, name string, f func(c *config, i int) error) error {
	return m.locked(what, func(c *config) error {
		if err := m.needOff(ctx); err != nil {
			return err
		}
		s, err := vm.FindSnapshot(c.list(), name)
		if err != nil {
			return err
		}
		if err := f(c, slices.IndexFunc(c.Snapshots, func(x snapshot) bool { return x.ID == s.ID })); err != nil {
			return err
		}
		if err := m.h.save(m.name, c); err != nil {
			return err
		}
		return m.compact(ctx, c)
	})
}

// compact removes layers that nothing needs: it deletes those without users
// and merges those with one user into their parent. The description is saved
// after each step, so an interrupted merge is finished by the next one.
func (m *Machine) compact(ctx context.Context, c *config) error {
	for {
		used := map[string]bool{}
		for _, d := range c.Drives {
			used[d.Path] = true
		}
		for _, s := range c.Snapshots {
			for _, p := range s.Disks {
				used[p] = true
			}
		}
		children := map[string][]string{}
		for p, l := range c.Layers {
			if l.Parent != "" {
				children[l.Parent] = append(children[l.Parent], p)
			}
		}
		done := true
		for p, l := range c.Layers {
			// Only overlays: a disk that was detached stays until Delete.
			if !used[p] && len(children[p]) == 0 && l.Parent != "" {
				delete(c.Layers, p)
				if err := m.h.save(m.name, c); err != nil {
					return err
				}
				os.Remove(p)
				done = false
				break
			}
			if !used[p] && len(children[p]) == 1 {
				if err := m.merge(ctx, c, p, children[p][0], children); err != nil {
					return err
				}
				done = false
				break
			}
		}
		if done {
			return nil
		}
	}
}

// merge writes the only child of a layer into it; the layer takes the
// child's place.
func (m *Machine) merge(ctx context.Context, c *config, base, child string, children map[string][]string) error {
	if _, err := m.h.img(ctx, "commit", "-q", "-d", "-f", "qcow2", child); err != nil {
		return err
	}
	f := c.Layers[base].Format
	for _, g := range children[child] {
		if _, err := m.h.img(ctx, "rebase", "-q", "-u", "-f", "qcow2", "-b", base, "-F", f, g); err != nil {
			return err
		}
		l := c.Layers[g]
		l.Parent = base
		c.Layers[g] = l
	}
	for i := range c.Drives {
		if c.Drives[i].Path == child {
			c.Drives[i].Path, c.Drives[i].Format = base, f
		}
	}
	for _, s := range c.Snapshots {
		for id, p := range s.Disks {
			if p == child {
				s.Disks[id] = base
			}
		}
	}
	delete(c.Layers, child)
	if err := m.h.save(m.name, c); err != nil {
		return err
	}
	return os.Remove(child)
}
