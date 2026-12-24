//go:build windows

// Package hyperv is the backend for Hyper-V on this computer. It needs
// administrator rights and the Hyper-V PowerShell module.
package hyperv

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/color"
	"strings"
	"sync"
	"time"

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

func (h *Host) take(fresh bool) (*session, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, errors.New("the host is closed")
	}
	if n := len(h.idle); n > 0 && !fresh {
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
}

func (r rawInfo) info() vm.Info {
	i := vm.Info{ID: r.ID, Name: r.Name, CPUs: r.CPUs, MemoryMB: r.Memory, State: vm.Unknown,
		Managed: strings.Contains(r.Notes, marker), Uptime: time.Duration(r.Uptime) * time.Second,
		Details: map[string]string{"generation": fmt.Sprint(r.Generation)}}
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

const addDrive = `
function Add-Drive($vm,$d,$dir) {
  if ($d.kind -eq 'cdrom') {
    $free=@(Get-VMDvdDrive -VM $vm | Where-Object { !$_.Path })
    if ($free) { if ($d.path) { Set-VMDvdDrive -VMDvdDrive $free[0] -Path $d.path }; $n=$free[0] }
    elseif ($d.path) { $n=Add-VMDvdDrive -VM $vm -Path $d.path -Passthru }
    else { $n=Add-VMDvdDrive -VM $vm -Passthru }
    $p=$d.path
  } else {
    $p=$d.path
    if ($d.size -or $d.parent) {
      if (!$p) { for ($i=0; Test-Path -LiteralPath ($p=Join-Path $dir "disk$i.vhdx"); $i++) {} }
      if (Test-Path -LiteralPath $p) { throw "$p already exists" }
      $null=New-Item -ItemType Directory -Force -Path (Split-Path $p)
      if ($d.parent -and $d.size) { throw 'a disk with a parent takes the size of its parent' }
      if ($d.parent) { $null=New-VHD -Path $p -ParentPath $d.parent -Differencing }
      else { $null=New-VHD -Path $p -SizeBytes ([uint64]$d.size) -Dynamic }
    }
    $n=Add-VMHardDiskDrive -VM $vm -Path $p -ControllerType SCSI -Passthru
  }
  [pscustomobject]@{ id="scsi:$($n.ControllerNumber):$($n.ControllerLocation)"; kind=$d.kind; path="$p" }
}`

func (h *Host) Create(ctx context.Context, s vm.Spec) (vm.Machine, error) {
	if err := s.Normalize(); err != nil {
		return nil, err
	}
	for k := range s.Options {
		return nil, fmt.Errorf("option %q: %w", k, vm.ErrNotSupported)
	}
	for _, k := range s.Transports {
		if k != transport.HVSock {
			return nil, fmt.Errorf("transport %s: %w", k, vm.ErrNotSupported)
		}
	}
	out, err := module[string](ctx, h, addDrive+`
$s=$a.spec
if (@(Get-VM | Where-Object Name -eq $s.name)) { throw "a machine named $($s.name) already exists" }
$base=$a.dir; if (!$base) { $base=(Get-VMHost).VirtualMachinePath }
$dir=Join-Path $base $s.name
if ((Test-Path -LiteralPath $dir) -and @(Get-ChildItem -LiteralPath $dir -Force)) { throw "$dir exists and is not empty" }
$vm=New-VM -Name $s.name -Generation 2 -MemoryStartupBytes ([int64]$s.memoryMB*1MB) -NoVHD -Path $base
try {
  Set-VM -VM $vm -Notes ($a.marker+$dir) -ProcessorCount $s.cpus -StaticMemory -AutomaticCheckpointsEnabled $false -CheckpointType Standard -AutomaticStartAction Nothing -AutomaticStopAction ShutDown
  Get-VMNetworkAdapter -VM $vm | Remove-VMNetworkAdapter
  if ($s.network) {
    Add-VMNetworkAdapter -VM $vm -SwitchName $s.network
    if ($s.mac) { Get-VMNetworkAdapter -VM $vm | Set-VMNetworkAdapter -StaticMacAddress ($s.mac -replace '[:-]','') }
  }
  if ($s.secureBoot) { Set-VMFirmware -VM $vm -EnableSecureBoot On -SecureBootTemplate MicrosoftWindows } else { Set-VMFirmware -VM $vm -EnableSecureBoot Off }
  if ($s.tpm) { Set-VMKeyProtector -VM $vm -NewLocalKeyProtector; Enable-VMTPM -VM $vm }
  if ($s.nested) { Set-VMProcessor -VM $vm -ExposeVirtualizationExtensions $true }
  foreach ($d in @($s.drives)) { if ($d) { $null=Add-Drive $vm $d $dir } }
  $order=@(@(Get-VMHardDiskDrive -VM $vm)+@(Get-VMDvdDrive -VM $vm) | Where-Object { $_ } | Sort-Object ControllerNumber,ControllerLocation)
  if ($order) { Set-VMFirmware -VM $vm -BootOrder $order }
} catch { $e=$_; try { Remove-VM -VM $vm -Force } catch {}; throw $e }
"$($vm.Id)"`, map[string]any{"spec": s, "dir": h.cfg.StorageDir, "marker": marker})
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", s.Name, err)
	}
	if len(out) != 1 {
		return nil, fmt.Errorf("create %s: unexpected result", s.Name)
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
)

func (m *Machine) ID() string   { return m.id }
func (m *Machine) Name() string { return m.name }

// script runs with $vm set; scripts that change something refuse unmanaged
// machines.
func script[T any](ctx context.Context, m *Machine, change bool, what, body string, args map[string]any) ([]T, error) {
	if args == nil {
		args = map[string]any{}
	}
	args["id"] = m.id
	pre := "$vm=Find-VM $a.id\n"
	if change {
		pre += "if (!\"$($vm.Notes)\".Contains('" + marker + "')) { throw 'vmkit:unmanaged' }\n"
	}
	out, err := module[T](ctx, m.h, pre+body, args)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", what, m.name, err)
	}
	return out, nil
}

// wmi runs a script with $cs, the machine's Msvm_ComputerSystem.
func wmi[T any](ctx context.Context, m *Machine, change bool, what, body string, args map[string]any) ([]T, error) {
	i, err := m.Info(ctx)
	if err == nil && change && !i.Managed {
		err = vm.ErrUnmanaged
	}
	if err == nil && i.State != vm.Running {
		err = vm.ErrInvalidState
	}
	if args == nil {
		args = map[string]any{}
	}
	args["id"] = m.id
	var out []T
	if err == nil {
		out, err = query[T](ctx, m.h, "$cs=Find-WMI $a.id\n"+body, args)
	}
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", what, m.name, err)
	}
	return out, nil
}

func (m *Machine) change(ctx context.Context, what, body string, args map[string]any) error {
	_, err := script[any](ctx, m, true, what, body, args)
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
	_, err := script[any](ctx, m, false, "adopt",
		"if (!\"$($vm.Notes)\".Contains($a.marker)) { Set-VM -VM $vm -Notes (\"$($vm.Notes)`n\"+$a.marker).Trim() }",
		map[string]any{"marker": marker})
	return err
}

func (m *Machine) Start(ctx context.Context) error {
	return m.change(ctx, "start", `if ($vm.State -ne 'Running') { Start-VM -VM $vm }`, nil)
}

func (m *Machine) Shutdown(ctx context.Context) error {
	_, err := wmi[any](ctx, m, true, "shut down", `
$c=$cs.GetRelated('Msvm_ShutdownComponent') | Select-Object -First 1
if (!$c) { throw 'the guest does not accept a shutdown request (integration services)' }
$r=$c.InitiateShutdown($true,'vmkit')
if ($r.ReturnValue -notin 0,4096) { throw "the guest refused to shut down ($($r.ReturnValue))" }`, nil)
	return err
}

func (m *Machine) PowerOff(ctx context.Context) error {
	return m.change(ctx, "power off", `if ($vm.State -ne 'Off') { Stop-VM -VM $vm -TurnOff -Force }`, nil)
}

// Delete with disks removes the disk files in the directory that Create made
// for the machine. Disks elsewhere and other files stay.
func (m *Machine) Delete(ctx context.Context, disks bool) error {
	return m.change(ctx, "delete", `
if ($vm.State -notin 'Off','Saved') { throw 'vmkit:state' }
$n="$($vm.Notes)"; $dir=($n.Substring($n.IndexOf($a.marker)+$a.marker.Length) -split "\r?\n")[0].Trim()
Remove-VM -VM $vm -Force
for ($i=0; $i -lt 600 -and @(Get-VM | Where-Object { "$($_.Id)" -eq $a.id }); $i++) { Start-Sleep -Milliseconds 500 }
if ($dir -and (Test-Path -LiteralPath $dir)) {
  if ($a.disks) { Get-ChildItem -LiteralPath $dir -File | Where-Object Extension -in '.vhdx','.avhdx','.vhd','.avhd','.mrt','.rct' | ForEach-Object { Remove-Item -LiteralPath $_.FullName -Force } }
  foreach ($e in @(Get-ChildItem -LiteralPath $dir -Recurse -Directory | Sort-Object { $_.FullName.Length } -Descending)+@(Get-Item -LiteralPath $dir)) {
    if ($e -and !@(Get-ChildItem -LiteralPath $e.FullName -Force)) { Remove-Item -LiteralPath $e.FullName -Force } }
}`, map[string]any{"marker": marker, "disks": disks})
}

func (m *Machine) Drives(ctx context.Context) ([]vm.Drive, error) {
	return script[vm.Drive](ctx, m, false, "drives of", `
foreach ($d in @(Get-VMHardDiskDrive -VM $vm)+@(Get-VMDvdDrive -VM $vm) | Where-Object { $_ } | Sort-Object ControllerNumber,ControllerLocation) {
  [pscustomobject]@{ id="$("$($d.ControllerType)".ToLower() -replace '^$','scsi'):$($d.ControllerNumber):$($d.ControllerLocation)"
    kind=$(if ($d -is [Microsoft.HyperV.PowerShell.DvdDrive]) { 'cdrom' } else { 'disk' }); path="$($d.Path)" } }`, nil)
}

func (m *Machine) AttachDrive(ctx context.Context, d vm.DriveSpec) (vm.Drive, error) {
	if err := d.Check(); err != nil {
		return vm.Drive{}, err
	}
	out, err := script[vm.Drive](ctx, m, true, "attach a drive to",
		addDrive+"\nAdd-Drive $vm $a.drive $vm.ConfigurationLocation", map[string]any{"drive": d})
	if err != nil {
		return vm.Drive{}, err
	}
	if len(out) != 1 {
		return vm.Drive{}, errors.New("attach drive: unexpected result")
	}
	return out[0], nil
}

func (m *Machine) DetachDrive(ctx context.Context, id string) error {
	return m.change(ctx, "detach a drive from", `
$d=Find-Drive $vm $a.drive
if ($d -is [Microsoft.HyperV.PowerShell.DvdDrive]) { Remove-VMDvdDrive -VMDvdDrive $d } else { Remove-VMHardDiskDrive -VMHardDiskDrive $d }`,
		map[string]any{"drive": id})
}

func (m *Machine) SetBootOrder(ctx context.Context, ids ...string) error {
	return m.change(ctx, "set the boot order of", `
if ($vm.State -ne 'Off') { throw 'vmkit:state' }
$first=@($a.ids | ForEach-Object { Find-Drive $vm $_ })
$rest=@((Get-VMFirmware -VM $vm).BootOrder | Where-Object { !($_.BootType -eq 'Drive' -and "scsi:$($_.Device.ControllerNumber):$($_.Device.ControllerLocation)" -in $a.ids) })
Set-VMFirmware -VM $vm -BootOrder ($first+$rest)`, map[string]any{"ids": ids})
}

func (m *Machine) Snapshots(ctx context.Context) ([]vm.Snapshot, error) {
	return script[vm.Snapshot](ctx, m, false, "snapshots of", `
foreach ($s in Get-VMSnapshot -VM $vm | Sort-Object CreationTime) {
  [pscustomobject]@{ id="$($s.Id)"; name=$s.Name; parent="$($s.ParentSnapshotId)"; created=$s.CreationTime.ToUniversalTime().ToString('o'); current=("$($s.Id)" -eq "$($vm.ParentSnapshotId)") } }`, nil)
}

func (m *Machine) CreateSnapshot(ctx context.Context, name string) (vm.Snapshot, error) {
	if name == "" {
		return vm.Snapshot{}, errors.New("a snapshot needs a name")
	}
	if err := m.change(ctx, "snapshot", `
if (@(Get-VMSnapshot -VM $vm | Where-Object Name -eq $a.name)) { throw "a snapshot named $($a.name) already exists" }
Checkpoint-VM -VM $vm -SnapshotName $a.name`, map[string]any{"name": name}); err != nil {
		return vm.Snapshot{}, err
	}
	list, err := m.Snapshots(ctx)
	if err != nil {
		return vm.Snapshot{}, err
	}
	return vm.FindSnapshot(list, name)
}

func (m *Machine) onSnapshot(ctx context.Context, what, name, body string) error {
	list, err := m.Snapshots(ctx)
	if err != nil {
		return err
	}
	s, err := vm.FindSnapshot(list, name)
	if err != nil {
		return err
	}
	return m.change(ctx, what, `$s=@(Get-VMSnapshot -VM $vm | Where-Object { "$($_.Id)" -eq $a.snap })[0]; if (!$s) { throw 'vmkit:notfound' }`+"\n"+body,
		map[string]any{"snap": s.ID})
}

func (m *Machine) RevertSnapshot(ctx context.Context, name string) error {
	return m.onSnapshot(ctx, "revert", name, `Restore-VMSnapshot -VMSnapshot $s -Confirm:$false`)
}

// DeleteSnapshot waits for the merge, which Hyper-V does in the background,
// so that the disk files are final afterwards.
func (m *Machine) DeleteSnapshot(ctx context.Context, name string) error {
	return m.onSnapshot(ctx, "delete a snapshot of", name, `
Remove-VMSnapshot -VMSnapshot $s -Confirm:$false
Start-Sleep -Milliseconds 500
# The second value of the status tells of work on snapshots, such as a merge.
while (@((Find-WMI $a.id).OperationalStatus).Count -gt 1) { Start-Sleep -Milliseconds 300 }`)
}

func (m *Machine) Agent(_ context.Context, kind transport.Kind) (transport.Dialer, error) {
	if _, err := vm.ChooseTransport([]transport.Kind{transport.HVSock}, kind); err != nil {
		return nil, err
	}
	return transport.HVSockDialer{VMID: m.id}, nil
}

// Screenshot reads the screen of a running machine.
func (m *Machine) Screenshot(ctx context.Context) (image.Image, error) {
	out, err := wmi[struct {
		W, H int
		Data string
	}](ctx, m, false, "screenshot of", `
$v=$cs.GetRelated('Msvm_VideoHead') | Where-Object CurrentHorizontalResolution | Select-Object -First 1
$w=1024; $h=768; if ($v) { $w=[int]$v.CurrentHorizontalResolution; $h=[int]$v.CurrentVerticalResolution }
$svc=Get-WmiObject -Namespace root\virtualization\v2 Msvm_VirtualSystemManagementService
$r=$svc.GetVirtualSystemThumbnailImage($cs,$w,$h)
if ($r.ReturnValue -ne 0) { throw "no screen image ($($r.ReturnValue))" }
[pscustomobject]@{ w=$w; h=$h; data=[Convert]::ToBase64String($r.ImageData) }`, nil)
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
	_, err := wmi[any](ctx, m, true, "type into", keyboard+`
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
	_, err = wmi[any](ctx, m, true, "press keys in", keyboard+`
foreach ($c in $a.keys) { $r=$k.PressKey($c); if ($r.ReturnValue -ne 0) { throw "key failed ($($r.ReturnValue))" }; Start-Sleep -Milliseconds 30 }
$rev=@($a.keys); [array]::Reverse($rev); foreach ($c in $rev) { $null=$k.ReleaseKey($c); Start-Sleep -Milliseconds 30 }`, map[string]any{"keys": vk})
	return err
}

// GuestInfo returns what the integration services report, such as OSVersion
// and FullyQualifiedDomainName.
func (m *Machine) GuestInfo(ctx context.Context) (map[string]string, error) {
	items, err := wmi[string](ctx, m, false, "guest information of", `
$c=$cs.GetRelated('Msvm_KvpExchangeComponent') | Select-Object -First 1
if ($c) { $c.GuestIntrinsicExchangeItems }`, nil)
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
