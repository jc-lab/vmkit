//go:build windows

// Package hyperv is the backend for Hyper-V on this computer. It needs
// administrator rights and the services of Hyper-V, but not PowerShell.
//
// Spec.Options:
//
//   - generation: "2" (default, UEFI) or "1" (BIOS; disks and CDs are on IDE);
//   - dir: the directory for the machine's files. It may exist and have files
//     in it. Machine.Delete leaves all disks in it.
package hyperv

import (
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jc-lab/vmkit/disk"
	"github.com/jc-lab/vmkit/internal/wmi"
	"github.com/jc-lab/vmkit/transport"
	"github.com/jc-lab/vmkit/vm"
	"golang.org/x/sys/windows"
)

// Config sets up the backend.
type Config struct {
	// StorageDir holds the machines, one directory each. Empty means
	// Hyper-V's default.
	StorageDir string
}

// Host is Hyper-V on this computer.
type Host struct{ cfg Config }

var _ vm.Host = (*Host)(nil)

// New makes the backend. It does not connect to Hyper-V yet.
func New(cfg Config) (*Host, error) { return &Host{cfg: cfg}, nil }

// Close does nothing: each call makes its own connection.
func (h *Host) Close() error { return nil }

func (h *Host) Driver() string { return "hyperv" }

func (h *Host) Capabilities(context.Context) (vm.Capabilities, error) {
	return vm.Capabilities{
		Transports: []transport.Kind{transport.HVSock}, DiskFormats: []string{"vhdx", "vhd"},
		Snapshots: true, LiveSnapshots: true, HotplugCD: true, TPM: true, SecureBoot: true,
		Screenshot: true, Keyboard: true,
	}, nil
}

// marker is in the notes of managed machines, followed by the directory that
// was made for the machine.
const marker = "[vmkit managed]"

// query reads all machines, or the one with an ID.
func query(c conn, id string) ([]vm.Info, error) {
	if _, err := c.service(management); err != nil {
		return nil, err
	}
	byID, byName, bySystem := "", "", ""
	of := wmi.Quote("Microsoft:Hyper-V:System:Realized")
	real := "VirtualSystemType = " + of
	if id != "" {
		byID = "InstanceID LIKE " + wmi.Quote("Microsoft:"+id+"%")
		byName = "Name = " + wmi.Quote(id)
		bySystem = "SystemName = " + wmi.Quote(id)
		real += " AND VirtualSystemIdentifier = " + wmi.Quote(id)
	}
	// An ID is Microsoft:machine\... or Microsoft:snapshot\...
	quantity := func(class string) (map[string]int, error) {
		l, err := c.find(class, byID)
		out := map[string]int{}
		for _, o := range l {
			owner, _, _ := strings.Cut(o.String("InstanceID"), `\`)
			out[settingsID(owner)] = o.Int("VirtualQuantity")
		}
		return out, err
	}
	cpus, err := quantity(processor)
	if err != nil {
		return nil, err
	}
	mem, err := quantity(memory)
	if err != nil {
		return nil, err
	}
	hearts, err := c.find("Msvm_HeartbeatComponent", bySystem)
	if err != nil {
		return nil, err
	}
	heartbeat := map[string]string{}
	for _, o := range hearts {
		if s := o.Ints("OperationalStatus"); len(s) > 0 {
			t, ok := map[int]string{2: "OK", 12: "No Contact", 13: "Lost Communication"}[s[0]]
			if !ok {
				t = strconv.Itoa(s[0])
			}
			heartbeat[strings.ToLower(o.String("SystemName"))] = t
		}
	}
	l, err := c.find(settings, real)
	if err != nil {
		return nil, err
	}
	sets := map[string]*wmi.Object{}
	for _, o := range l {
		sets[strings.ToLower(o.String("VirtualSystemIdentifier"))] = o
	}
	if l, err = c.find(computer, byName); err != nil {
		return nil, err
	}
	var out []vm.Info
	for _, cs := range l {
		id := strings.ToLower(cs.String("Name"))
		set := sets[id]
		if set == nil { // the host itself
			continue
		}
		i := vm.Info{ID: id, Name: cs.String("ElementName"), CPUs: cpus[id], MemoryMB: mem[id], State: stateOf(cs),
			Managed: strings.Contains(notesOf(set), marker), Uptime: time.Duration(cs.Int("OnTimeInMilliseconds")) * time.Millisecond,
			Details: map[string]string{"generation": "2"}}
		if isGeneration1(set) {
			i.Details["generation"] = "1"
		}
		if heartbeat[id] != "" && i.State != vm.Off {
			i.Details["heartbeat"] = heartbeat[id]
		}
		if p := set.String("Parent"); p != "" {
			i.Details["snapshot"] = settingsID(p)
		}
		out = append(out, i)
	}
	return out, nil
}

// Values of Msvm_ComputerSystem.EnabledState.
const (
	stateRunning = 2
	stateOff     = 3
)

func stateOf(cs *wmi.Object) vm.State {
	switch cs.Int("EnabledState") {
	case stateRunning:
		return vm.Running
	case stateOff:
		return vm.Off
	case 4, 32773, 32776: // shutting down, saving, pausing
		return vm.Stopping
	case 6, 32769: // enabled but offline, suspended
		return vm.Saved
	case 9, 32768: // quiesce, paused
		return vm.Paused
	case 10, 32770, 32777: // starting, starting, resuming
		return vm.Starting
	}
	return vm.Unknown
}

func (h *Host) List(ctx context.Context) (out []vm.Info, err error) {
	err = do(ctx, func(c conn) error {
		out, err = query(c, "")
		return err
	})
	return out, err
}

func (h *Host) Get(ctx context.Context, name string) (vm.Machine, error) {
	all, err := h.List(ctx)
	if err != nil {
		return nil, err
	}
	var hit []vm.Info
	for _, i := range all {
		if strings.EqualFold(i.ID, name) {
			return &Machine{h: h, id: i.ID, name: i.Name}, nil
		}
		if strings.EqualFold(i.Name, name) {
			hit = append(hit, i)
		}
	}
	switch len(hit) {
	case 0:
		return nil, fmt.Errorf("machine %q: %w", name, vm.ErrNotFound)
	case 1:
		return &Machine{h: h, id: hit[0].ID, name: hit[0].Name}, nil
	}
	return nil, fmt.Errorf("%d machines are named %q; use the ID", len(hit), name)
}

// prepare makes the paths of a drive absolute, because Hyper-V does not know this
// process's directory, and creates the disk if it is a new one.
func prepare(ctx context.Context, dir string, d *vm.DriveSpec) (created string, err error) {
	if d.Path == "" && d.Creates() {
		for i := 0; d.Path == "" || exists(d.Path); i++ {
			d.Path = filepath.Join(dir, fmt.Sprintf("disk%d.vhdx", i))
		}
	}
	if d.Path == "" {
		return "", nil
	}
	if d.Path, err = filepath.Abs(d.Path); err != nil || !d.Creates() {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(d.Path), 0o755); err != nil {
		return "", err
	}
	return d.Path, disk.Create(ctx, d.Path, disk.CreateOptions{Size: d.Size, Parent: d.Parent})
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, os.ErrNotExist)
}

func (h *Host) Create(ctx context.Context, s vm.Spec) (_ vm.Machine, err error) {
	if err := s.Normalize(); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = fmt.Errorf("create %s: %w", s.Name, err)
		}
	}()
	dir, notes, gen := "", marker, 2
	for k, v := range s.Options {
		switch {
		case k == "dir" && v != "":
			if dir, err = filepath.Abs(v); err != nil {
				return nil, err
			}
		case k == "generation" && (v == "1" || v == "2"):
			gen = int(v[0] - '0')
		default:
			return nil, fmt.Errorf("option %s=%s: %w", k, v, vm.ErrNotSupported)
		}
	}
	if gen == 1 && (s.TPM || s.SecureBoot) {
		return nil, fmt.Errorf("a TPM or Secure Boot in generation 1: %w", vm.ErrNotSupported)
	}
	for _, k := range s.Transports {
		if k != transport.HVSock {
			return nil, fmt.Errorf("transport %s: %w", k, vm.ErrNotSupported)
		}
	}
	all, err := h.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, i := range all {
		if strings.EqualFold(i.Name, s.Name) {
			return nil, errors.New("a machine with this name already exists")
		}
	}
	own := dir == ""
	if own {
		base := h.cfg.StorageDir
		if base == "" {
			err = do(ctx, func(c conn) error {
				o, err := c.service("Msvm_VirtualSystemManagementServiceSettingData")
				if err == nil {
					base = o.String("DefaultExternalDataRoot")
				}
				return err
			})
			if err != nil || base == "" {
				return nil, fmt.Errorf("find Hyper-V's directory: %v", err)
			}
		}
		if dir, err = filepath.Abs(filepath.Join(base, s.Name)); err != nil {
			return nil, err
		}
		if l, err := os.ReadDir(dir); err == nil && len(l) > 0 {
			return nil, fmt.Errorf("%s exists and is not empty", dir)
		}
		notes += dir
	}
	s.Drives = slices.Clone(s.Drives)
	var created []string
	defer func() {
		if err != nil {
			for _, p := range created {
				os.Remove(p)
			}
			if own { // Hyper-V made directories in it
				_ = removeEmpty(dir)
			} else {
				os.Remove(dir) // only if it is empty
			}
		}
	}()
	for i := range s.Drives {
		p, err := prepare(ctx, dir, &s.Drives[i])
		if err != nil {
			return nil, err
		}
		if p != "" {
			created = append(created, p)
		}
	}
	id := ""
	err = do(ctx, func(c conn) error {
		id, err = c.define(s, gen, dir, notes)
		if err == nil {
			err = c.equip(id, s, gen)
		}
		return err
	})
	if err != nil {
		if id != "" { // also when the context ended
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			_ = do(ctx, func(c conn) error { return c.destroy(id) })
		}
		return nil, err
	}
	return &Machine{h: h, id: id, name: s.Name}, nil
}

// define makes a machine without devices.
func (c conn) define(s vm.Spec, gen int, dir, notes string) (id string, err error) {
	set, err := c.New(settings)
	if err != nil {
		return "", err
	}
	err = set.SetAll(map[string]any{
		"ElementName": s.Name, "VirtualSystemSubType": fmt.Sprintf("Microsoft:Hyper-V:SubType:%d", gen), "Notes": []string{notes},
		"ConfigurationDataRoot": dir, "SnapshotDataRoot": dir, "SwapFileDataRoot": dir,
		"AutomaticStartupAction": 2 /* none */, "AutomaticShutdownAction": 4, /* shut down */
		"UserSnapshotType": 5, /* standard */
	})
	if err != nil {
		return "", err
	}
	if gen == 2 {
		if err := set.Set("SecureBootEnabled", s.SecureBoot); err != nil {
			return "", err
		}
	}
	// Windows 10 got these later than the rest. Before, there were no automatic
	// snapshots, and only the template of Windows.
	newer := map[string]any{"AutomaticSnapshotsEnabled": false}
	if s.SecureBoot {
		newer["SecureBootTemplateId"] = "1734c6e8-3154-4dda-ba5f-a874cc483422" // MicrosoftWindows
	}
	for k, v := range newer {
		if err := set.Set(k, v); err != nil && !errors.Is(err, wmi.ErrNotFound) {
			return "", err
		}
	}
	r, err := c.invoke(management, "DefineSystem", "SystemSettings", set, nil)
	if r != nil { // also after an error in the job: the caller removes the machine
		if m := machineName.FindStringSubmatch(r.String("ResultingSystem")); m != nil {
			id = strings.ToLower(m[1])
		} else if err == nil {
			err = errors.New("DefineSystem: unexpected result")
		}
	}
	return id, err
}

// machineName finds the ID in the path of a machine.
var machineName = regexp.MustCompile(`Name="([0-9A-Fa-f-]{36})"`)

// destroy removes a machine and waits until it is gone, and its files are free.
func (c conn) destroy(id string) error {
	cs, err := c.machine(id)
	if err != nil {
		return err
	}
	svc, err := c.service(management)
	if err != nil {
		return err
	}
	if _, err = c.call(svc, "DestroySystem", map[string]any{"AffectedSystem": cs.Path()}); err != nil {
		return err
	}
	for {
		if _, err := c.machine(id); errors.Is(err, vm.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		if err := c.sleep(300 * time.Millisecond); err != nil {
			return err
		}
	}
}

// equip gives a new machine its devices.
func (c conn) equip(id string, s vm.Spec, gen int) error {
	set, err := c.settings(id)
	if err != nil {
		return err
	}
	mem, err := related(set, memory)
	if err != nil {
		return err
	}
	if err := c.saveDevice(mem, map[string]any{"DynamicMemoryEnabled": false, "VirtualQuantity": s.MemoryMB, "Reservation": s.MemoryMB, "Limit": s.MemoryMB}); err != nil {
		return err
	}
	cpu, err := related(set, processor)
	if err != nil {
		return err
	}
	values := map[string]any{"VirtualQuantity": s.CPUs}
	if s.Nested {
		values["ExposeVirtualizationExtensions"] = true
	}
	if err := c.saveDevice(cpu, values); err != nil {
		return err
	}
	if s.Network != "" {
		if err := c.addNetwork(set, s.Network, s.MAC); err != nil {
			return err
		}
	}
	if gen == 2 {
		if _, err := c.addDevice(set, resource, "Synthetic SCSI Controller", nil); err != nil {
			return err
		}
	}
	if s.TPM {
		if err := c.addTPM(set); err != nil {
			return err
		}
	}
	var ids []string
	for _, d := range s.Drives {
		added, err := c.addDrive(set, d.Kind, d.Path)
		if err != nil {
			return err
		}
		ids = append(ids, added.ID)
	}
	if len(ids) == 0 || gen == 1 {
		return nil
	}
	return c.setBootOrder(id, ids)
}

func (c conn) addNetwork(set *wmi.Object, name, mac string) error {
	l, err := c.find("Msvm_VirtualEthernetSwitch", "")
	if err != nil {
		return err
	}
	i := slices.IndexFunc(l, func(o *wmi.Object) bool { return strings.EqualFold(o.String("ElementName"), name) })
	if i < 0 {
		return fmt.Errorf("there is no virtual switch %s", name)
	}
	guid, err := windows.GenerateGUID()
	if err != nil {
		return err
	}
	values := map[string]any{"VirtualSystemIdentifiers": []string{guid.String()}}
	if mac != "" {
		values["StaticMacAddress"], values["Address"] = true, strings.NewReplacer(":", "", "-", "").Replace(mac)
	}
	port, err := c.addDevice(set, "Msvm_SyntheticEthernetPortSettingData", "Synthetic Ethernet Port", values)
	if err != nil {
		return err
	}
	_, err = c.addDevice(set, "Msvm_EthernetPortAllocationSettingData", "Ethernet Connection",
		map[string]any{"Parent": port.Path(), "HostResource": []string{l[i].Path()}})
	return err
}

func (c conn) addTPM(set *wmi.Object) error {
	key, err := keyProtector(c.Context(), guardian)
	if err != nil {
		return err
	}
	sec, err := related(set, protection)
	if err != nil {
		return err
	}
	if _, err := c.invoke(security, "SetKeyProtector", "SecuritySettingData", sec, map[string]any{"KeyProtector": key}); err != nil {
		return err
	}
	if sec, err = related(set, protection); err != nil {
		return err
	}
	if err := sec.Set("TpmEnabled", true); err != nil {
		return err
	}
	_, err = c.invoke(security, "ModifySecuritySettings", "SecuritySettingData", sec, nil)
	return err
}

// Machine is a Hyper-V virtual machine.
type Machine struct {
	h        *Host
	id, name string
}

var (
	_ vm.Machine       = (*Machine)(nil)
	_ vm.Screenshotter = (*Machine)(nil)
	_ vm.Keyboard      = (*Machine)(nil)
	_ vm.GuestInfo     = (*Machine)(nil)
	_ vm.Thumbnailer   = (*Machine)(nil)
	_ vm.EventLog      = (*Machine)(nil)
)

func (m *Machine) ID() string   { return m.id }
func (m *Machine) Name() string { return m.name }

// What a task needs of the machine.
const (
	anyway  = 0
	change  = 1 << iota // the machine must be managed
	running             // the machine must run
)

// target is a machine in use: the machine and its settings.
type target struct {
	conn
	cs, set *wmi.Object
}

// with connects and runs f with the machine.
func (m *Machine) with(ctx context.Context, need int, what string, f func(t target) error) error {
	err := do(ctx, func(c conn) error {
		t := target{conn: c}
		var err error
		if t.cs, err = c.machine(m.id); err != nil {
			return err
		}
		if t.set, err = c.settings(m.id); err != nil {
			return err
		}
		if need&change != 0 && !strings.Contains(notesOf(t.set), marker) {
			return vm.ErrUnmanaged
		}
		if need&running != 0 && t.cs.Int("EnabledState") != stateRunning {
			return vm.ErrInvalidState
		}
		return f(t)
	})
	if err != nil {
		return fmt.Errorf("%s %s: %w", what, m.name, err)
	}
	return nil
}

func (m *Machine) Info(ctx context.Context) (vm.Info, error) {
	var l []vm.Info
	err := do(ctx, func(c conn) (err error) {
		l, err = query(c, m.id)
		return err
	})
	if err == nil && len(l) != 1 {
		err = vm.ErrNotFound
	}
	if err != nil {
		return vm.Info{}, fmt.Errorf("query %s: %w", m.name, err)
	}
	return l[0], nil
}

func (m *Machine) Adopt(ctx context.Context) error {
	return m.with(ctx, anyway, "adopt", func(t target) error {
		notes := notesOf(t.set)
		if strings.Contains(notes, marker) {
			return nil
		}
		if err := t.set.Set("Notes", []string{strings.TrimSpace(notes + "\n" + marker)}); err != nil {
			return err
		}
		return t.saveMachine(t.set)
	})
}

func (m *Machine) Start(ctx context.Context) error {
	return m.with(ctx, change, "start", func(t target) error { return t.setState(t.cs, stateRunning) })
}

func (m *Machine) Shutdown(ctx context.Context) error {
	return m.with(ctx, change|running, "shut down", func(t target) error {
		s, err := related(t.cs, "Msvm_ShutdownComponent")
		if errors.Is(err, vm.ErrNotFound) {
			return errors.New("the guest does not accept a shutdown request (integration services)")
		}
		if err != nil {
			return err
		}
		r, err := s.Call("InitiateShutdown", map[string]any{"Force": true, "Reason": "vmkit"})
		if err != nil {
			return err
		}
		if n := r.Int("ReturnValue"); n != 0 && n != 4096 {
			return fmt.Errorf("the guest refused to shut down (%d)", n)
		}
		return nil
	})
}

func (m *Machine) PowerOff(ctx context.Context) error {
	return m.with(ctx, change, "power off", func(t target) error { return t.setState(t.cs, stateOff) })
}

// Delete with disks removes the disk files in the directory that Create made
// for the machine. Disks elsewhere and other files stay.
func (m *Machine) Delete(ctx context.Context, disks bool) error {
	return m.with(ctx, change, "delete", func(t target) error {
		if s := stateOf(t.cs); s != vm.Off && s != vm.Saved {
			return vm.ErrInvalidState
		}
		_, dir, _ := strings.Cut(notesOf(t.set), marker)
		dir, _, _ = strings.Cut(dir, "\n")
		if err := t.destroy(m.id); err != nil {
			return err
		}
		if dir = strings.TrimSpace(dir); dir == "" {
			return nil
		}
		return cleanUp(dir, disks)
	})
}

// cleanUp removes the disks in a directory of a machine, and the directories
// that are empty then.
func cleanUp(dir string, disks bool) error {
	l, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range l {
		switch strings.ToLower(filepath.Ext(e.Name())) {
		case ".vhdx", ".avhdx", ".vhd", ".avhd", ".mrt", ".rct":
			if disks && e.Type().IsRegular() {
				if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
					return err
				}
			}
		}
	}
	return removeEmpty(dir)
}

func removeEmpty(dir string) error {
	l, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range l {
		if e.IsDir() { // not a link
			if err := removeEmpty(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	if l, err = os.ReadDir(dir); err != nil || len(l) > 0 {
		return err
	}
	return os.Remove(dir)
}

func (m *Machine) Drives(ctx context.Context) (out []vm.Drive, err error) {
	err = m.with(ctx, anyway, "drives of", func(t target) error {
		l, _, err := drives(t.set)
		for _, d := range l {
			out = append(out, d.Drive)
		}
		return err
	})
	return out, err
}

func (m *Machine) AttachDrive(ctx context.Context, d vm.DriveSpec) (_ vm.Drive, err error) {
	if err := d.Check(); err != nil {
		return vm.Drive{}, err
	}
	dir := ""
	err = m.with(ctx, change, "attach a drive to", func(t target) error {
		if dir = t.set.String("ConfigurationDataRoot"); dir == "" {
			return errors.New("the machine has no directory")
		}
		return nil
	})
	if err != nil {
		return vm.Drive{}, err
	}
	created, err := prepare(ctx, dir, &d)
	if err != nil {
		return vm.Drive{}, fmt.Errorf("attach a drive to %s: %w", m.name, err)
	}
	var out vm.Drive
	err = m.with(ctx, change, "attach a drive to", func(t target) (err error) {
		out, err = t.addDrive(t.set, d.Kind, d.Path)
		return err
	})
	if err != nil {
		if created != "" {
			os.Remove(created)
		}
		return vm.Drive{}, err
	}
	return out, nil
}

// DetachDrive leaves the empty CD drive if it cannot be removed, as from IDE
// while the machine runs.
func (m *Machine) DetachDrive(ctx context.Context, id string) error {
	return m.with(ctx, change, "detach a drive from", func(t target) error {
		d, err := findDrive(t.set, id)
		if err != nil {
			return err
		}
		if d.medium != nil {
			if err := t.removeDevice(d.medium); err != nil {
				return err
			}
		}
		if err := t.removeDevice(d.dev); err != nil && d.Kind != vm.CDROM {
			return err
		}
		return nil
	})
}

func (m *Machine) SetBootOrder(ctx context.Context, ids ...string) error {
	return m.with(ctx, change, "set the boot order of", func(t target) error {
		if t.cs.Int("EnabledState") != stateOff {
			return vm.ErrInvalidState
		}
		if isGeneration1(t.set) {
			return vm.ErrNotSupported
		}
		return t.setBootOrder(m.id, ids)
	})
}

func (m *Machine) Snapshots(ctx context.Context) (out []vm.Snapshot, err error) {
	err = m.with(ctx, anyway, "snapshots of", func(t target) error {
		out, err = t.snapshots(m.id)
		return err
	})
	return out, err
}

func (t target) snapshots(id string) ([]vm.Snapshot, error) {
	l, err := t.find(settings, "VirtualSystemIdentifier = "+wmi.Quote(id)+" AND VirtualSystemType = "+wmi.Quote("Microsoft:Hyper-V:Snapshot:Realized"))
	if err != nil || len(l) == 0 {
		return nil, err
	}
	// All disks at once: a query for each snapshot would take long.
	d, err := t.find(storage, "ResourceSubType = "+wmi.Quote("Microsoft:Hyper-V:Virtual Hard Disk"))
	if err != nil {
		return nil, err
	}
	// An ID is Microsoft:snapshot\controller\bus\place\L.
	type file struct {
		ctl   string
		at    int
		paths []string
	}
	files := map[string][]file{}
	for _, o := range d {
		p := strings.Split(o.String("InstanceID"), `\`)
		if len(p) < 4 {
			continue
		}
		at, _ := strconv.Atoi(p[3])
		files[settingsID(p[0])] = append(files[settingsID(p[0])], file{p[1] + `\` + p[2], at, o.Strings("HostResource")})
	}
	current := settingsID(t.set.String("Parent"))
	var out []vm.Snapshot
	for _, o := range l {
		s := vm.Snapshot{ID: settingsID(o.String("InstanceID")), Name: o.String("ElementName")}
		s.Current = s.ID == current
		s.Parent = settingsID(o.String("Parent"))
		if s.Created, err = parseTime(o.String("CreationTime")); err != nil {
			return nil, err
		}
		slices.SortStableFunc(files[s.ID], func(a, b file) int { return cmp.Or(cmp.Compare(a.ctl, b.ctl), cmp.Compare(a.at, b.at)) })
		for _, f := range files[s.ID] {
			s.Disks = append(s.Disks, f.paths...)
		}
		out = append(out, s)
	}
	slices.SortStableFunc(out, func(a, b vm.Snapshot) int { return a.Created.Compare(b.Created) })
	return out, nil
}

// parseTime reads a time of WMI: 20060102150405.000000+540, with the offset in
// minutes.
func parseTime(s string) (time.Time, error) {
	if len(s) != 25 {
		return time.Time{}, fmt.Errorf("unknown time %q", s)
	}
	min, err := strconv.Atoi(s[21:])
	if err != nil {
		return time.Time{}, fmt.Errorf("unknown time %q", s)
	}
	t, err := time.Parse("20060102150405.000000", s[:21])
	return t.Add(-time.Duration(min) * time.Minute), err
}

func (m *Machine) CreateSnapshot(ctx context.Context, name string) (vm.Snapshot, error) {
	if name == "" {
		return vm.Snapshot{}, errors.New("a snapshot needs a name")
	}
	list, err := m.Snapshots(ctx)
	if err != nil {
		return vm.Snapshot{}, err
	}
	if err := vm.FreeSnapshotName(list, name); err != nil {
		return vm.Snapshot{}, fmt.Errorf("snapshot %s: %w", m.name, err)
	}
	id := ""
	err = m.with(ctx, change, "snapshot", func(t target) error {
		svc, err := t.service(snapshots)
		if err != nil {
			return err
		}
		// Type 2 is a full snapshot. It becomes the parent of the machine.
		if _, err := t.call(svc, "CreateSnapshot", map[string]any{"AffectedSystem": t.cs.Path(), "SnapshotType": 2}); err != nil {
			return err
		}
		set, err := t.settings(m.id)
		if err != nil {
			return err
		}
		id = settingsID(set.String("Parent"))
		if id == "" || id == settingsID(t.set.String("Parent")) {
			return errors.New("the new snapshot was not found")
		}
		return t.rename(id, name)
	})
	if err != nil {
		return vm.Snapshot{}, err
	}
	if list, err = m.Snapshots(ctx); err != nil {
		return vm.Snapshot{}, err
	}
	return vm.FindSnapshot(list, id)
}

// rename changes the name of a snapshot.
func (c conn) rename(id, name string) error {
	s, err := c.settings(id)
	if err != nil {
		return err
	}
	if err := s.Set("ElementName", name); err != nil {
		return err
	}
	return c.saveMachine(s)
}

func (m *Machine) RenameSnapshot(ctx context.Context, name, newName string) error {
	list, err := m.Snapshots(ctx)
	if err != nil {
		return err
	}
	s, err := vm.FindSnapshot(list, name)
	if err != nil {
		return err
	}
	if !strings.EqualFold(newName, s.Name) {
		if err := vm.FreeSnapshotName(list, newName); err != nil {
			return err
		}
	}
	return m.with(ctx, change, "rename a snapshot of", func(t target) error { return t.rename(s.ID, newName) })
}

// onSnapshot calls a method of the snapshot service.
func (t target) onSnapshot(name, method, arg string) error {
	list, err := t.snapshots(t.cs.String("Name"))
	if err != nil {
		return err
	}
	s, err := vm.FindSnapshot(list, name)
	if err != nil {
		return err
	}
	o, err := t.settings(s.ID)
	if err != nil {
		return err
	}
	svc, err := t.service(snapshots)
	if err != nil {
		return err
	}
	_, err = t.call(svc, method, map[string]any{arg: o.Path()})
	return err
}

// RevertSnapshot turns a running machine off first. Afterwards the machine is
// off, or saved if the snapshot was taken while it ran.
func (m *Machine) RevertSnapshot(ctx context.Context, name string) error {
	// A wrong name must not turn the machine off.
	list, err := m.Snapshots(ctx)
	if err != nil {
		return err
	}
	if _, err := vm.FindSnapshot(list, name); err != nil {
		return err
	}
	return m.with(ctx, change, "revert", func(t target) error {
		if err := t.setState(t.cs, stateOff); err != nil {
			return err
		}
		return t.onSnapshot(name, "ApplySnapshot", "Snapshot")
	})
}

// DeleteSnapshot waits for the merge, which Hyper-V does in the background,
// so that the disk files are final afterwards.
func (m *Machine) DeleteSnapshot(ctx context.Context, name string) error {
	return m.with(ctx, change, "delete a snapshot of", func(t target) error {
		if err := t.onSnapshot(name, "DestroySnapshot", "AffectedSnapshot"); err != nil {
			return err
		}
		for wait := 500 * time.Millisecond; ; wait = 300 * time.Millisecond {
			if err := t.sleep(wait); err != nil {
				return err
			}
			cs, err := t.machine(m.id)
			if err != nil {
				return err
			}
			// The second value tells of work on snapshots, such as a merge.
			if len(cs.Ints("OperationalStatus")) < 2 {
				return nil
			}
		}
	})
}

func (m *Machine) Agent(_ context.Context, kind transport.Kind) (transport.Dialer, error) {
	if _, err := vm.ChooseTransport([]transport.Kind{transport.HVSock}, kind); err != nil {
		return nil, err
	}
	return transport.HVSockDialer{VMID: m.id}, nil
}

// Screenshot reads the screen of a running machine.
func (m *Machine) Screenshot(ctx context.Context) (image.Image, error) {
	return m.Thumbnail(ctx, 0, 0)
}

// Thumbnail reads the screen, scaled by Hyper-V to a size.
func (m *Machine) Thumbnail(ctx context.Context, width, height int) (image.Image, error) {
	var b []byte
	err := m.with(ctx, running, "screenshot of", func(t target) error {
		if width == 0 {
			width, height = 1024, 768
			heads, err := t.cs.Related("Msvm_VideoHead")
			if err != nil {
				return err
			}
			for _, v := range heads {
				if w := v.Int("CurrentHorizontalResolution"); w > 0 {
					width, height = w, v.Int("CurrentVerticalResolution")
					break
				}
			}
		}
		svc, err := t.service(management)
		if err != nil {
			return err
		}
		r, err := svc.Call("GetVirtualSystemThumbnailImage", map[string]any{"TargetSystem": t.cs.Path(), "WidthPixels": width, "HeightPixels": height})
		if err != nil {
			return err
		}
		if n := r.Int("ReturnValue"); n != 0 {
			return fmt.Errorf("no screen image (%d)", n)
		}
		if b = r.Bytes("ImageData"); len(b) < width*height*2 {
			return fmt.Errorf("%d bytes for %dx%d", len(b), width, height)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rgb565(b, width, height), nil
}

func rgb565(b []byte, w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range w * h {
		v := uint16(b[2*i]) | uint16(b[2*i+1])<<8
		r, g, bl := v>>11, v>>5&63, v&31
		img.SetRGBA(i%w, i/w, color.RGBA{uint8(r<<3 | r>>2), uint8(g<<2 | g>>4), uint8(bl<<3 | bl>>2), 255})
	}
	return img
}

// withKeyboard gives f a function that calls a method of the keyboard.
func (m *Machine) withKeyboard(ctx context.Context, what string, f func(call func(method, arg string, v any) error) error) error {
	return m.with(ctx, change|running, what, func(t target) error {
		k, err := related(t.cs, "Msvm_Keyboard")
		if errors.Is(err, vm.ErrNotFound) {
			return errors.New("the machine has no keyboard")
		}
		if err != nil {
			return err
		}
		return f(func(method, arg string, v any) error {
			if _, err := t.call(k, method, map[string]any{arg: v}); err != nil {
				return err
			}
			return t.sleep(40 * time.Millisecond)
		})
	})
}

// TypeText sends the text in pieces, because Hyper-V limits its length.
func (m *Machine) TypeText(ctx context.Context, text string) error {
	return m.withKeyboard(ctx, "type into", func(call func(string, string, any) error) error {
		for part := range slices.Chunk([]rune(strings.NewReplacer("\r\n", "\r", "\n", "\r").Replace(text)), 16) {
			if err := call("TypeText", "asciiText", string(part)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (m *Machine) PressKeys(ctx context.Context, names ...string) error {
	keys, err := vm.LookupKeys(names)
	if err != nil {
		return err
	}
	return m.withKeyboard(ctx, "press keys in", func(call func(string, string, any) error) error {
		var err error
		n := 0
		for ; n < len(keys) && err == nil; n++ {
			err = call("PressKey", "keyCode", keys[n].VK)
		}
		for n--; n >= 0; n-- { // also after an error, so that no key stays down
			err = cmp.Or(err, call("ReleaseKey", "keyCode", keys[n].VK))
		}
		return err
	})
}

// GuestInfo returns what the integration services report, such as OSVersion and
// FullyQualifiedDomainName, and the values that programs in the guest publish
// (the registry key SOFTWARE\Microsoft\Virtual Machine\Guest).
func (m *Machine) GuestInfo(ctx context.Context) (map[string]string, error) {
	var items []string
	err := m.with(ctx, running, "guest information of", func(t target) error {
		k, err := related(t.cs, "Msvm_KvpExchangeComponent")
		if errors.Is(err, vm.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		items = append(k.Strings("GuestIntrinsicExchangeItems"), k.Strings("GuestExchangeItems")...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, i := range items {
		var v struct {
			P []struct {
				Name  string `xml:"NAME,attr"`
				Value string `xml:"VALUE"`
			} `xml:"PROPERTY"`
		}
		if xml.Unmarshal([]byte(i), &v) != nil {
			continue
		}
		var name, data string
		for _, p := range v.P {
			switch p.Name {
			case "Name":
				name = p.Value
			case "Data":
				data = p.Value
			}
		}
		// The data of the unused RDPAddress keys is a sentence that says so.
		if name != "" && !strings.HasPrefix(name, "RDPAddress") {
			out[name] = data
		}
	}
	return out, nil
}
