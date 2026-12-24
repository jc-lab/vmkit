package agent

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	kernel32         = windows.NewLazySystemDLL("kernel32.dll")
	procGetOEMCP     = kernel32.NewProc("GetOEMCP")
	procGetTickCount = kernel32.NewProc("GetTickCount64")
)

type guestCmd struct {
	*exec.Cmd
	token windows.Token
	job   windows.Handle
}

func (c *guestCmd) release() {
	if c.job != 0 {
		windows.CloseHandle(c.job)
	}
	if c.token != 0 {
		c.token.Close()
	}
}

// start runs the command in a job, so that stopping it stops its children.
func (c *guestCmd) start() error {
	if job, err := windows.CreateJobObject(nil, nil); err == nil {
		c.job = job
		c.Cancel = func() error { return windows.TerminateJobObject(job, 1) }
	}
	if err := c.Start(); err != nil {
		return err
	}
	if c.job != 0 {
		h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(c.Process.Pid))
		if err == nil {
			err = windows.AssignProcessToJobObject(c.job, h)
			windows.CloseHandle(h)
		}
		if err != nil {
			c.Cancel = c.Process.Kill
		}
	}
	return nil
}

func command(ctx context.Context, r *ExecRequest) (*guestCmd, error) {
	attr := &syscall.SysProcAttr{HideWindow: true}
	var c *exec.Cmd
	switch r.Shell {
	case ShellNone:
		if len(r.Args) == 0 {
			return nil, errors.New("empty command")
		}
		c = exec.CommandContext(ctx, r.Args[0], r.Args[1:]...)
	case ShellCmd:
		// cmd.exe does not parse arguments like other programs: it gets the
		// line as it is.
		c = exec.CommandContext(ctx, filepath.Join(sysDir(), "cmd.exe"))
		attr.CmdLine = `cmd.exe /d /s /c "` + r.Line + `"`
	case ShellPowerShell:
		script := "$ProgressPreference='SilentlyContinue';[Console]::OutputEncoding=[Text.UTF8Encoding]::new($false);$OutputEncoding=[Console]::OutputEncoding\n" + r.Line
		ps := filepath.Join(sysDir(), `WindowsPowerShell\v1.0\powershell.exe`)
		if _, err := os.Stat(ps); err != nil {
			return nil, errors.New("PowerShell is not available in this guest")
		}
		u := utf16.Encode([]rune(script))
		b := unsafe.Slice((*byte)(unsafe.Pointer(&u[0])), 2*len(u))
		if len(b) > 22000 { // the encoded command must fit a command line
			return powershellFile(ctx, r, ps, script, attr)
		}
		c = exec.CommandContext(ctx, ps, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
			"-OutputFormat", "Text", "-EncodedCommand", base64.StdEncoding.EncodeToString(b))
	default:
		return nil, fmt.Errorf("unknown shell %q", r.Shell)
	}
	return finish(c, r, attr)
}

func powershellFile(ctx context.Context, r *ExecRequest, ps, script string, attr *syscall.SysProcAttr) (*guestCmd, error) {
	f, err := os.CreateTemp("", "vmkit-*.ps1")
	if err != nil {
		return nil, err
	}
	f.WriteString("\ufeff" + script)
	f.Close()
	c := exec.CommandContext(ctx, ps, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", f.Name())
	g, err := finish(c, r, attr)
	if err != nil {
		os.Remove(f.Name())
		return nil, err
	}
	context.AfterFunc(ctx, func() { os.Remove(f.Name()) })
	return g, nil
}

func finish(c *exec.Cmd, r *ExecRequest, attr *syscall.SysProcAttr) (*guestCmd, error) {
	g := &guestCmd{Cmd: c}
	env := os.Environ()
	if r.AsUser {
		var t windows.Token
		if err := windows.WTSQueryUserToken(windows.WTSGetActiveConsoleSessionId(), &t); err != nil {
			return nil, fmt.Errorf("no user is signed in at the console (or the agent is not a service): %w", err)
		}
		g.token = t
		attr.Token = syscall.Token(t)
		if e, err := t.Environ(false); err == nil {
			env = e
		}
	}
	c.SysProcAttr = attr
	c.Dir = r.Dir
	c.Env = append(env, r.Env...)
	return g, nil
}

func sysDir() string {
	d, err := windows.GetSystemDirectory()
	if err != nil {
		return `C:\Windows\System32`
	}
	return d
}

func oemToUTF8(b []byte) []byte {
	cp, _, _ := procGetOEMCP.Call()
	n, err := windows.MultiByteToWideChar(uint32(cp), 0, &b[0], int32(len(b)), nil, 0)
	if err != nil || n <= 0 {
		return b
	}
	w := make([]uint16, n)
	if _, err := windows.MultiByteToWideChar(uint32(cp), 0, &b[0], int32(len(b)), &w[0], n); err != nil {
		return b
	}
	return []byte(string(utf16.Decode(w)))
}

// InWinPE reports whether this is Windows PE.
func InWinPE() bool {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\MiniNT`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	k.Close()
	return true
}

func guestInfo() Info {
	i := Info{WinPE: InWinPE()}
	v := windows.RtlGetVersion()
	i.Build = int(v.BuildNumber)
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE); err == nil {
		i.Product, _, _ = k.GetStringValue("ProductName")
		i.Edition, _, _ = k.GetStringValue("EditionID")
		if u, _, err := k.GetIntegerValue("UBR"); err == nil {
			i.Revision = int(u)
		}
		k.Close()
		if i.Build >= 22000 { // the registry of Windows 11 says Windows 10
			i.Product = strings.Replace(i.Product, "Windows 10", "Windows 11", 1)
		}
	}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\Setup`, registry.QUERY_VALUE); err == nil {
		for _, n := range []string{"SystemSetupInProgress", "OOBEInProgress"} {
			if u, _, err := k.GetIntegerValue(n); err == nil && u != 0 && !i.WinPE {
				i.SetupPhase = true
			}
		}
		k.Close()
	}
	ms, _, _ := procGetTickCount.Call()
	i.BootTime = time.Now().Add(-time.Duration(ms) * time.Millisecond).Truncate(time.Second)
	if !i.WinPE {
		i.ConsoleUser, i.DesktopReady = consoleUser()
		// The first start's pages run as this user after setup says it is
		// done.
		if strings.HasSuffix(strings.ToLower(i.ConsoleUser), `\defaultuser0`) {
			i.SetupPhase, i.DesktopReady = true, false
		}
	}
	return i
}

func consoleUser() (string, bool) {
	sess := windows.WTSGetActiveConsoleSessionId()
	user := wtsString(sess, 5) // WTSUserName
	if user == "" {
		return "", false
	}
	if d := wtsString(sess, 7); d != "" { // WTSDomainName
		user = d + `\` + user
	}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return user, false
	}
	defer windows.CloseHandle(snap)
	shell, welcome := false, false
	pe := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
		var ps uint32
		if windows.ProcessIdToSessionId(pe.ProcessID, &ps) != nil || ps != sess {
			continue
		}
		switch strings.ToLower(windows.UTF16ToString(pe.ExeFile[:])) {
		case "explorer.exe":
			shell = true
		case "firstlogonanim.exe": // covers the screen at the first sign-in
			welcome = true
		}
	}
	return user, shell && !welcome
}

var procWTSQuery = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSQuerySessionInformationW")

func wtsString(sess uint32, class uintptr) string {
	if procWTSQuery.Find() != nil {
		return ""
	}
	var p *uint16
	var n uint32
	if r, _, _ := procWTSQuery.Call(0, uintptr(sess), class, uintptr(unsafe.Pointer(&p)), uintptr(unsafe.Pointer(&n))); r == 0 || p == nil {
		return ""
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(p)))
	return windows.UTF16PtrToString(p)
}

func power(reboot, force bool) error {
	if InWinPE() {
		arg := "Shutdown"
		if reboot {
			arg = "Reboot"
		}
		return exec.Command(filepath.Join(sysDir(), "wpeutil.exe"), arg).Start()
	}
	args := []string{"/s", "/t", "1"}
	if reboot {
		args[0] = "/r"
	}
	if force {
		args = append(args, "/f")
	}
	out, err := exec.Command(filepath.Join(sysDir(), "shutdown.exe"), args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("shutdown: %w: %s", err, strings.TrimSpace(string(oemToUTF8(append(out, ' ')))))
	}
	return nil
}
