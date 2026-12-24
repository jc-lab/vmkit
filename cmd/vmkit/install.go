package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jc-lab/vmkit/agent"
	"github.com/jc-lab/vmkit/deploy"
	"github.com/jc-lab/vmkit/transport"
	"github.com/jc-lab/vmkit/vm"
	"github.com/jc-lab/vmkit/winpe"
)

// peFlags are the sources of Windows PE.
type peFlags struct {
	iso string // a finished PE ISO
	o   winpe.Options
}

func (a *app) addPEFlags(c *cobra.Command, p *peFlags, ready bool) {
	f := c.Flags()
	if ready {
		f.StringVar(&p.iso, "pe", "", "PE ISO made by \"pe build\"; without it one is built and kept in the cache")
	}
	f.StringVar(&p.o.BootWIM, "boot-wim", "", "Windows PE to use instead of the one in the Windows ISO")
	f.IntVar(&p.o.Image, "boot-image", 0, "image index in the boot.wim (default: the bootable one)")
	f.StringVar(&p.o.Agent, "agent", "", "vmkit-agent.exe for the guest (default: next to vmkit)")
	f.StringVar(&p.o.VirtioISO, "virtio-iso", "", "virtio-win ISO with drivers for QEMU")
	f.StringArrayVar(&p.o.Drivers, "pe-drivers", nil, "directory of drivers for PE (repeatable)")
}

// fill completes the options from the configuration.
func (a *app) fillPE(p *peFlags, windowsISO string) error {
	first := func(v *string, others ...string) {
		for _, o := range others {
			if *v == "" {
				*v = o
			}
		}
	}
	p.o.Warn = func(s string) { fmt.Fprintln(os.Stderr, "warning:", s) }
	first(&p.o.WindowsISO, windowsISO, a.cfg.WindowsISO)
	first(&p.o.BootWIM, a.cfg.BootWIM)
	first(&p.o.VirtioISO, a.cfg.VirtioISO)
	first(&p.o.Agent, a.cfg.Agent)
	if p.o.Agent == "" {
		self, err := os.Executable()
		if err != nil {
			return err
		}
		p.o.Agent = filepath.Join(filepath.Dir(self), "vmkit-agent.exe")
	}
	if !fileExists(p.o.Agent) {
		return fmt.Errorf("%s was not found; build it with GOOS=windows go build ./cmd/vmkit-agent, or give --agent", p.o.Agent)
	}
	return nil
}

// buildPE returns a PE ISO, building it when its sources changed.
func (a *app) buildPE(p *peFlags) (string, error) {
	if p.iso != "" {
		return filepath.Abs(p.iso)
	}
	if p.o.WindowsISO == "" {
		return "", errors.New("give a Windows ISO (--iso) or a PE ISO (--pe)")
	}
	h := sha256.New()
	add := func(path string) error {
		if path == "" {
			fmt.Fprint(h, "-\n")
			return nil
		}
		path, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		return filepath.Walk(path, func(p string, i os.FileInfo, err error) error {
			if err == nil {
				fmt.Fprintf(h, "%s %d %d\n", p, i.Size(), i.ModTime().UnixNano())
			}
			return err
		})
	}
	fmt.Fprintln(h, p.o.Image)
	for _, f := range append([]string{p.o.WindowsISO, p.o.BootWIM, p.o.Agent, p.o.VirtioISO}, p.o.Drivers...) {
		if err := add(f); err != nil {
			return "", err
		}
	}
	dir, err := os.UserCacheDir()
	if err == nil {
		dir = filepath.Join(dir, "vmkit")
	} else if dir = a.cfg.StorageDir; dir == "" { // services may have no home
		return "", err
	} else {
		dir = filepath.Join(dir, ".cache")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, fmt.Sprintf("pe-%x.iso", h.Sum(nil)[:8]))
	if fileExists(dst) {
		return dst, nil
	}
	fmt.Fprintln(os.Stderr, "building", dst)
	tmp := fmt.Sprintf("%s.%d.tmp", dst, os.Getpid())
	p.o.TempDir = dir
	if err := winpe.Build(p.o, tmp); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return dst, os.Rename(tmp, dst)
}

func samePath(a, b string) bool {
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

func (a *app) peCommand() *cobra.Command {
	c := &cobra.Command{Use: "pe", Short: "Build Windows PE and start machines in it"}

	var b peFlags
	build := &cobra.Command{Use: "build <out.iso>", Short: "Build a PE ISO with the agent", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, v []string) error {
		if err := a.fillPE(&b, ""); err != nil {
			return err
		}
		if b.o.WindowsISO == "" {
			return errors.New("give a Windows ISO (--iso); it has the boot files")
		}
		return winpe.Build(b.o, v[0])
	}}
	a.addPEFlags(build, &b, false)
	build.Flags().StringVar(&b.o.WindowsISO, "iso", "", "Windows installation ISO")

	var s peFlags
	var cds []string
	limit := 5 * time.Minute
	start := a.on("start <vm>", "Start a machine in PE and wait until PE is ready", func(ctx context.Context, m vm.Machine, _ []string) error {
		if err := a.fillPE(&s, ""); err != nil && s.iso == "" {
			return err
		}
		iso, err := a.buildPE(&s)
		if err != nil {
			return err
		}
		var extra []vm.DriveSpec
		for _, p := range cds {
			extra = append(extra, vm.DriveSpec{Kind: vm.CDROM, Path: p})
		}
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		pe, err := winpe.Boot(ctx, m, transport.Kind(a.transport), iso, extra...)
		if err != nil {
			return err
		}
		pe.Close()
		return a.print(map[string]string{"pe": iso}, func(w io.Writer) { row(w, iso) })
	}, 0)
	a.addPEFlags(start, &s, true)
	start.Flags().StringVar(&s.o.WindowsISO, "iso", "", "Windows installation ISO to build PE from")
	start.Flags().StringArrayVar(&cds, "cd", nil, "ISO to insert too (repeatable)")
	start.Flags().DurationVar(&limit, "for", limit, "give up after this time")

	var isos []string
	stop := a.on("stop <vm>", "Shut PE down and eject the ISOs, so that the machine boots from its disk", func(ctx context.Context, m vm.Machine, _ []string) error {
		i, err := m.Info(ctx)
		if err != nil {
			return err
		}
		if i.State != vm.Off {
			cl, err := a.connect(ctx, m.Name(), agentWait)
			if err != nil {
				return err
			}
			if !cl.Initial().WinPE {
				cl.Close()
				return errors.New("the machine does not run Windows PE")
			}
			err = cl.Shutdown(ctx, false, false)
			cl.Close()
			if err != nil {
				return err
			}
			if err := vm.WaitState(ctx, m, vm.Off); err != nil {
				return err
			}
		}
		if len(isos) == 0 {
			return winpe.Eject(ctx, m, "", func(string, string) bool { return true })
		}
		for _, p := range isos {
			if err := winpe.Eject(ctx, m, p, samePath); err != nil {
				return err
			}
		}
		return nil
	}, 0)
	stop.Flags().StringArrayVar(&isos, "cd", nil, "eject only this ISO (repeatable; default: all)")
	c.AddCommand(build, start, stop)
	return c
}

func (a *app) installCommand() *cobra.Command {
	var p peFlags
	var o deploy.Options
	var unattend string
	var files []string
	limit := time.Hour
	c := &cobra.Command{Use: "install <vm>", Short: "Install Windows on a machine; ERASES its disk",
		Long: `Install Windows from an ISO, with the agent in it. The machine must be off and
have a disk, which is erased. The work is done by Windows PE in the machine.

  vmkit create w11 --disk 64G --tpm --network Default
  vmkit install w11 --iso Win11.iso --edition Professional --user me --password pw --auto-logon`,
		Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, v []string) error {
			ctx, cancel := context.WithTimeout(c.Context(), limit)
			defer cancel()
			if err := a.fillPE(&p, o.WindowsISO); err != nil {
				return err
			}
			if o.WindowsISO == "" {
				o.WindowsISO = p.o.WindowsISO
			}
			if o.WindowsISO == "" {
				return errors.New("give a Windows ISO (--iso)")
			}
			if unattend != "" {
				b, err := os.ReadFile(unattend)
				if err != nil {
					return err
				}
				o.Unattend = b
			}
			for _, f := range files {
				local, guest, ok := strings.Cut(f, "=")
				if !ok {
					return fmt.Errorf("--file %s: use local=guest", f)
				}
				if o.Files == nil {
					o.Files = map[string]string{}
				}
				o.Files[guest] = local
			}
			m, err := a.machine(ctx, v[0])
			if err != nil {
				return err
			}
			if o.PE, err = a.buildPE(&p); err != nil {
				return err
			}
			o.Agent, o.Transport = p.o.Agent, transport.Kind(a.transport)
			if o.VirtioISO = p.o.VirtioISO; a.host.Driver() == "hyperv" {
				o.VirtioISO = "" // nothing in the machine needs these drivers
			}
			start := time.Now()
			o.Progress = func(s string) { fmt.Fprintf(os.Stderr, "%6s  %s\n", time.Since(start).Round(time.Second), s) }
			return deploy.Install(ctx, m, o)
		}}
	a.addPEFlags(c, &p, true)
	f := c.Flags()
	f.StringVar(&o.WindowsISO, "iso", "", "Windows installation ISO")
	f.IntVar(&o.Image, "image", 0, "image index (see \"images\")")
	f.StringVar(&o.Edition, "edition", "", "edition ID such as Professional (see \"images\")")
	f.IntVar(&o.Disk, "disk", 0, "number of the disk in PE; it is erased")
	f.StringVar(&o.ComputerName, "computer-name", "", "computer name")
	f.StringVar(&o.User, "user", "user", "local administrator to create")
	f.StringVar(&o.Password, "password", "", "password of the user")
	f.BoolVar(&o.AutoLogon, "auto-logon", false, "sign the user in at every start")
	f.StringVar(&o.Locale, "locale", "", "language and region such as ko-KR (default: the image's)")
	f.StringVar(&o.TimeZone, "time-zone", "", "such as \"Korea Standard Time\"")
	f.StringVar(&o.ProductKey, "product-key", "", "product key")
	f.StringVar(&unattend, "unattend", "", "answer file to use instead of these settings")
	f.StringArrayVar(&o.Drivers, "drivers", nil, "directory of drivers for Windows (repeatable)")
	f.StringArrayVar(&files, "file", nil, "copy into Windows: local=C:\\path (repeatable)")
	f.BoolVar(&o.NoStart, "no-start", false, "end before the first start")
	f.DurationVar(&limit, "for", limit, "give up after this time")
	return c
}

func (a *app) imagesCommand() *cobra.Command {
	return &cobra.Command{Use: "images <windows.iso>", Short: "List the Windows editions in an ISO", Args: cobra.ExactArgs(1), RunE: func(_ *cobra.Command, v []string) error {
		l, err := deploy.Images(v[0])
		if err != nil {
			return err
		}
		return a.print(l, func(w io.Writer) {
			row(w, "INDEX", "EDITION", "BUILD", "ARCH", "LANGUAGE", "NAME")
			for _, i := range l {
				row(w, i.Index, i.Edition, fmt.Sprintf("%d.%d", i.Build, i.Revision), i.ArchName(), i.Language, i.Name)
			}
		})
	}}
}

// agentCommand installs the agent into a Windows on a machine's disk.
func (a *app) agentCommand() *cobra.Command {
	c := &cobra.Command{Use: "agent", Short: "Install the agent into an existing Windows"}
	var p peFlags
	install := a.on("install <vm>", "Install the agent through PE into a machine that is off", func(ctx context.Context, m vm.Machine, _ []string) error {
		if err := a.fillPE(&p, ""); err != nil {
			return err
		}
		iso, err := a.buildPE(&p)
		if err != nil {
			return err
		}
		pe, err := winpe.Boot(ctx, m, transport.Kind(a.transport), iso)
		if err != nil {
			return err
		}
		root, err := findWindows(ctx, pe.Client)
		if err == nil {
			err = deploy.InstallAgent(ctx, pe.Client, root, p.o.Agent, nil)
		}
		return errors.Join(err, pe.End(context.WithoutCancel(ctx)))
	}, 0)
	a.addPEFlags(install, &p, true)
	install.Flags().StringVar(&p.o.WindowsISO, "iso", "", "Windows installation ISO to build PE from")
	var u peFlags
	update := a.on("update <vm>", "Replace the agent of a running Windows", func(ctx context.Context, m vm.Machine, _ []string) error {
		if err := a.fillPE(&u, ""); err != nil {
			return err
		}
		d, err := m.Agent(ctx, transport.Kind(a.transport))
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		return deploy.UpdateAgent(ctx, d, u.o.Agent)
	}, 0)
	update.Flags().StringVar(&u.o.Agent, "agent", "", "the new vmkit-agent.exe (default: next to vmkit)")
	c.AddCommand(install, update)
	return c
}

func findWindows(ctx context.Context, pe *agent.Client) (string, error) {
	for l := 'C'; l <= 'Z'; l++ {
		if l == 'X' {
			continue
		}
		if _, err := pe.Stat(ctx, fmt.Sprintf(`%c:\Windows\System32\config\SYSTEM`, l)); err == nil {
			return fmt.Sprintf(`%c:\`, l), nil
		}
	}
	return "", errors.New("PE does not see a Windows installation (is it encrypted?)")
}
