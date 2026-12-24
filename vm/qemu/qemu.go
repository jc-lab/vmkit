// Package qemu is the backend for QEMU, with KVM on Linux. It runs QEMU
// itself, without libvirt. Each machine is a directory with its description,
// disks, UEFI variables, TPM state and sockets.
//
// Options in [vm.Spec]:
//
//	accel     kvm, tcg or whpx (default: kvm if it is usable, else tcg)
//	cpu       the CPU model
//	disk-bus  sata (default), virtio, scsi (virtio-scsi) or nvme
//	nic       the network card (default e1000e)
//	rtc       localtime (default, for Windows) or utc
//	args      more arguments for QEMU, separated by spaces
//
// The defaults for disks and network work with the drivers that Windows and
// Windows PE have by themselves.
package qemu

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/jc-lab/vmkit/internal/filelock"
	"github.com/jc-lab/vmkit/transport"
	"github.com/jc-lab/vmkit/vm"
)

// Config sets up the backend. Only StorageDir is required.
type Config struct {
	StorageDir     string
	Binary         string // qemu-system-x86_64
	Img            string // qemu-img
	SWTPM          string // swtpm
	Firmware       Firmware
	SecureFirmware Firmware
	Accel          string // default for the option "accel"
}

// Host runs machines with QEMU on this computer.
type Host struct{ cfg Config }

var _ vm.Host = (*Host)(nil)

// New finds QEMU's programs.
func New(cfg Config) (*Host, error) {
	if cfg.StorageDir == "" {
		return nil, errors.New("qemu: the storage directory is not set")
	}
	dir, err := filepath.Abs(cfg.StorageDir)
	if err != nil {
		return nil, err
	}
	cfg.StorageDir = dir
	if cfg.Binary == "" {
		cfg.Binary = findProgram("qemu-system-x86_64")
	}
	if cfg.Binary == "" {
		return nil, errors.New("qemu-system-x86_64 was not found")
	}
	if cfg.Img == "" {
		if cfg.Img = findProgram("qemu-img"); cfg.Img == "" {
			return nil, errors.New("qemu-img was not found")
		}
	}
	if cfg.SWTPM == "" {
		cfg.SWTPM, _ = exec.LookPath("swtpm")
	}
	return &Host{cfg}, nil
}

func findProgram(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	if runtime.GOOS == "windows" {
		if p := filepath.Join(os.Getenv("ProgramFiles"), "qemu", name+".exe"); exists(p) {
			return p
		}
	}
	return ""
}

func (h *Host) Close() error   { return nil }
func (h *Host) Driver() string { return "qemu" }

func hasVSock() bool { return runtime.GOOS == "linux" && exists("/dev/vhost-vsock") }

func (h *Host) Capabilities(context.Context) (vm.Capabilities, error) {
	_, secure := h.firmware(true)
	c := vm.Capabilities{
		Transports:  []transport.Kind{transport.VirtioSerial},
		DiskFormats: []string{"qcow2", "raw", "vhdx", "vpc", "vmdk"},
		Snapshots:   true, HotplugCD: true, TPM: h.cfg.SWTPM != "", SecureBoot: secure == nil,
		Screenshot: true, Keyboard: true,
	}
	if hasVSock() {
		c.Transports = append(c.Transports, transport.VSock)
	}
	return c, nil
}

// The description of a machine, stored as vm.json.
type config struct {
	Spec      vm.Spec          `json:"spec"` // without Drives
	UUID      string           `json:"uuid"`
	MAC       string           `json:"mac,omitempty"`
	CID       uint32           `json:"cid,omitempty"`
	Firmware  Firmware         `json:"firmware"`
	Drives    []drive          `json:"drives"` // in boot order
	NextDrive int              `json:"nextDrive"`
	Layers    map[string]layer `json:"layers,omitempty"` // disk files by path
	Snapshots []snapshot       `json:"snapshots,omitempty"`
	Current   string           `json:"current,omitempty"` // snapshot the machine is based on
}

type drive struct {
	ID     string       `json:"id"`
	Kind   vm.DriveKind `json:"kind"`
	Path   string       `json:"path"`
	Format string       `json:"format,omitempty"`
}

const configName = "vm.json"

func (h *Host) dir(name string) string { return filepath.Join(h.cfg.StorageDir, name) }

func (h *Host) load(name string) (*config, error) {
	b, err := os.ReadFile(filepath.Join(h.dir(name), configName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("machine %q: %w", name, vm.ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	var c config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("machine %q: %w", name, err)
	}
	return &c, nil
}

func (h *Host) save(name string, c *config) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	p := filepath.Join(h.dir(name), configName)
	if err := os.WriteFile(p+".new", b, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".new", p)
}

func (h *Host) names() ([]string, error) {
	es, err := os.ReadDir(h.cfg.StorageDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var out []string
	for _, e := range es {
		if e.IsDir() && exists(filepath.Join(h.dir(e.Name()), configName)) {
			out = append(out, e.Name())
		}
	}
	return out, err
}

func (h *Host) List(ctx context.Context) ([]vm.Info, error) {
	names, err := h.names()
	if err != nil {
		return nil, err
	}
	var out []vm.Info
	for _, n := range names {
		i, err := (&Machine{h: h, name: n}).Info(ctx)
		if err != nil {
			if errors.Is(err, vm.ErrNotFound) {
				continue // deleted meanwhile
			}
			return nil, err
		}
		out = append(out, i)
	}
	return out, nil
}

func (h *Host) Get(_ context.Context, name string) (vm.Machine, error) {
	names, err := h.names()
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		c, err := h.load(n)
		if err == nil && (n == name || strings.EqualFold(c.UUID, name)) {
			return &Machine{h: h, name: n, id: c.UUID}, nil
		}
	}
	return nil, fmt.Errorf("machine %q: %w", name, vm.ErrNotFound)
}

var optionNames = []string{"accel", "cpu", "disk-bus", "nic", "rtc", "args"}

func (h *Host) Create(ctx context.Context, s vm.Spec) (_ vm.Machine, err error) {
	if err := s.Normalize(); err != nil {
		return nil, err
	}
	for k := range s.Options {
		if !slices.Contains(optionNames, k) {
			return nil, fmt.Errorf("option %q: %w", k, vm.ErrNotSupported)
		}
	}
	if _, ok := buses[s.Options["disk-bus"]]; !ok {
		return nil, fmt.Errorf("unknown disk-bus %q", s.Options["disk-bus"])
	}
	if s.TPM && h.cfg.SWTPM == "" {
		return nil, fmt.Errorf("TPM: swtpm was not found: %w", vm.ErrNotSupported)
	}
	if len(s.Transports) == 0 {
		s.Transports = []transport.Kind{transport.VirtioSerial}
	}
	fw, err := h.firmware(s.SecureBoot)
	if err != nil {
		return nil, err
	}
	c := &config{Firmware: fw, UUID: newUUID(), MAC: s.MAC, Layers: map[string]layer{}}
	if c.MAC == "" {
		var b [3]byte
		rand.Read(b[:])
		c.MAC = fmt.Sprintf("52:54:00:%02x:%02x:%02x", b[0], b[1], b[2])
	}
	for _, k := range s.Transports {
		switch {
		case k == transport.VirtioSerial:
		case k == transport.VSock && runtime.GOOS == "linux":
			// The kernel refuses a number that is in use, so a random one of
			// 2^31 is enough across all programs on the host.
			var b [4]byte
			rand.Read(b[:])
			c.CID = binary.LittleEndian.Uint32(b[:])>>1 | 1<<16
		default:
			return nil, fmt.Errorf("transport %s: %w", k, vm.ErrNotSupported)
		}
	}
	dir := h.dir(s.Name)
	if len(filepath.Join(dir, "agent.sock")) > 100 {
		return nil, fmt.Errorf("the path %s is too long for sockets; use a shorter storage directory", dir)
	}
	if err := os.MkdirAll(h.cfg.StorageDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", s.Name, err)
	}
	m := &Machine{h: h, name: s.Name, id: c.UUID}
	defer func() {
		if err != nil {
			m.removeOwned(c, true)
		}
	}()
	if err := fw.makeVars(filepath.Join(dir, "vars.fd")); err != nil {
		return nil, err
	}
	for _, d := range s.Drives {
		if _, err := m.addDrive(ctx, c, d); err != nil {
			return nil, err
		}
	}
	c.Spec = s
	c.Spec.Drives = nil
	return m, h.save(s.Name, c)
}

func newUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6], b[8] = b[6]&0xf|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// Machine is a machine of this backend.
type Machine struct {
	h    *Host
	name string
	id   string
}

var (
	_ vm.Machine       = (*Machine)(nil)
	_ vm.Screenshotter = (*Machine)(nil)
	_ vm.Keyboard      = (*Machine)(nil)
)

func (m *Machine) ID() string              { return m.id }
func (m *Machine) Name() string            { return m.name }
func (m *Machine) path(name string) string { return filepath.Join(m.h.dir(m.name), name) }

// Adopt does nothing: all machines of this backend are vmkit's.
func (m *Machine) Adopt(context.Context) error { return nil }

// locked calls f with the description, alone among all processes.
func (m *Machine) locked(what string, f func(c *config) error) error {
	dir := filepath.Join(m.h.cfg.StorageDir, ".locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	unlock, err := filelock.Lock(filepath.Join(dir, m.name))
	if err != nil {
		return err
	}
	defer unlock()
	c, err := m.h.load(m.name)
	if err != nil {
		return err
	}
	if err := f(c); err != nil {
		return fmt.Errorf("%s %s: %w", what, m.name, err)
	}
	return nil
}

// update is locked for changes of the description.
func (m *Machine) update(what string, f func(c *config) error) error {
	return m.locked(what, func(c *config) error {
		if err := f(c); err != nil {
			return err
		}
		return m.h.save(m.name, c)
	})
}

func (m *Machine) state(ctx context.Context) (vm.State, error) {
	if _, err := os.Lstat(m.path("qmp.sock")); err != nil {
		return vm.Off, nil
	}
	q, err := dialQMP(ctx, m.path("qmp.sock"))
	if err != nil {
		if ctx.Err() != nil {
			return vm.Unknown, ctx.Err()
		}
		if m.alive() {
			return vm.Unknown, err
		}
		return vm.Off, nil // the socket of a QEMU that ended
	}
	defer q.close()
	var r struct {
		Status string `json:"status"`
	}
	if err := q.call("query-status", nil, &r); err != nil {
		if !m.alive() {
			return vm.Off, nil
		}
		return vm.Unknown, err
	}
	switch r.Status {
	case "running":
		return vm.Running, nil
	case "paused", "suspended":
		return vm.Paused, nil
	case "prelaunch":
		return vm.Starting, nil
	case "shutdown":
		return vm.Stopping, nil
	}
	return vm.Unknown, nil
}

func (m *Machine) needOff(ctx context.Context) error {
	s, err := m.state(ctx)
	if err == nil && s != vm.Off {
		err = vm.ErrInvalidState
	}
	return err
}

func (m *Machine) Info(ctx context.Context) (vm.Info, error) {
	c, err := m.h.load(m.name)
	if err != nil {
		return vm.Info{}, err
	}
	s, err := m.state(ctx)
	if err != nil {
		return vm.Info{}, err
	}
	i := vm.Info{ID: c.UUID, Name: m.name, State: s, CPUs: c.Spec.CPUs, MemoryMB: c.Spec.MemoryMB, Managed: true,
		Details: map[string]string{"dir": m.h.dir(m.name), "accel": m.accel(c)}}
	if c.CID != 0 {
		i.Details["cid"] = fmt.Sprint(c.CID)
	}
	return i, nil
}

func (m *Machine) Agent(_ context.Context, kind transport.Kind) (transport.Dialer, error) {
	c, err := m.h.load(m.name)
	if err != nil {
		return nil, err
	}
	k, err := vm.ChooseTransport(c.Spec.Transports, kind)
	if err != nil {
		return nil, err
	}
	if k == transport.VSock {
		return transport.VSockDialer{CID: c.CID}, nil
	}
	return transport.SerialDialer{Network: "unix", Address: m.path("agent.sock")}, nil
}

// Delete with disks removes the disks that were created with the machine.
func (m *Machine) Delete(ctx context.Context, disks bool) error {
	return m.locked("delete", func(c *config) error {
		if err := m.needOff(ctx); err != nil {
			return err
		}
		return m.removeOwned(c, disks)
	})
}

func (m *Machine) removeOwned(c *config, disks bool) error {
	if disks {
		for p, l := range c.Layers {
			if l.Owned {
				if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
		}
	}
	for _, s := range c.Snapshots {
		os.RemoveAll(m.path("snapshot-" + s.ID))
	}
	for _, f := range []string{"vars.fd", "qmp.sock", "agent.sock", "tpm.sock", "qemu.log", "qemu.pid", "swtpm.log"} {
		os.Remove(m.path(f))
	}
	os.RemoveAll(m.path("tpm"))
	if err := os.Remove(m.path(configName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	os.Remove(m.h.dir(m.name)) // stays if something is left in it
	return nil
}
