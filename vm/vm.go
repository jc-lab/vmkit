// Package vm is the common interface of the hypervisors. Backends are in the
// subpackages; everything above them (WinPE, deployment, the command line)
// uses only this package.
package vm

import (
	"context"
	"errors"
	"fmt"
	"image"
	"strings"
	"time"

	"github.com/jc-lab/vmkit/transport"
)

var (
	ErrNotFound = errors.New("not found")
	// ErrNotSupported is returned when the hypervisor cannot do something.
	// See [Host.Capabilities].
	ErrNotSupported = errors.New("not supported by this hypervisor")
	// ErrInvalidState is returned when the machine must be off, or running.
	ErrInvalidState = errors.New("the machine is in the wrong state")
	// ErrUnmanaged protects machines that vmkit did not create. Use
	// [Machine.Adopt] to manage them.
	ErrUnmanaged = errors.New("the machine was not created by vmkit; adopt it first")
)

// State of a machine.
type State string

const (
	Off      State = "off"
	Starting State = "starting"
	Running  State = "running"
	Paused   State = "paused"
	Saved    State = "saved"
	Stopping State = "stopping"
	Unknown  State = "unknown"
)

// Capabilities tell what a host can do. They are found at run time, because
// they depend on versions, permissions and storage.
type Capabilities struct {
	// Transports to the agent, the default first.
	Transports []transport.Kind `json:"transports"`
	// DiskFormats the host can attach to a machine, the default first.
	DiskFormats []string `json:"diskFormats"`
	Snapshots   bool     `json:"snapshots"`
	// LiveSnapshots tells whether a running machine can be snapshotted.
	LiveSnapshots bool `json:"liveSnapshots"`
	// HotplugCD tells whether media can change while a machine runs.
	HotplugCD  bool `json:"hotplugCD"`
	TPM        bool `json:"tpm"`
	SecureBoot bool `json:"secureBoot"`
	Screenshot bool `json:"screenshot"`
	Keyboard   bool `json:"keyboard"`
}

// Host is a hypervisor.
type Host interface {
	// Driver is the backend's name: "hyperv" or "qemu".
	Driver() string
	Capabilities(ctx context.Context) (Capabilities, error)
	List(ctx context.Context) ([]Info, error)
	// Get finds a machine by name or ID.
	Get(ctx context.Context, name string) (Machine, error)
	Create(ctx context.Context, s Spec) (Machine, error)
	Close() error
}

// Spec describes a new machine. Machines boot with UEFI unless an option of the
// backend says otherwise.
type Spec struct {
	Name     string `json:"name"`
	CPUs     int    `json:"cpus,omitempty"`     // default 2
	MemoryMB int    `json:"memoryMB,omitempty"` // default 4096
	// Drives in boot order.
	Drives []DriveSpec `json:"drives,omitempty"`
	// Network is a virtual switch (Hyper-V), or a bridge or "user" (QEMU);
	// empty means no network adapter.
	Network    string `json:"network,omitempty"`
	MAC        string `json:"mac,omitempty"`
	TPM        bool   `json:"tpm,omitempty"`
	SecureBoot bool   `json:"secureBoot,omitempty"`
	// Nested exposes virtualization to the guest.
	Nested bool `json:"nested,omitempty"`
	// Transports to provide; nil means the host's default.
	Transports []transport.Kind `json:"transports,omitempty"`
	// Options are settings of one backend; see its package.
	Options map[string]string `json:"options,omitempty"`
}

// Normalize fills defaults and checks the values.
func (s *Spec) Normalize() error {
	if s.CPUs == 0 {
		s.CPUs = 2
	}
	if s.MemoryMB == 0 {
		s.MemoryMB = 4096
	}
	if s.Name == "" || strings.ContainsAny(s.Name, `\/:*?"<>|`) || strings.Trim(s.Name, ". ") != s.Name {
		return fmt.Errorf("invalid machine name %q", s.Name)
	}
	if s.CPUs < 1 || s.MemoryMB < 256 {
		return fmt.Errorf("invalid size: %d CPUs, %d MB", s.CPUs, s.MemoryMB)
	}
	for _, d := range s.Drives {
		if err := d.Check(); err != nil {
			return err
		}
	}
	return nil
}

// DriveKind is a disk or a CD.
type DriveKind string

const (
	Disk  DriveKind = "disk"
	CDROM DriveKind = "cdrom"
)

// DriveSpec is a drive to add to a machine.
type DriveSpec struct {
	Kind DriveKind `json:"kind"`
	// Path of the disk or ISO; it may be a block device on Linux. For a CD it
	// may be empty (no medium). For a disk with Size it may be empty too: the
	// backend then places the disk with the machine.
	Path string `json:"path,omitempty"`
	// Size creates a new disk of so many bytes.
	Size int64 `json:"size,omitempty"`
	// Parent creates the new disk as a difference to this disk.
	Parent string `json:"parent,omitempty"`
}

// Creates tells whether a new disk is made.
func (d DriveSpec) Creates() bool { return d.Size > 0 || d.Parent != "" }

// Check validates the values.
func (d DriveSpec) Check() error {
	switch d.Kind {
	case CDROM:
		if d.Creates() {
			return errors.New("a CD cannot be created")
		}
	case Disk:
		if d.Path == "" && !d.Creates() {
			return errors.New("a disk needs a path or a size")
		}
	default:
		return fmt.Errorf("unknown drive kind %q", d.Kind)
	}
	return nil
}

// Drive is a drive of a machine.
type Drive struct {
	ID   string    `json:"id"` // valid while the drive is attached
	Kind DriveKind `json:"kind"`
	Path string    `json:"path"`
}

// Info describes a machine.
type Info struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	State    State             `json:"state"`
	CPUs     int               `json:"cpus"`
	MemoryMB int               `json:"memoryMB"`
	Managed  bool              `json:"managed"`
	Uptime   time.Duration     `json:"uptime,omitempty"`
	Details  map[string]string `json:"details,omitempty"` // backend specific
}

// Snapshot is a saved state of a machine.
type Snapshot struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Parent  string    `json:"parent,omitempty"` // ID
	Created time.Time `json:"created"`
	Current bool      `json:"current,omitempty"` // the machine is based on it
	// Disks are the files with the state of the disks, in the order of the
	// drives. They must not change while the snapshot exists, but they can be
	// read, or be the parent of other disks.
	Disks []string `json:"disks,omitempty"`
}

// Machine is one virtual machine.
type Machine interface {
	ID() string
	Name() string
	Info(ctx context.Context) (Info, error)
	// Adopt marks the machine as managed, which allows changing it.
	Adopt(ctx context.Context) error

	Start(ctx context.Context) error
	// Shutdown asks the guest to shut down. It does not wait; see [WaitState].
	Shutdown(ctx context.Context) error
	// PowerOff turns the machine off at once.
	PowerOff(ctx context.Context) error
	// Delete removes a machine that is off. With disks it also deletes the
	// disks that were created with it.
	Delete(ctx context.Context, disks bool) error

	Drives(ctx context.Context) ([]Drive, error)
	// AttachDrive adds a drive. A CD goes into an empty CD drive if there is one.
	AttachDrive(ctx context.Context, d DriveSpec) (Drive, error)
	// DetachDrive removes a drive. A running machine may keep the empty CD drive.
	DetachDrive(ctx context.Context, id string) error
	// SetBootOrder boots from these drives first.
	SetBootOrder(ctx context.Context, ids ...string) error

	Snapshots(ctx context.Context) ([]Snapshot, error)
	CreateSnapshot(ctx context.Context, name string) (Snapshot, error)
	// RenameSnapshot changes the name of a snapshot given by name or ID.
	RenameSnapshot(ctx context.Context, name, newName string) error
	// RevertSnapshot returns to a snapshot given by name or ID.
	RevertSnapshot(ctx context.Context, name string) error
	// DeleteSnapshot removes a snapshot and keeps the machine's data.
	DeleteSnapshot(ctx context.Context, name string) error

	// Agent returns the way to the agent; kind "" chooses the default.
	Agent(ctx context.Context, kind transport.Kind) (transport.Dialer, error)
}

// Screenshotter is implemented by machines whose screen can be read.
type Screenshotter interface {
	Screenshot(ctx context.Context) (image.Image, error)
}

// Thumbnailer is implemented by machines that scale the screen themselves,
// which costs less than a full picture.
type Thumbnailer interface {
	Thumbnail(ctx context.Context, width, height int) (image.Image, error)
}

// Event is a warning or an error that the hypervisor logged about a machine,
// such as a full disk of the host. The guest knows nothing of these.
type Event struct {
	Time    time.Time `json:"time"`
	ID      int       `json:"id"`
	Level   string    `json:"level"` // critical, error, warning
	Message string    `json:"message"`
}

// EventLog is implemented by machines whose hypervisor keeps a log.
type EventLog interface {
	// Events returns what was logged between two times, the oldest first.
	Events(ctx context.Context, from, to time.Time) ([]Event, error)
	// Restarts counts how often the guest restarted itself.
	Restarts(ctx context.Context, since time.Time) (int, error)
}

// Keyboard is implemented by machines that accept keys from the host.
type Keyboard interface {
	// TypeText types text with a US layout.
	TypeText(ctx context.Context, text string) error
	// PressKeys presses the keys together, for example "ctrl", "alt", "del".
	// See [KeyNames].
	PressKeys(ctx context.Context, keys ...string) error
}

// GuestInfo is implemented by hypervisors that know the guest's data without
// the agent.
type GuestInfo interface {
	GuestInfo(ctx context.Context) (map[string]string, error)
}

// WaitState waits until the machine is in a state.
func WaitState(ctx context.Context, m Machine, want State) error {
	var last Info
	for {
		i, err := m.Info(ctx)
		if err == nil && i.State == want {
			return nil
		}
		if err == nil {
			last = i
		} else if ctx.Err() == nil {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s is %s, not %s: %w", m.Name(), last.State, want, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// FindSnapshot finds a snapshot by ID or by a name that is unique.
func FindSnapshot(list []Snapshot, name string) (Snapshot, error) {
	var hit []Snapshot
	for _, s := range list {
		if s.ID == name {
			return s, nil
		}
		if strings.EqualFold(s.Name, name) {
			hit = append(hit, s)
		}
	}
	switch len(hit) {
	case 0:
		return Snapshot{}, fmt.Errorf("snapshot %q: %w", name, ErrNotFound)
	case 1:
		return hit[0], nil
	}
	return Snapshot{}, fmt.Errorf("%d snapshots are named %q; use the ID", len(hit), name)
}

// FreeSnapshotName checks a name for a new snapshot.
func FreeSnapshotName(list []Snapshot, name string) error {
	if name == "" {
		return errors.New("a snapshot needs a name")
	}
	for _, s := range list {
		if strings.EqualFold(s.Name, name) || s.ID == name {
			return fmt.Errorf("a snapshot named %s already exists", name)
		}
	}
	return nil
}

// ChooseTransport picks a transport out of those a machine has.
func ChooseTransport(have []transport.Kind, want transport.Kind) (transport.Kind, error) {
	if len(have) == 0 {
		return "", errors.New("the machine has no channel for the agent")
	}
	if want == "" {
		return have[0], nil
	}
	for _, k := range have {
		if k == want {
			return k, nil
		}
	}
	return "", fmt.Errorf("the machine has no %s channel (it has %v)", want, have)
}
