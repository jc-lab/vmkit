// Package deploy installs Windows on a machine. It does not run Windows
// Setup: it starts Windows PE in the machine and uses PE's diskpart, dism and
// bcdboot, so it works the same way with every hypervisor.
package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jc-lab/vmkit/agent"
	"github.com/jc-lab/vmkit/iso"
	"github.com/jc-lab/vmkit/transport"
	"github.com/jc-lab/vmkit/vm"
	"github.com/jc-lab/vmkit/wim"
	"github.com/jc-lab/vmkit/winpe"
)

// Options describe an installation.
type Options struct {
	// PE is an ISO of package winpe.
	PE string
	// WindowsISO has the Windows to install.
	WindowsISO string
	// Image is an index in the ISO, or Edition an edition ID such as
	// "Professional". Without them the first image is installed.
	Image   int
	Edition string
	// Disk is the number of the disk in PE. EVERYTHING ON IT IS ERASED.
	Disk int

	// Agent is vmkit-agent.exe, which runs as a service in the new Windows.
	Agent string
	// Transport is the channel to use; empty means the machine's default.
	Transport transport.Kind
	// VirtioISO and Drivers supply drivers. The virtio channels need them.
	VirtioISO string
	// DriverNames are taken from VirtioISO; nil means the default ones
	// which it has.
	DriverNames []string
	Drivers     []string // directories with .inf files

	Answers
	// Unattend replaces the answer file made from Answers.
	Unattend []byte
	// Files are copied: path in the guest, such as C:\Tools → host path.
	Files map[string]string

	// NoStart ends after the files are applied, before the first start.
	NoStart bool
	// Progress receives messages; nil discards them.
	Progress func(string)
}

func (o *Options) say(format string, args ...any) {
	if o.Progress != nil {
		o.Progress(fmt.Sprintf(format, args...))
	}
}

// Images lists the Windows images of an installation ISO.
func Images(isoPath string) ([]wim.ImageInfo, error) {
	m, err := iso.Open(isoPath)
	if err != nil {
		return nil, err
	}
	defer m.Close()
	for _, n := range []string{"install.wim", "install.esd", "install.swm"} {
		f, err := m.OpenFile("sources/" + n)
		if err != nil {
			continue
		}
		w, err := wim.New(f)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", n, err)
		}
		return w.Images()
	}
	return nil, fmt.Errorf("%s has no Windows installation image", isoPath)
}

func (o *Options) choose() (wim.ImageInfo, error) {
	list, err := Images(o.WindowsISO)
	if err != nil {
		return wim.ImageInfo{}, err
	}
	var have []string
	for _, i := range list {
		if o.Image == i.Index || o.Image == 0 && (o.Edition == "" || strings.EqualFold(o.Edition, i.Edition)) {
			return i, nil
		}
		have = append(have, fmt.Sprintf("%d=%s", i.Index, i.Edition))
	}
	return wim.ImageInfo{}, fmt.Errorf("the ISO does not have this image; it has %s", strings.Join(have, ", "))
}

// Install installs Windows on a machine that is off and, unless NoStart is
// set, waits until the new Windows has finished its setup.
func Install(ctx context.Context, m vm.Machine, o Options) error {
	img, err := o.choose()
	if err != nil {
		return err
	}
	if o.Agent == "" {
		return errors.New("the agent's path is missing")
	}
	d, err := m.Agent(ctx, o.Transport)
	if err != nil {
		return err
	}
	virtio := d.Kind() != transport.HVSock
	if virtio && o.VirtioISO == "" && len(o.Drivers) == 0 {
		return fmt.Errorf("the %s channel needs drivers in Windows: give the virtio-win ISO", d.Kind())
	}
	unattend := o.Unattend
	if unattend == nil {
		if o.Locale == "" {
			o.Locale = img.Language
		}
		if unattend, err = o.Answers.XML(img.ArchName()); err != nil {
			return err
		}
	}
	var drivers []winpe.DriverFile
	if o.VirtioISO != "" {
		if drivers, err = winpe.VirtioDrivers(o.VirtioISO, img.ArchName(), img.Build, o.DriverNames); err != nil {
			return err
		}
		if n := winpe.MissingDriver(d.Kind(), drivers); n != "" && len(o.Drivers) == 0 {
			return fmt.Errorf("the %s channel needs the driver %s, which %s does not have: use a newer virtio-win ISO or another channel", d.Kind(), n, o.VirtioISO)
		}
	}

	o.say("starting Windows PE")
	pe, err := winpe.Boot(ctx, m, d.Kind(), o.PE, vm.DriveSpec{Kind: vm.CDROM, Path: o.WindowsISO})
	if err != nil {
		return err
	}
	err = o.apply(ctx, pe, img, drivers, unattend, d.Kind())
	if err != nil {
		err = fmt.Errorf("in Windows PE: %w", err)
	}
	if err := errors.Join(err, pe.End(context.WithoutCancel(ctx))); err != nil {
		return err
	}
	if o.NoStart {
		return nil
	}
	o.say("starting Windows")
	if err := m.Start(ctx); err != nil {
		return err
	}
	cond := agent.Installed
	if o.AutoLogon && o.Unattend == nil {
		cond = agent.Desktop
	}
	c, err := agent.WaitFor(ctx, d, cond)
	if err != nil {
		return fmt.Errorf("the first start of Windows: %w", err)
	}
	defer c.Close()
	// The answer file has the password.
	if err := c.Remove(ctx, `C:\Windows\Panther\unattend.xml`, false); err != nil && !errors.Is(err, agent.ErrNotExist) {
		return err
	}
	i := c.Initial()
	o.say("%s %d.%d is ready", i.Edition, i.Build, i.Revision)
	return nil
}

// Drive letters in PE.
const (
	espDrive, winDrive, reDrive = `S:\`, `W:\`, `R:\`
	peWork                      = `X:\vmkit\deploy\`
)

func diskpart(disk int) string {
	return strings.ReplaceAll(fmt.Sprintf(`select disk %d
clean
convert gpt noerr
create partition efi size=260
format quick fs=fat32 label=System
assign letter=S
create partition msr size=16
create partition primary
shrink minimum=1024
format quick fs=ntfs label=Windows
assign letter=W
create partition primary
format quick fs=ntfs label=Recovery
assign letter=R
set id=de94bba4-06d1-4d40-a16a-bfd50179d6ac
gpt attributes=0x8000000000000001
`, disk), "\n", "\r\n")
}

func (o *Options) apply(ctx context.Context, pe *winpe.Session, img wim.ImageInfo, drivers []winpe.DriverFile, unattend []byte, kind transport.Kind) error {
	run := func(args ...string) error {
		out, err := pe.Output(ctx, agent.ExecRequest{Args: args})
		if err != nil {
			return fmt.Errorf("%s: %w%s", args[0], err, dismLog(ctx, pe, args[0], out))
		}
		return nil
	}
	media, err := findMedia(ctx, pe)
	if err != nil {
		return err
	}
	o.say("partitioning disk %d", o.Disk)
	if err := pe.PutBytes(ctx, []byte(diskpart(o.Disk)), peWork+"disk.txt"); err != nil {
		return err
	}
	if err := run("diskpart.exe", "/s", peWork+"disk.txt"); err != nil {
		return err
	}

	o.say("applying image %d (%s %d.%d)", img.Index, img.Edition, img.Build, img.Revision)
	args := []string{"dism.exe", "/English", "/Apply-Image", "/ImageFile:" + media, "/Index:" + strconv.Itoa(img.Index), "/ApplyDir:" + winDrive}
	if strings.HasSuffix(media, ".swm") {
		args = append(args, "/SWMFile:"+strings.TrimSuffix(media, ".swm")+"*.swm")
	}
	var log strings.Builder
	p := &percent{say: func(n int) { o.say("applying the image: %d%%", n) }}
	code, err := pe.Exec(ctx, agent.ExecRequest{Args: args}, agent.IO{Stdout: io.MultiWriter(&log, p), Stderr: &log})
	if err == nil && code != 0 {
		err = &agent.ExitError{Code: code, Output: log.String()}
	}
	if err != nil {
		return fmt.Errorf("apply the image: %w", err)
	}

	o.say("installing the boot files")
	if err := run("bcdboot.exe", winDrive+"Windows", "/s", "S:", "/f", "UEFI"); err != nil {
		return err
	}
	if err := recovery(ctx, pe, run); err != nil {
		return err
	}

	if len(drivers) > 0 || len(o.Drivers) > 0 {
		o.say("adding drivers")
		for _, f := range drivers {
			if err := pe.PutBytes(ctx, f.Data, winDrive+`vmkit-drivers\virtio\`+strings.ReplaceAll(f.Name, "/", `\`)); err != nil {
				return err
			}
		}
		for i, dir := range o.Drivers {
			if err := pe.Upload(ctx, dir, fmt.Sprintf(`%svmkit-drivers\%d`, winDrive, i)); err != nil {
				return err
			}
		}
		if err := pe.Mkdir(ctx, winDrive+"vmkit-scratch"); err != nil {
			return err
		}
		if err := run("dism.exe", "/English", "/Image:"+winDrive, "/Add-Driver", "/Driver:"+winDrive+"vmkit-drivers", "/Recurse", "/ScratchDir:"+winDrive+"vmkit-scratch"); err != nil {
			return err
		}
		for _, d := range []string{"vmkit-drivers", "vmkit-scratch"} {
			if err := pe.Remove(ctx, winDrive+d, true); err != nil {
				return err
			}
		}
	}

	o.say("installing the agent")
	if err := InstallAgent(ctx, pe.Client, winDrive, o.Agent, []transport.Kind{kind}); err != nil {
		return err
	}
	if err := pe.PutBytes(ctx, unattend, winDrive+`Windows\Panther\unattend.xml`); err != nil {
		return err
	}
	for _, name := range sortedKeys(o.Files) {
		guest := strings.ReplaceAll(name, "/", `\`)
		if len(guest) < 4 || !strings.EqualFold(guest[:3], `C:\`) {
			return fmt.Errorf("%s: a path on C: is needed", name)
		}
		if err := pe.Upload(ctx, o.Files[name], winDrive+guest[3:]); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

func sortedKeys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func dismLog(ctx context.Context, pe *winpe.Session, program, _ string) string {
	if program != "dism.exe" {
		return ""
	}
	b, err := pe.GetBytes(ctx, `X:\Windows\Logs\DISM\dism.log`)
	if err != nil {
		return ""
	}
	var errs []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, ", Error ") {
			errs = append(errs, strings.TrimSpace(l))
		}
	}
	if len(errs) > 10 {
		errs = errs[len(errs)-10:]
	}
	return "\ndism.log:\n" + strings.Join(errs, "\n")
}

// findMedia finds the installation image on the drives of PE.
func findMedia(ctx context.Context, pe *winpe.Session) (string, error) {
	for range 20 { // drives appear a moment after PE is ready
		for l := 'C'; l <= 'Z'; l++ {
			if l == 'X' {
				continue
			}
			for _, n := range []string{"install.wim", "install.esd", "install.swm"} {
				p := fmt.Sprintf(`%c:\sources\%s`, l, n)
				if _, err := pe.Stat(ctx, p); err == nil {
					return p, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return "", errors.New("Windows PE does not see the installation ISO")
}

// recovery moves Windows' recovery environment to its own partition.
func recovery(ctx context.Context, pe *winpe.Session, run func(...string) error) error {
	const src, dir = winDrive + `Windows\System32\Recovery\Winre.wim`, reDrive + `Recovery\WindowsRE`
	if _, err := pe.Stat(ctx, src); errors.Is(err, agent.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := pe.Mkdir(ctx, dir); err != nil {
		return err
	}
	// The file is hidden, which copy does not see.
	if err := run("xcopy.exe", src, dir+`\`, "/h", "/k", "/y"); err != nil {
		return err
	}
	return run(winDrive+`Windows\System32\ReAgentc.exe`, "/setreimage", "/path", dir, "/target", winDrive+"Windows")
}

// InstallAgent installs the agent's service into a Windows that does not
// run. pe is a client in Windows PE, root the drive of Windows there, such as
// W:\, and exe the host's vmkit-agent.exe.
func InstallAgent(ctx context.Context, pe *agent.Client, root, exe string, kinds []transport.Kind) (err error) {
	if err := pe.Upload(ctx, exe, root+`Program Files\vmkit\vmkit-agent.exe`); err != nil {
		return err
	}
	run := func(args ...string) error {
		_, err := pe.Output(ctx, agent.ExecRequest{Args: append([]string{"reg.exe"}, args...)})
		if err != nil {
			return fmt.Errorf("registry (%s): %w", args[0], err)
		}
		return nil
	}
	const hive = `HKLM\vmkit-system`
	if err := run("load", hive, root+`Windows\System32\config\SYSTEM`); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, run("unload", hive)) }()
	out, err := pe.Output(ctx, agent.ExecRequest{Args: []string{"reg.exe", "query", hive + `\Select`, "/v", "Default"}})
	if err != nil {
		return err
	}
	set := regexp.MustCompile(`0x([0-9a-fA-F]+)`).FindStringSubmatch(out)
	if set == nil {
		return fmt.Errorf("the registry has no default control set: %s", out)
	}
	n, err := strconv.ParseUint(set[1], 16, 16)
	if err != nil {
		return err
	}
	cmd := `"%ProgramFiles%\vmkit\vmkit-agent.exe" service`
	if len(kinds) > 0 {
		var s []string
		for _, k := range kinds {
			s = append(s, string(k))
		}
		cmd += " -transport " + strings.Join(s, ",")
	}
	key := fmt.Sprintf(`%s\ControlSet%03d\Services\vmkit-agent`, hive, n)
	for _, v := range [][3]string{
		{"Type", "REG_DWORD", "16"}, {"Start", "REG_DWORD", "2"}, {"ErrorControl", "REG_DWORD", "1"},
		{"ImagePath", "REG_EXPAND_SZ", cmd}, {"ObjectName", "REG_SZ", "LocalSystem"}, {"DisplayName", "REG_SZ", "vmkit agent"},
	} {
		if err := run("add", key, "/v", v[0], "/t", v[1], "/d", v[2], "/f"); err != nil {
			return err
		}
	}
	return nil
}

// UpdateAgent replaces the agent of a running Windows through the agent
// itself, and waits until the new one answers.
func UpdateAgent(ctx context.Context, d transport.Dialer, exe string) error {
	want, err := os.ReadFile(exe)
	if err != nil {
		return err
	}
	c, err := agent.Wait(ctx, d)
	if err != nil {
		return err
	}
	if i := c.Initial(); i.OS != "windows" || i.WinPE {
		c.Close()
		return errors.New("the agent can be updated only in an installed Windows")
	}
	const tmp = `C:\Windows\Temp\vmkit-agent-new.exe`
	if err = c.PutBytes(ctx, want, tmp); err == nil {
		// The connection ends when the old service stops; the installer
		// goes on.
		_, err = c.Output(ctx, agent.ExecRequest{Args: []string{tmp, "install"}})
	}
	c.Close()
	var failed *agent.ExitError
	if errors.As(err, &failed) || ctx.Err() != nil {
		return err
	}
	for {
		if c, err = agent.Wait(ctx, d); err != nil {
			return fmt.Errorf("after the update: %w", err)
		}
		got, err := c.GetBytes(ctx, `C:\Program Files\vmkit\vmkit-agent.exe`)
		if err == nil && bytes.Equal(got, want) {
			c.Remove(ctx, tmp, false) // still running for a moment, perhaps
			return c.Close()
		}
		c.Close()
		select {
		case <-ctx.Done():
			return fmt.Errorf("the agent was not replaced: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// percent finds dism's progress in its output.
type percent struct {
	say  func(int)
	last int
	tail string
}

var percentRE = regexp.MustCompile(`(\d{1,3})\.\d%`)

func (p *percent) Write(b []byte) (int, error) {
	s := p.tail + string(b)
	if all := percentRE.FindAllStringSubmatch(s, -1); all != nil {
		if n, _ := strconv.Atoi(all[len(all)-1][1]); n >= p.last+10 {
			p.last = n - n%10
			p.say(p.last)
		}
	}
	p.tail = s[max(0, len(s)-8):]
	return len(b), nil
}
