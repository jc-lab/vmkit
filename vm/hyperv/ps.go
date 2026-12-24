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

// Scripts run in PowerShell. Values travel as JSON and are never put into
// script text. There are two ways:
//
//   - WMI scripts (query, screen, keys) share sessions that stay open, so
//     that polling is cheap;
//   - scripts with cmdlets of the Hyper-V module get a new process each. The
//     module caches objects for the life of the process and would show old
//     data, such as no snapshots after one was created.
const loop = `
$ErrorActionPreference='Stop'; $ProgressPreference='SilentlyContinue'; $WarningPreference='SilentlyContinue'
$utf8=New-Object Text.UTF8Encoding $false
$in=New-Object IO.StreamReader ([Console]::OpenStandardInput()),$utf8
$out=New-Object IO.StreamWriter ([Console]::OpenStandardOutput()),$utf8
$out.AutoFlush=$true
function Find-VM($id) { $m=@(Get-VM | Where-Object { "$($_.Id)" -eq $id }); if (!$m) { throw 'vmkit:notfound' }; $m[0] }
function Find-Drive($vm,$id) {
  $d=@(@($vm.HardDrives)+@($vm.DVDDrives) | Where-Object { $_ -and "scsi:$($_.ControllerNumber):$($_.ControllerLocation)" -eq $id })
  if (!$d) { throw 'vmkit:notfound' }; $d[0] }
function Find-WMI($id) { $m=Get-WmiObject -Namespace root\virtualization\v2 Msvm_ComputerSystem -Filter "Name='$($id -replace '[^0-9A-Fa-f-]','')'"; if (!$m) { throw 'vmkit:notfound' }; $m }
function Get-Info($filter) {
  $ns='root\virtualization\v2'; $res=@{}
  foreach ($c in 'Msvm_ProcessorSettingData','Msvm_MemorySettingData') {
    foreach ($o in Get-WmiObject -Namespace $ns $c) { $res["$c/"+(($o.InstanceID -split '\\')[0] -replace '^Microsoft:','')]=$o.VirtualQuantity } }
  $set=@{}; foreach ($o in Get-WmiObject -Namespace $ns Msvm_VirtualSystemSettingData -Filter "VirtualSystemType='Microsoft:Hyper-V:System:Realized'") { $set[$o.VirtualSystemIdentifier]=$o }
  foreach ($o in Get-WmiObject -Namespace $ns Msvm_ComputerSystem) {
    $s=$set[$o.Name]; if (!$s -or ($filter -and $o.Name -ne $filter)) { continue }
    [pscustomobject]@{ id=$o.Name.ToLower(); name=$o.ElementName; state=[int]$o.EnabledState; cpus=[int]$res["Msvm_ProcessorSettingData/$($o.Name)"]
      memory=[int]$res["Msvm_MemorySettingData/$($o.Name)"]; notes=($s.Notes -join "` + "`n" + `"); uptime=[double]$o.OnTimeInMilliseconds/1000; generation=[int]($s.VirtualSystemSubType -replace '.*:','') } }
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
	}
	return errors.New(strings.TrimSpace(s))
}

// query runs a WMI script on an open session and decodes what it returned.
func query[T any](ctx context.Context, h *Host, script string, args any) ([]T, error) {
	return run[T](ctx, h, false, script, args)
}

// module runs a script with cmdlets of the Hyper-V module.
func module[T any](ctx context.Context, h *Host, script string, args any) ([]T, error) {
	return run[T](ctx, h, true, script, args)
}

func run[T any](ctx context.Context, h *Host, fresh bool, script string, args any) ([]T, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s, err := h.take(fresh)
	if err != nil {
		return nil, err
	}
	v, broken, err := s.call(ctx, script, args)
	h.give(s, broken || fresh)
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
