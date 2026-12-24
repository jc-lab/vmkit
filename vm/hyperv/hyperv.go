//go:build windows

// Package hyperv is the backend for Hyper-V on this computer. It needs
// administrator rights. The Hyper-V PowerShell module is not needed.
//
// Spec.Options:
//
//   - generation: "2" (default, UEFI) or "1" (BIOS; disks and CDs are on IDE);
//   - dir: the directory for the machine's files. It may exist and have files
//     in it. Machine.Delete leaves all disks in it.
package hyperv

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jc-lab/vmkit/disk"
	"github.com/jc-lab/vmkit/transport"
	"github.com/jc-lab/vmkit/vm"
)

// Config sets up the backend.
type Config struct {
	// StorageDir holds the machines, one directory each. Empty means
	// Hyper-V's default.
	StorageDir string
}

// Host is Hyper-V on this computer.
type Host struct {
	cfg    Config
	mu     sync.Mutex
	idle   []*session
	closed bool
}

var _ vm.Host = (*Host)(nil)

// New connects to Hyper-V.
func New(cfg Config) (*Host, error) { return &Host{cfg: cfg}, nil }

func (h *Host) take() (*session, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, errors.New("the host is closed")
	}
	if n := len(h.idle); n > 0 {
		s := h.idle[n-1]
		h.idle = h.idle[:n-1]
		return s, nil
	}
	return startSession()
}

func (h *Host) give(s *session, broken bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if broken || h.closed || len(h.idle) >= 4 {
		s.close()
		return
	}
	h.idle = append(h.idle, s)
}

// Close ends the PowerShell sessions.
func (h *Host) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for _, s := range h.idle {
		s.close()
	}
	h.idle = nil
	return nil
}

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

type rawInfo struct {
	ID, Name, Notes                 string
	State, CPUs, Memory, Generation int
	Uptime                          float64
	Heartbeat, Snapshot             string
}

func (r rawInfo) info() vm.Info {
	i := vm.Info{ID: r.ID, Name: r.Name, CPUs: r.CPUs, MemoryMB: r.Memory, State: vm.Unknown,
		Managed: strings.Contains(r.Notes, marker), Uptime: time.Duration(r.Uptime) * time.Second,
		Details: map[string]string{"generation": fmt.Sprint(r.Generation)}}
	if r.Heartbeat != "" && r.State != 3 {
		i.Details["heartbeat"] = r.Heartbeat
	}
	if r.Snapshot != "" {
		i.Details["snapshot"] = r.Snapshot
	}
	switch r.State { // Msvm_ComputerSystem.EnabledState
	case 2:
		i.State = vm.Running
	case 3:
		i.State = vm.Off
	case 4, 32773, 32776: // shutting down, saving, pausing
		i.State = vm.Stopping
	case 6, 32769: // enabled but offline, suspended
		i.State = vm.Saved
	case 9, 32768: // quiesce, paused
		i.State = vm.Paused
	case 10, 32770, 32777: // starting, starting, resuming
		i.State = vm.Starting
	}
	return i
}

func (h *Host) List(ctx context.Context) ([]vm.Info, error) {
	raw, err := query[rawInfo](ctx, h, `Get-Info ''`, nil)
	if err != nil {
		return nil, err
	}
	var out []vm.Info
	for _, r := range raw {
		out = append(out, r.info())
	}
	return out, nil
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

// place makes the paths of a drive absolute, because Hyper-V does not know this
// process's directory, and creates the disk if it is a new one.
func place(ctx context.Context, dir string, d *vm.DriveSpec) (created string, err error) {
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
	if dir == "" {
		base := h.cfg.StorageDir
		if base == "" {
			def, err := query[string](ctx, h, `(Get-Obj Msvm_VirtualSystemManagementServiceSettingData).DefaultExternalDataRoot`, nil)
			if err != nil || len(def) != 1 || def[0] == "" {
				return nil, fmt.Errorf("find Hyper-V's directory: %v", err)
			}
			base = def[0]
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
			for _, p := range append(created, dir) { // the directory goes only if it is empty
				os.Remove(p)
			}
		}
	}()
	for i := range s.Drives {
		p, err := place(ctx, dir, &s.Drives[i])
		if err != nil {
			return nil, err
		}
		if p != "" {
			created = append(created, p)
		}
	}
	out, err := query[string](ctx, h, `
$s=$a.spec; $svc=Get-Svc Msvm_VirtualSystemManagementService
$n=([wmiclass]"$($ns):Msvm_VirtualSystemSettingData").CreateInstance()
$n.ElementName=$s.name; $n.VirtualSystemSubType="Microsoft:Hyper-V:SubType:$($a.gen)"; $n.Notes=[string[]]@($a.notes)
$n.ConfigurationDataRoot=$a.dir; $n.SnapshotDataRoot=$a.dir; $n.SwapFileDataRoot=$a.dir
$n.AutomaticStartupAction=2; $n.AutomaticShutdownAction=4 # none, shut down
$n.AutomaticSnapshotsEnabled=$false; $n.UserSnapshotType=5 # standard
if ($a.gen -eq 2) { $n.SecureBootEnabled=[bool]$s.secureBoot; if ($s.secureBoot) { $n.SecureBootTemplateId='1734c6e8-3154-4dda-ba5f-a874cc483422' } } # MicrosoftWindows
$cs=[wmi](Invoke-Job $svc DefineSystem @{SystemSettings=$n.GetText(1)}).ResultingSystem
try {
  $set=Find-Set $cs.Name
  $m=@($set.GetRelated('Msvm_MemorySettingData'))[0]; $m.DynamicMemoryEnabled=$false
  $m.VirtualQuantity=$m.Reservation=$m.Limit=[uint64]$s.memoryMB; Set-Device $m
  $c=@($set.GetRelated('Msvm_ProcessorSettingData'))[0]; $c.VirtualQuantity=[uint64]$s.cpus
  if ($s.nested) { $c.ExposeVirtualizationExtensions=$true }; Set-Device $c
  if ($s.network) {
    $sw=@(Get-Obj Msvm_VirtualEthernetSwitch | Where-Object ElementName -eq $s.network)[0]; if (!$sw) { throw "there is no virtual switch $($s.network)" }
    $p=New-Device Msvm_SyntheticEthernetPortSettingData 'Synthetic Ethernet Port'
    $p.VirtualSystemIdentifiers=[string[]]@("{$([guid]::NewGuid())}")
    if ($s.mac) { $p.StaticMacAddress=$true; $p.Address=$s.mac -replace '[:-]','' }
    $p=Add-Device $set $p
    $e=New-Device Msvm_EthernetPortAllocationSettingData 'Ethernet Connection'
    $e.Parent=$p.__PATH; $e.HostResource=[string[]]@($sw.__PATH); $null=Add-Device $set $e
  }
  if ($a.gen -eq 2) { $null=Add-Device $set (New-Device Msvm_ResourceAllocationSettingData 'Synthetic SCSI Controller') }
  if ($s.tpm) {
    $g=Get-HgsGuardian -Name UntrustedGuardian -ErrorAction SilentlyContinue
    if (!$g) { $g=New-HgsGuardian -Name UntrustedGuardian -GenerateCertificates }
    $key=(New-HgsKeyProtector -Owner $g -AllowUntrustedRoot).RawData
    $sec=Get-Svc Msvm_SecurityService
    $null=Invoke-Job $sec SetKeyProtector @{SecuritySettingData=@($set.GetRelated('Msvm_SecuritySettingData'))[0].GetText(1);KeyProtector=[byte[]]$key}
    $t=@($set.GetRelated('Msvm_SecuritySettingData'))[0]; $t.TpmEnabled=$true
    $null=Invoke-Job $sec ModifySecuritySettings @{SecuritySettingData=$t.GetText(1)}
  }
  $ids=@(foreach ($d in @($s.drives)) { if ($d) { (Add-Drive $set $d.kind $d.path).id } })
  if ($ids -and $a.gen -eq 2) { Set-BootOrder $cs.Name $ids }
} catch { $e=$_; try { $null=Invoke-Job $svc DestroySystem @{AffectedSystem=$cs.__PATH} } catch {}; throw $e }
$cs.Name.ToLower()`, map[string]any{"spec": s, "dir": dir, "notes": notes, "gen": gen})
	if err != nil {
		return nil, err
	}
	if len(out) != 1 {
		return nil, errors.New("unexpected result")
	}
	return &Machine{h: h, id: out[0], name: s.Name}, nil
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

// What a script needs of the machine.
const (
	anyway  = 0
	change  = 1 << iota // the machine must be managed
	running             // the machine must run
)

// script runs with $cs and $set of the machine.
func script[T any](ctx context.Context, m *Machine, need int, what, body string, args map[string]any) ([]T, error) {
	if args == nil {
		args = map[string]any{}
	}
	args["id"] = m.id
	pre := "$cs=Find-VM $a.id; $set=Find-Set $a.id\n"
	if need&change != 0 {
		pre += "if (!\"$($set.Notes)\".Contains('" + marker + "')) { throw 'vmkit:unmanaged' }\n"
	}
	if need&running != 0 {
		pre += "if ($cs.EnabledState -ne 2) { throw 'vmkit:state' }\n"
	}
	out, err := query[T](ctx, m.h, pre+body, args)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", what, m.name, err)
	}
	return out, nil
}

func (m *Machine) change(ctx context.Context, what, body string, args map[string]any) error {
	_, err := script[any](ctx, m, change, what, body, args)
	return err
}

func (m *Machine) Info(ctx context.Context) (vm.Info, error) {
	r, err := query[rawInfo](ctx, m.h, `Get-Info $a.id`, map[string]any{"id": m.id})
	if err == nil && len(r) != 1 {
		err = vm.ErrNotFound
	}
	if err != nil {
		return vm.Info{}, fmt.Errorf("query %s: %w", m.name, err)
	}
	return r[0].info(), nil
}

func (m *Machine) Adopt(ctx context.Context) error {
	_, err := script[any](ctx, m, anyway, "adopt",
		"if (!\"$($set.Notes)\".Contains($a.marker)) { $set.Notes=[string[]]@(\"$($set.Notes -join \"`n\")`n$($a.marker)\".Trim()); Set-Machine $set }",
		map[string]any{"marker": marker})
	return err
}

func (m *Machine) Start(ctx context.Context) error {
	return m.change(ctx, "start", `if ($cs.EnabledState -ne 2) { $null=Invoke-Job $cs RequestStateChange @{RequestedState=2} }`, nil)
}

func (m *Machine) Shutdown(ctx context.Context) error {
	_, err := script[any](ctx, m, change|running, "shut down", `
$c=$cs.GetRelated('Msvm_ShutdownComponent') | Select-Object -First 1
if (!$c) { throw 'the guest does not accept a shutdown request (integration services)' }
$r=$c.InitiateShutdown($true,'vmkit')
if ($r.ReturnValue -notin 0,4096) { throw "the guest refused to shut down ($($r.ReturnValue))" }`, nil)
	return err
}

func (m *Machine) PowerOff(ctx context.Context) error {
	return m.change(ctx, "power off", `if ($cs.EnabledState -ne 3) { $null=Invoke-Job $cs RequestStateChange @{RequestedState=3} }`, nil)
}

// Delete with disks removes the disk files in the directory that Create made
// for the machine. Disks elsewhere and other files stay.
func (m *Machine) Delete(ctx context.Context, disks bool) error {
	return m.change(ctx, "delete", `
if ($cs.EnabledState -notin 3,6,32769) { throw 'vmkit:state' }
$n="$($set.Notes -join "`+"`n"+`")"; $dir=($n.Substring($n.IndexOf($a.marker)+$a.marker.Length) -split "\r?\n")[0].Trim()
$null=Invoke-Job (Get-Svc Msvm_VirtualSystemManagementService) DestroySystem @{AffectedSystem=$cs.__PATH}
for ($i=0; $i -lt 600 -and (Get-Obj Msvm_ComputerSystem "Name='$($cs.Name)'"); $i++) { Start-Sleep -Milliseconds 500 }
if ($dir -and (Test-Path -LiteralPath $dir)) {
  if ($a.disks) { Get-ChildItem -LiteralPath $dir -File | Where-Object Extension -in '.vhdx','.avhdx','.vhd','.avhd','.mrt','.rct' | ForEach-Object { Remove-Item -LiteralPath $_.FullName -Force } }
  foreach ($e in @(Get-ChildItem -LiteralPath $dir -Recurse -Directory | Sort-Object { $_.FullName.Length } -Descending)+@(Get-Item -LiteralPath $dir)) {
    if ($e -and !@(Get-ChildItem -LiteralPath $e.FullName -Force)) { Remove-Item -LiteralPath $e.FullName -Force } }
}`, map[string]any{"marker": marker, "disks": disks})
}

func (m *Machine) Drives(ctx context.Context) ([]vm.Drive, error) {
	return script[vm.Drive](ctx, m, anyway, "drives of", `Get-Drives $set | Select-Object id,kind,path`, nil)
}

func (m *Machine) AttachDrive(ctx context.Context, d vm.DriveSpec) (_ vm.Drive, err error) {
	if err := d.Check(); err != nil {
		return vm.Drive{}, err
	}
	dir, err := script[string](ctx, m, change, "attach a drive to", `$set.ConfigurationDataRoot`, nil)
	if err != nil {
		return vm.Drive{}, err
	}
	if len(dir) != 1 {
		return vm.Drive{}, errors.New("attach drive: the machine has no directory")
	}
	created, err := place(ctx, dir[0], &d)
	if err != nil {
		return vm.Drive{}, fmt.Errorf("attach a drive to %s: %w", m.name, err)
	}
	out, err := script[vm.Drive](ctx, m, change, "attach a drive to", `Add-Drive $set $a.drive.kind $a.drive.path`, map[string]any{"drive": d})
	if err == nil && len(out) != 1 {
		err = errors.New("attach drive: unexpected result")
	}
	if err != nil {
		if created != "" {
			os.Remove(created)
		}
		return vm.Drive{}, err
	}
	return out[0], nil
}

// DetachDrive leaves the empty CD drive if it cannot be removed, as from IDE
// while the machine runs.
func (m *Machine) DetachDrive(ctx context.Context, id string) error {
	return m.change(ctx, "detach a drive from", `
$d=Find-Drive $set $a.drive
if ($d.medium) { Remove-Device $d.medium }
try { Remove-Device $d.drive } catch { if ($d.kind -ne 'cdrom') { throw } }`, map[string]any{"drive": id})
}

func (m *Machine) SetBootOrder(ctx context.Context, ids ...string) error {
	return m.change(ctx, "set the boot order of", `
if ($cs.EnabledState -ne 3) { throw 'vmkit:state' }
if ($set.VirtualSystemSubType -like '*:1') { throw 'vmkit:unsupported' }
Set-BootOrder $a.id $a.ids`, map[string]any{"ids": ids})
}

func (m *Machine) Snapshots(ctx context.Context) ([]vm.Snapshot, error) {
	return script[vm.Snapshot](ctx, m, anyway, "snapshots of", `
$cur=Get-ID $set.Parent
# All disks at once: a query for each snapshot would take long. An ID is Microsoft:snapshot\controller\bus\place\L.
$disks=@{}; foreach ($d in Get-Obj Msvm_StorageAllocationSettingData "ResourceSubType='Microsoft:Hyper-V:Virtual Hard Disk'" | Sort-Object { ($_.InstanceID -split '\\')[1,2] -join '\' },{ [int]($_.InstanceID -split '\\')[3] }) {
  $disks[($d.InstanceID -split '\\')[0]]+=[string[]]@($d.HostResource) }
foreach ($s in Get-Obj Msvm_VirtualSystemSettingData "VirtualSystemIdentifier='$($cs.Name)' AND VirtualSystemType='Microsoft:Hyper-V:Snapshot:Realized'" | Sort-Object CreationTime) {
  $id=$s.InstanceID.Replace('Microsoft:','').ToLower()
  [pscustomobject]@{ id=$id; name=$s.ElementName; parent=(Get-ID $s.Parent); created=[Management.ManagementDateTimeConverter]::ToDateTime($s.CreationTime).ToUniversalTime().ToString('o')
    current=($id -eq $cur); disks=[string[]]@($disks[$s.InstanceID]) } }`, nil)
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
	// Type 2 is a full snapshot. It becomes the parent of the machine.
	id, err := script[string](ctx, m, change, "snapshot", `
$null=Invoke-Job (Get-Svc Msvm_VirtualSystemSnapshotService) CreateSnapshot @{AffectedSystem=$cs.__PATH;SnapshotType=2}
$id=Get-ID (Find-Set $a.id).Parent
if (!$id -or $id -eq (Get-ID $set.Parent)) { throw 'the new snapshot was not found' }
$s=Find-Set $id; $s.ElementName=$a.name; Set-Machine $s; $id`, map[string]any{"name": name})
	if err != nil {
		return vm.Snapshot{}, err
	}
	if len(id) != 1 {
		return vm.Snapshot{}, errors.New("snapshot: unexpected result")
	}
	if list, err = m.Snapshots(ctx); err != nil {
		return vm.Snapshot{}, err
	}
	return vm.FindSnapshot(list, id[0])
}

// onSnapshot runs with $s, the snapshot, and $svc, the snapshot service.
func (m *Machine) onSnapshot(ctx context.Context, what, name, body string, args map[string]any) error {
	list, err := m.Snapshots(ctx)
	if err != nil {
		return err
	}
	s, err := vm.FindSnapshot(list, name)
	if err != nil {
		return err
	}
	if n, ok := args["name"].(string); ok && !strings.EqualFold(n, s.Name) {
		if err := vm.FreeSnapshotName(list, n); err != nil {
			return err
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	args["snap"] = s.ID
	return m.change(ctx, what, "$s=Find-Set $a.snap; $svc=Get-Svc Msvm_VirtualSystemSnapshotService\n"+body, args)
}

func (m *Machine) RenameSnapshot(ctx context.Context, name, newName string) error {
	return m.onSnapshot(ctx, "rename a snapshot of", name, `$s.ElementName=$a.name; Set-Machine $s`, map[string]any{"name": newName})
}

// RevertSnapshot turns a running machine off first. Afterwards the machine is
// off, or saved if the snapshot was taken while it ran.
func (m *Machine) RevertSnapshot(ctx context.Context, name string) error {
	return m.onSnapshot(ctx, "revert", name, `
if ($cs.EnabledState -ne 3) { $null=Invoke-Job $cs RequestStateChange @{RequestedState=3} }
$null=Invoke-Job $svc ApplySnapshot @{Snapshot=$s.__PATH}`, nil)
}

// DeleteSnapshot waits for the merge, which Hyper-V does in the background,
// so that the disk files are final afterwards.
func (m *Machine) DeleteSnapshot(ctx context.Context, name string) error {
	return m.onSnapshot(ctx, "delete a snapshot of", name, `
$null=Invoke-Job $svc DestroySnapshot @{AffectedSnapshot=$s.__PATH}
Start-Sleep -Milliseconds 500
# The second value of the status tells of work on snapshots, such as a merge.
while (@((Find-VM $a.id).OperationalStatus).Count -gt 1) { Start-Sleep -Milliseconds 300 }`, nil)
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
	out, err := script[struct {
		W, H int
		Data string
	}](ctx, m, running, "screenshot of", `
$w=$a.w; $h=$a.h
if (!$w) { $w=1024; $h=768; $v=$cs.GetRelated('Msvm_VideoHead') | Where-Object CurrentHorizontalResolution | Select-Object -First 1; if ($v) { $w=[int]$v.CurrentHorizontalResolution; $h=[int]$v.CurrentVerticalResolution } }
$r=(Get-Svc Msvm_VirtualSystemManagementService).GetVirtualSystemThumbnailImage($cs,$w,$h)
if ($r.ReturnValue -ne 0) { throw "no screen image ($($r.ReturnValue))" }
[pscustomobject]@{ w=$w; h=$h; data=[Convert]::ToBase64String($r.ImageData) }`, map[string]any{"w": width, "h": height})
	if err != nil {
		return nil, err
	}
	if len(out) != 1 {
		return nil, errors.New("screenshot: unexpected result")
	}
	b, err := base64.StdEncoding.DecodeString(out[0].Data)
	if err != nil {
		return nil, fmt.Errorf("screenshot: %w", err)
	}
	if len(b) < out[0].W*out[0].H*2 {
		return nil, fmt.Errorf("screenshot: %d bytes for %dx%d", len(b), out[0].W, out[0].H)
	}
	return rgb565(b, out[0].W, out[0].H), nil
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

const keyboard = `
$k=$cs.GetRelated('Msvm_Keyboard') | Select-Object -First 1
if (!$k) { throw 'the machine has no keyboard' }
`

// TypeText sends the text in pieces, because Hyper-V limits its length.
func (m *Machine) TypeText(ctx context.Context, text string) error {
	_, err := script[any](ctx, m, change|running, "type into", keyboard+`
for ($i=0; $i -lt $a.text.Length; $i+=16) {
  $r=$k.TypeText($a.text.Substring($i,[Math]::Min(16,$a.text.Length-$i))); if ($r.ReturnValue -ne 0) { throw "typing failed ($($r.ReturnValue))" }
  Start-Sleep -Milliseconds 50 }`, map[string]any{"text": strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r")})
	return err
}

func (m *Machine) PressKeys(ctx context.Context, names ...string) error {
	keys, err := vm.LookupKeys(names)
	if err != nil {
		return err
	}
	var vk []int
	for _, k := range keys {
		vk = append(vk, k.VK)
	}
	_, err = script[any](ctx, m, change|running, "press keys in", keyboard+`
foreach ($c in $a.keys) { $r=$k.PressKey($c); if ($r.ReturnValue -ne 0) { throw "key failed ($($r.ReturnValue))" }; Start-Sleep -Milliseconds 30 }
$rev=@($a.keys); [array]::Reverse($rev); foreach ($c in $rev) { $null=$k.ReleaseKey($c); Start-Sleep -Milliseconds 30 }`, map[string]any{"keys": vk})
	return err
}

// GuestInfo returns what the integration services report, such as OSVersion and
// FullyQualifiedDomainName, and the values that programs in the guest publish
// (the registry key SOFTWARE\Microsoft\Virtual Machine\Guest).
func (m *Machine) GuestInfo(ctx context.Context) (map[string]string, error) {
	items, err := script[string](ctx, m, running, "guest information of", `
$c=$cs.GetRelated('Msvm_KvpExchangeComponent') | Select-Object -First 1
if ($c) { $c.GuestIntrinsicExchangeItems; $c.GuestExchangeItems }`, nil)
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

// Events reads the logs of Hyper-V's worker and management service.
func (m *Machine) Events(ctx context.Context, from, to time.Time) ([]vm.Event, error) {
	raw, err := script[struct {
		Time      time.Time
		ID, Level int
		Message   string
	}](ctx, m, anyway, "events of", events+`
$f=@{ LogName='Microsoft-Windows-Hyper-V-Worker-Admin','Microsoft-Windows-Hyper-V-VMMS-Admin'; Level=1,2,3; StartTime=(Get-Local $a.from); EndTime=(Get-Local $a.to) }
Get-Events @{FilterHashtable=$f} | Where-Object { "$($_.Message)" -like "*$($cs.Name)*" } | Sort-Object TimeCreated |
  ForEach-Object { [pscustomobject]@{ time=$_.TimeCreated.ToUniversalTime().ToString('o'); id=$_.Id; level=[int]$_.Level; message=$_.Message } }`,
		map[string]any{"from": from, "to": to})
	var out []vm.Event
	for _, r := range raw {
		out = append(out, vm.Event{Time: r.Time, ID: r.ID, Message: r.Message, Level: map[int]string{1: "critical", 2: "error"}[r.Level]})
		if r.Level == 3 {
			out[len(out)-1].Level = "warning"
		}
	}
	return out, err
}

// Restarts counts event 18514, which the worker logs when the guest restarts.
func (m *Machine) Restarts(ctx context.Context, since time.Time) (int, error) {
	n, err := script[int](ctx, m, anyway, "restarts of", events+`
$x="*[System[EventID=18514 and TimeCreated[@SystemTime>='$((Get-Local $a.since).ToUniversalTime().ToString('o'))']]] and *[UserData/VmlEventLog/VmId='$($cs.Name)']"
@(Get-Events @{LogName='Microsoft-Windows-Hyper-V-Worker-Admin'; FilterXPath=$x}).Count`, map[string]any{"since": since})
	if err != nil || len(n) != 1 {
		return 0, err
	}
	return n[0], nil
}

// Get-WinEvent fails when nothing matches.
const events = `
function Get-Local($t) { [DateTimeOffset]::Parse($t,[Globalization.CultureInfo]::InvariantCulture).LocalDateTime }
function Get-Events($p) { try { Get-WinEvent @p } catch { if ($_.FullyQualifiedErrorId -notlike 'NoMatchingEventsFound*') { throw } } }
`
