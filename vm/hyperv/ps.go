//go:build windows

package hyperv

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"github.com/jc-lab/vmkit/vm"
)

// Scripts run in PowerShell processes that stay open. They use the WMI classes
// of Hyper-V, which come with its services, and not the PowerShell module: that
// is an optional feature, takes seconds to load, and caches objects for the life
// of the process, so it would show old data. Values travel as JSON and are never
// put into script text.
//
// $set stands for the settings (Msvm_VirtualSystemSettingData) of a machine or
// snapshot, $cs for the machine (Msvm_ComputerSystem). Disks and CDs consist of
// a drive on a controller and a medium in the drive.
const loop = `
$ErrorActionPreference='Stop'; $ProgressPreference='SilentlyContinue'; $WarningPreference='SilentlyContinue'
$utf8=New-Object Text.UTF8Encoding $false
$in=New-Object IO.StreamReader ([Console]::OpenStandardInput()),$utf8
$out=New-Object IO.StreamWriter ([Console]::OpenStandardOutput()),$utf8
$out.AutoFlush=$true
$ns='root\virtualization\v2'
function Get-Obj($class,$filter) { Get-WmiObject -Namespace $ns -Class $class -Filter $filter }
function Get-Svc($class) { $s=Get-Obj $class; if (!$s) { throw 'Hyper-V is not available: it is not enabled, or administrator rights are missing' }; $s }
function Get-IID($path) { if ("$path" -match 'InstanceID="(.*)"$') { $Matches[1] -replace '\\\\','\' } }
function Get-ID($path) { "$(Get-IID $path)".Replace('Microsoft:','').ToLower() }
function Find-VM($id) { $m=Get-Obj Msvm_ComputerSystem "Name='$($id -replace '[^0-9A-Fa-f-]','')'"; if (!$m) { throw 'vmkit:notfound' }; $m }
function Find-Set($id) { $m=Get-Obj Msvm_VirtualSystemSettingData "InstanceID='Microsoft:$($id -replace '[^0-9A-Fa-f-]','')'"; if (!$m) { throw 'vmkit:notfound' }; $m }
function Invoke-Job($o,$method,$p) {
  $i=$o.GetMethodParameters($method); foreach ($k in $p.Keys) { $i.SetPropertyValue($k,$p[$k]) }
  $r=$o.InvokeMethod($method,$i,$null)
  if ($r.ReturnValue -eq 4096) {
    $j=[wmi]$r.Job; while ($j.JobState -lt 7) { Start-Sleep -Milliseconds 50; $j.Get() }
    if ($j.JobState -notin 7,32768) { if ($j.ErrorCode -eq 32775) { throw 'vmkit:state' }; throw $(if ($j.ErrorDescription) { $j.ErrorDescription } else { "$method failed ($($j.ErrorCode))" }) }
  } elseif ($r.ReturnValue -eq 32775) { throw 'vmkit:state' } elseif ($r.ReturnValue) { throw "$method failed ($($r.ReturnValue))" }
  $r }
function Set-Machine($set) { $null=Invoke-Job (Get-Svc Msvm_VirtualSystemManagementService) ModifySystemSettings @{SystemSettings=$set.GetText(1)} }
function Set-Device($o) { $null=Invoke-Job (Get-Svc Msvm_VirtualSystemManagementService) ModifyResourceSettings @{ResourceSettings=[string[]]@($o.GetText(1))} }
function Add-Device($set,$o) { [wmi](Invoke-Job (Get-Svc Msvm_VirtualSystemManagementService) AddResourceSettings @{AffectedConfiguration=$set.__PATH;ResourceSettings=[string[]]@($o.GetText(1))}).ResultingResourceSettings[0] }
function Remove-Device($o) { $null=Invoke-Job (Get-Svc Msvm_VirtualSystemManagementService) RemoveResourceSettings @{ResourceSettings=[string[]]@($o.__PATH)} }
function New-Device($class,$type) { @(Get-Obj $class "ResourceSubType='Microsoft:Hyper-V:$type' AND InstanceID LIKE '%Default'")[0] }
function Get-Controllers($res) {
  $n=0
  foreach ($c in $res | Sort-Object InstanceID) {
    if ($c.ResourceSubType -like '*:Emulated IDE Controller') { [pscustomobject]@{ id="ide:$($c.Address)"; size=2; iid=$c.InstanceID; path=$c.__PATH } }
    if ($c.ResourceSubType -like '*:Synthetic SCSI Controller') { [pscustomobject]@{ id="scsi:$n"; size=64; iid=$c.InstanceID; path=$c.__PATH }; $n++ } } }
function Get-Drives($set) {
  $res=@($set.GetRelated('Msvm_ResourceAllocationSettingData'))
  $ctl=@{}; foreach ($c in Get-Controllers $res) { $ctl[$c.iid]=$c.id }
  $med=@{}; foreach ($m in $set.GetRelated('Msvm_StorageAllocationSettingData')) { $med["$(Get-IID $m.Parent)"]=$m }
  $l=foreach ($d in $res) {
    $k=switch -wildcard ($d.ResourceSubType) { '*:Synthetic Disk Drive' { 'disk' } '*:Physical Disk Drive' { 'disk' } '*:Synthetic DVD Drive' { 'cdrom' } }
    if (!$k) { continue }
    $m=$med[$d.InstanceID]; $p=if ($m) { $m.HostResource } else { $d.HostResource }
    [pscustomobject]@{ id="$($ctl[(Get-IID $d.Parent)]):$($d.AddressOnParent)"; kind=$k; path="$p"; drive=$d; medium=$m } }
  $l | Sort-Object { $_.id -replace ':.*' },{ [int]($_.id -split ':')[1] },{ [int]($_.id -split ':')[2] } }
function Find-Drive($set,$id) { $d=@(Get-Drives $set | Where-Object id -eq $id); if (!$d) { throw 'vmkit:notfound' }; $d[0] }
function Add-Drive($set,$kind,$path) {
  $t=if ($kind -eq 'cdrom') { 'DVD','CD/DVD' } else { 'Disk','Hard' }
  $all=@(Get-Drives $set); $d=$null
  if ($kind -eq 'cdrom') { $d=($all | Where-Object { $_.kind -eq 'cdrom' -and !$_.medium } | Select-Object -First 1).drive }
  $made=!$d
  if (!$d) {
    $ctl=@(Get-Controllers $set.GetRelated('Msvm_ResourceAllocationSettingData') | Sort-Object id -Descending:($kind -eq 'cdrom' -and $set.VirtualSystemSubType -like '*:1'))
    :find foreach ($c in $ctl) { for ($i=0; $i -lt $c.size; $i++) { if ("$($c.id):$i" -notin $all.id) { break find } } }
    if ($i -ge $c.size) { throw 'the controllers have no free place for a drive' }
    $d=New-Device Msvm_ResourceAllocationSettingData "Synthetic $($t[0]) Drive"
    $d.Parent=$c.path; $d.AddressOnParent="$i"; $d=Add-Device $set $d }
  if ($path) {
    $m=New-Device Msvm_StorageAllocationSettingData "Virtual $($t[1]) Disk"
    $m.Parent=$d.__PATH; $m.HostResource=[string[]]@($path)
    try { $null=Add-Device $set $m } catch { $e=$_; if ($made) { try { Remove-Device $d } catch {} }; throw $e } }
  Get-Drives $set | Where-Object { $_.drive.InstanceID -eq $d.InstanceID } | Select-Object id,kind,path }
function Set-BootOrder($id,$ids) {
  $set=Find-Set $id; $first=@(foreach ($i in $ids) { (Find-Drive $set $i).drive.InstanceID+'\B' }) # the boot source of the drive
  $all=@($set.BootSourceOrder)
  $set.BootSourceOrder=[string[]](@(foreach ($i in $first) { $all | Where-Object { (Get-IID $_) -eq $i } })+@($all | Where-Object { (Get-IID $_) -notin $first }))
  Set-Machine $set }
function Get-Info($id) {
  if (!$id) { $null=Get-Svc Msvm_VirtualSystemManagementService }
  $id=$id -replace '[^0-9A-Fa-f-]',''; $like=if ($id) { "InstanceID LIKE 'Microsoft:$id%'" }; $res=@{}; $hb=@{}
  foreach ($c in 'Msvm_ProcessorSettingData','Msvm_MemorySettingData') { foreach ($o in Get-Obj $c $like) { $res["$c/"+(($o.InstanceID -split '\\')[0] -replace '^Microsoft:','')]=$o.VirtualQuantity } }
  foreach ($o in Get-Obj Msvm_HeartbeatComponent $(if ($id) { "SystemName='$id'" })) { $hb[$o.SystemName]=switch ($o.OperationalStatus[0]) { 2 { 'OK' } 12 { 'No Contact' } 13 { 'Lost Communication' } default { "$_" } } }
  $set=@{}; foreach ($o in Get-Obj Msvm_VirtualSystemSettingData ("VirtualSystemType='Microsoft:Hyper-V:System:Realized'"+$(if ($id) { " AND VirtualSystemIdentifier='$id'" }))) { $set[$o.VirtualSystemIdentifier]=$o }
  foreach ($o in Get-Obj Msvm_ComputerSystem $(if ($id) { "Name='$id'" })) {
    $s=$set[$o.Name]; if (!$s) { continue }
    [pscustomobject]@{ id=$o.Name.ToLower(); name=$o.ElementName; state=[int]$o.EnabledState; cpus=[int]$res["Msvm_ProcessorSettingData/$($o.Name)"]
      memory=[int]$res["Msvm_MemorySettingData/$($o.Name)"]; notes=($s.Notes -join "` + "`n" + `"); uptime=[double]$o.OnTimeInMilliseconds/1000; generation=[int]($s.VirtualSystemSubType -replace '.*:','')
      heartbeat="$($hb[$o.Name])"; snapshot=(Get-ID $s.Parent) } }
}
while ($null -ne ($line=$in.ReadLine())) {
  $r=@{}
  try {
    $q=$utf8.GetString([Convert]::FromBase64String($line)) | ConvertFrom-Json
    $r.value=@(& ([scriptblock]::Create($q.script)) $q.args)
  } catch { $r.error="$($_.Exception.Message)"; if (!$r.error) { $r.error='unknown error' } }
  $out.WriteLine('vmkit:'+[Convert]::ToBase64String($utf8.GetBytes((ConvertTo-Json -Compress -Depth 6 $r))))
}`

type session struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

func startSession() (*session, error) {
	u := utf16.Encode([]rune(loop))
	enc := base64.StdEncoding.EncodeToString(unsafe.Slice((*byte)(unsafe.Pointer(&u[0])), 2*len(u)))
	c := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand", enc)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	in, err := c.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := c.Start(); err != nil {
		return nil, fmt.Errorf("PowerShell: %w", err)
	}
	return &session{cmd: c, in: in, out: bufio.NewReader(out)}, nil
}

func (s *session) close() {
	s.in.Close()
	s.cmd.Process.Kill()
	s.cmd.Wait()
}

// call runs one script; broken tells that the session cannot be used again.
func (s *session) call(ctx context.Context, script string, args any) (value json.RawMessage, broken bool, err error) {
	req, err := json.Marshal(map[string]any{"script": "param($a)\n" + script, "args": args})
	if err != nil {
		return nil, false, err
	}
	stop := context.AfterFunc(ctx, func() { s.cmd.Process.Kill() })
	defer func() {
		if !stop() {
			broken = true
		}
	}()
	if _, err := io.WriteString(s.in, base64.StdEncoding.EncodeToString(req)+"\n"); err != nil {
		return nil, true, sessionErr(ctx, err)
	}
	for {
		line, err := s.out.ReadString('\n')
		if err != nil {
			return nil, true, sessionErr(ctx, err)
		}
		b64, ok := strings.CutPrefix(strings.TrimSpace(line), "vmkit:")
		if !ok {
			continue
		}
		b, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, true, err
		}
		var r struct {
			Value json.RawMessage `json:"value"`
			Error string          `json:"error"`
		}
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, true, err
		}
		if r.Error != "" {
			return nil, false, scriptErr(r.Error)
		}
		return r.Value, false, nil
	}
}

func sessionErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("the PowerShell session ended: %w", err)
}

// scriptErr maps the scripts' own errors, which do not depend on the
// language of the system.
func scriptErr(s string) error {
	switch s {
	case "vmkit:notfound":
		return vm.ErrNotFound
	case "vmkit:state":
		return vm.ErrInvalidState
	case "vmkit:unmanaged":
		return vm.ErrUnmanaged
	case "vmkit:unsupported":
		return vm.ErrNotSupported
	}
	return errors.New(strings.TrimSpace(s))
}

// query runs a script and decodes what it returned.
func query[T any](ctx context.Context, h *Host, script string, args any) ([]T, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s, err := h.take()
	if err != nil {
		return nil, err
	}
	v, broken, err := s.call(ctx, script, args)
	h.give(s, broken)
	if err != nil {
		return nil, err
	}
	var out []T
	if len(v) > 0 {
		if err := json.Unmarshal(v, &out); err != nil {
			return nil, fmt.Errorf("unexpected result %.200s: %w", v, err)
		}
	}
	return out, nil
}
