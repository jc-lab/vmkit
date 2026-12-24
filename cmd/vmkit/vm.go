package main

import (
	"context"
	"errors"
	"fmt"
	"image/png"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jc-lab/vmkit/transport"
	"github.com/jc-lab/vmkit/vm"
)

// parseSize reads sizes such as 64G; a plain number is bytes.
func parseSize(s string) (int64, error) {
	u := strings.ToUpper(strings.TrimSuffix(strings.TrimSuffix(strings.ToUpper(s), "B"), "I"))
	shift := 0
	if u != "" {
		if i := strings.IndexByte("KMGT", u[len(u)-1]); i >= 0 {
			shift, u = 10*(i+1), u[:len(u)-1]
		}
	}
	n, err := strconv.ParseInt(u, 10, 64)
	if err != nil || n <= 0 || n > 1<<(62-shift) {
		return 0, fmt.Errorf("invalid size %q (for example 64G)", s)
	}
	return n << shift, nil
}

// on makes a command that changes one machine.
func (a *app) on(use, short string, f func(ctx context.Context, m vm.Machine, args []string) error, args int) *cobra.Command {
	return &cobra.Command{Use: use, Short: short, Args: cobra.ExactArgs(1 + args), RunE: func(c *cobra.Command, v []string) error {
		m, err := a.machine(c.Context(), v[0])
		if err != nil {
			return err
		}
		return f(c.Context(), m, v[1:])
	}}
}

func (a *app) vmCommands() []*cobra.Command {
	list := &cobra.Command{Use: "list", Aliases: []string{"ls"}, Short: "List the machines", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		h, err := a.open()
		if err != nil {
			return err
		}
		l, err := h.List(c.Context())
		if err != nil {
			return err
		}
		return a.print(l, func(w io.Writer) {
			row(w, "NAME", "STATE", "CPUS", "MEMORY", "MANAGED", "ID")
			for _, i := range l {
				row(w, i.Name, i.State, i.CPUs, fmt.Sprintf("%d MB", i.MemoryMB), i.Managed, i.ID)
			}
		})
	}}

	hostInfo := &cobra.Command{Use: "host", Short: "Show what the hypervisor can do", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		h, err := a.open()
		if err != nil {
			return err
		}
		caps, err := h.Capabilities(c.Context())
		if err != nil {
			return err
		}
		return a.print(map[string]any{"driver": h.Driver(), "capabilities": caps}, func(w io.Writer) {
			row(w, "driver", h.Driver())
			row(w, "transports", caps.Transports)
			row(w, "disk formats", caps.DiskFormats)
			row(w, "snapshots", caps.Snapshots, "live:", caps.LiveSnapshots)
			row(w, "TPM", caps.TPM)
			row(w, "Secure Boot", caps.SecureBoot)
		})
	}}

	var spec vm.Spec
	var disks, cds, parents, options, kinds []string
	create := &cobra.Command{Use: "create <name>", Short: "Create a machine", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, v []string) error {
		spec.Name = v[0]
		if spec.Network == "" && !c.Flags().Changed("network") {
			spec.Network = a.cfg.Network
		}
		for _, d := range disks {
			s := vm.DriveSpec{Kind: vm.Disk}
			if n, err := parseSize(d); err == nil {
				s.Size = n
			} else if p, size, ok := strings.Cut(d, ",size="); ok {
				if s.Size, err = parseSize(size); err != nil {
					return err
				}
				s.Path = p
			} else {
				s.Path = d
			}
			spec.Drives = append(spec.Drives, s)
		}
		for _, p := range parents {
			s := vm.DriveSpec{Kind: vm.Disk, Parent: p}
			if base, size, ok := strings.Cut(p, ",size="); ok {
				n, err := parseSize(size)
				if err != nil {
					return err
				}
				s.Parent, s.Size = base, n
			}
			spec.Drives = append(spec.Drives, s)
		}
		for _, p := range cds {
			spec.Drives = append(spec.Drives, vm.DriveSpec{Kind: vm.CDROM, Path: p})
		}
		for _, o := range options {
			k, val, _ := strings.Cut(o, "=")
			if spec.Options == nil {
				spec.Options = map[string]string{}
			}
			spec.Options[k] = val
		}
		for _, k := range kinds {
			t, err := transport.ParseKind(k)
			if err != nil {
				return err
			}
			spec.Transports = append(spec.Transports, t)
		}
		h, err := a.open()
		if err != nil {
			return err
		}
		m, err := h.Create(c.Context(), spec)
		if err != nil {
			return err
		}
		i, err := m.Info(c.Context())
		if err != nil {
			return err
		}
		return a.print(i, func(w io.Writer) { row(w, i.ID) })
	}}
	f := create.Flags()
	f.IntVar(&spec.CPUs, "cpus", 2, "virtual processors")
	f.IntVar(&spec.MemoryMB, "memory", 4096, "memory in MB")
	f.StringArrayVar(&disks, "disk", nil, "a new disk (64G), a new disk at a path (d.vhdx,size=64G) or an existing disk (repeatable)")
	f.StringArrayVar(&parents, "disk-parent", nil, "a new disk that stores the differences to this disk; with QEMU it can be larger (base.qcow2,size=64G) (repeatable)")
	f.StringArrayVar(&cds, "cd", nil, "ISO for a CD drive (repeatable)")
	f.StringVar(&spec.Network, "network", "", `virtual switch (Hyper-V), or a bridge or "user" (QEMU); none if empty`)
	f.StringVar(&spec.MAC, "mac", "", "MAC address")
	f.BoolVar(&spec.TPM, "tpm", false, "add a TPM 2.0")
	f.BoolVar(&spec.SecureBoot, "secure-boot", false, "enable Secure Boot with Microsoft's keys")
	f.BoolVar(&spec.Nested, "nested", false, "let the guest use virtualization")
	f.StringSliceVar(&kinds, "agent-transport", nil, "channels to provide for the agent")
	f.StringArrayVar(&options, "option", nil, "backend setting key=value (repeatable)")

	start := a.on("start <vm>", "Start a machine", func(ctx context.Context, m vm.Machine, _ []string) error { return m.Start(ctx) }, 0)

	var force, viaHost bool
	stop := a.on("stop <vm>", "Shut a machine down and wait until it is off", nil, 0)
	stop.RunE = func(c *cobra.Command, v []string) error {
		ctx := c.Context()
		m, err := a.machine(ctx, v[0])
		if err != nil {
			return err
		}
		if force {
			return m.PowerOff(ctx)
		}
		i, err := m.Info(ctx)
		if err != nil || i.State == vm.Off {
			return err
		}
		err = errors.New("not asked")
		if !viaHost {
			if cl, cerr := a.connect(ctx, v[0], 5*time.Second); cerr == nil {
				err = cl.Shutdown(ctx, false, true)
				cl.Close()
			}
		}
		if err != nil {
			if err := m.Shutdown(ctx); err != nil {
				return err
			}
		}
		return vm.WaitState(ctx, m, vm.Off)
	}
	stop.Flags().BoolVar(&force, "force", false, "turn the power off at once")
	stop.Flags().BoolVar(&viaHost, "acpi", false, "ask through the hypervisor and not through the agent")

	var keep bool
	del := a.on("delete <vm>", "Delete a machine and the disks that were created with it", func(ctx context.Context, m vm.Machine, _ []string) error {
		return m.Delete(ctx, !keep)
	}, 0)
	del.Aliases = []string{"rm"}
	del.Flags().BoolVar(&keep, "keep-disks", false, "keep the disks")

	adopt := a.on("adopt <vm>", "Let vmkit change a machine that it did not create", func(ctx context.Context, m vm.Machine, _ []string) error { return m.Adopt(ctx) }, 0)

	info := a.on("info <vm>", "Show a machine", func(ctx context.Context, m vm.Machine, _ []string) error {
		i, err := m.Info(ctx)
		if err != nil {
			return err
		}
		ds, err := m.Drives(ctx)
		if err != nil {
			return err
		}
		var guest map[string]string
		if g, ok := m.(vm.GuestInfo); ok && i.State == vm.Running {
			guest, _ = g.GuestInfo(ctx)
		}
		return a.print(struct {
			vm.Info
			Drives []vm.Drive        `json:"drives"`
			Guest  map[string]string `json:"guest,omitempty"`
		}{i, ds, guest}, func(w io.Writer) {
			row(w, "name", i.Name)
			row(w, "id", i.ID)
			row(w, "state", i.State)
			row(w, "size", fmt.Sprintf("%d CPUs, %d MB", i.CPUs, i.MemoryMB))
			row(w, "managed", i.Managed)
			for _, m := range []map[string]string{i.Details, guest} {
				var keys []string
				for k := range m {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				for _, k := range keys {
					row(w, k, m[k])
				}
			}
			for _, d := range ds {
				row(w, d.Kind, d.ID+"  "+d.Path)
			}
		})
	}, 0)

	return []*cobra.Command{list, hostInfo, create, info, start, stop, del, adopt, a.driveCommand(), a.snapshotCommand(), a.eventsCommand(), a.screenCommand(), a.keysCommand(), a.typeCommand()}
}

func (a *app) driveCommand() *cobra.Command {
	c := &cobra.Command{Use: "drive", Short: "Attach and detach disks and CDs, and set the boot order"}
	show := func(d vm.Drive) error { return a.print(d, func(w io.Writer) { row(w, d.ID, d.Path) }) }
	disk := a.on("disk <vm> <path>", "Attach a disk", func(ctx context.Context, m vm.Machine, v []string) error {
		d, err := m.AttachDrive(ctx, vm.DriveSpec{Kind: vm.Disk, Path: v[0]})
		if err != nil {
			return err
		}
		return show(d)
	}, 1)
	var size string
	add := a.on("new <vm>", "Create and attach a disk", func(ctx context.Context, m vm.Machine, _ []string) error {
		n, err := parseSize(size)
		if err != nil {
			return err
		}
		d, err := m.AttachDrive(ctx, vm.DriveSpec{Kind: vm.Disk, Size: n})
		if err != nil {
			return err
		}
		return show(d)
	}, 0)
	add.Flags().StringVar(&size, "size", "64G", "size of the disk")
	cd := a.on("cd <vm> <iso>", "Insert an ISO", func(ctx context.Context, m vm.Machine, v []string) error {
		d, err := m.AttachDrive(ctx, vm.DriveSpec{Kind: vm.CDROM, Path: v[0]})
		if err != nil {
			return err
		}
		return show(d)
	}, 1)
	rm := a.on("detach <vm> <drive>", "Detach a drive by its ID (see info)", func(ctx context.Context, m vm.Machine, v []string) error {
		return m.DetachDrive(ctx, v[0])
	}, 1)
	boot := &cobra.Command{Use: "boot <vm> <drive>...", Short: "Boot from these drives first", Args: cobra.MinimumNArgs(2), RunE: func(c *cobra.Command, v []string) error {
		m, err := a.machine(c.Context(), v[0])
		if err != nil {
			return err
		}
		return m.SetBootOrder(c.Context(), v[1:]...)
	}}
	c.AddCommand(disk, add, cd, rm, boot)
	return c
}

func (a *app) snapshotCommand() *cobra.Command {
	c := &cobra.Command{Use: "snapshot", Aliases: []string{"snap"}, Short: "Save and restore states of a machine"}
	list := a.on("list <vm>", "List the snapshots", func(ctx context.Context, m vm.Machine, _ []string) error {
		l, err := m.Snapshots(ctx)
		if err != nil {
			return err
		}
		return a.print(l, func(w io.Writer) {
			row(w, "NAME", "CREATED", "CURRENT", "ID", "PARENT")
			for _, s := range l {
				cur := ""
				if s.Current {
					cur = "*"
				}
				row(w, s.Name, s.Created.Local().Format("2006-01-02 15:04:05"), cur, s.ID, s.Parent)
			}
		})
	}, 0)
	create := a.on("create <vm> <name>", "Create a snapshot", func(ctx context.Context, m vm.Machine, v []string) error {
		s, err := m.CreateSnapshot(ctx, v[0])
		if err != nil {
			return err
		}
		return a.print(s, func(w io.Writer) { row(w, s.ID) })
	}, 1)
	revert := a.on("revert <vm> <name>", "Return to a snapshot", func(ctx context.Context, m vm.Machine, v []string) error { return m.RevertSnapshot(ctx, v[0]) }, 1)
	del := a.on("delete <vm> <name>", "Delete a snapshot; the machine keeps its data", func(ctx context.Context, m vm.Machine, v []string) error { return m.DeleteSnapshot(ctx, v[0]) }, 1)
	rename := a.on("rename <vm> <name> <new-name>", "Rename a snapshot", func(ctx context.Context, m vm.Machine, v []string) error {
		return m.RenameSnapshot(ctx, v[0], v[1])
	}, 2)
	c.AddCommand(list, create, rename, revert, del)
	return c
}

func (a *app) eventsCommand() *cobra.Command {
	var since time.Duration
	c := a.on("events <vm>", "Show warnings and errors that the hypervisor logged about a machine", func(ctx context.Context, m vm.Machine, _ []string) error {
		l, ok := m.(vm.EventLog)
		if !ok {
			return vm.ErrNotSupported
		}
		now := time.Now()
		ev, err := l.Events(ctx, now.Add(-since), now)
		if err != nil {
			return err
		}
		return a.print(ev, func(w io.Writer) {
			for _, e := range ev {
				row(w, e.Time.Local().Format("2006-01-02 15:04:05"), e.Level, e.ID, strings.Join(strings.Fields(e.Message), " "))
			}
		})
	}, 0)
	c.Flags().DurationVar(&since, "since", 24*time.Hour, "how far to look back")
	return c
}

func (a *app) screenCommand() *cobra.Command {
	return a.on("screen <vm> <file.png>", "Save the screen as a picture", func(ctx context.Context, m vm.Machine, v []string) error {
		s, ok := m.(vm.Screenshotter)
		if !ok {
			return vm.ErrNotSupported
		}
		img, err := s.Screenshot(ctx)
		if err != nil {
			return err
		}
		f, err := os.Create(v[0])
		if err != nil {
			return err
		}
		if err := png.Encode(f, img); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}, 1)
}

func keyboard(m vm.Machine) (vm.Keyboard, error) {
	k, ok := m.(vm.Keyboard)
	if !ok {
		return nil, vm.ErrNotSupported
	}
	return k, nil
}

func (a *app) keysCommand() *cobra.Command {
	return &cobra.Command{Use: "keys <vm> <key[+key...]>...", Short: "Press keys, for example ctrl+alt+del",
		Long: "Press keys one after the other; keys joined by + are held together.\n\nKeys: " + strings.Join(vm.KeyNames(), " "),
		Args: cobra.MinimumNArgs(2), RunE: func(c *cobra.Command, v []string) error {
			m, err := a.machine(c.Context(), v[0])
			if err != nil {
				return err
			}
			k, err := keyboard(m)
			if err != nil {
				return err
			}
			for _, s := range v[1:] {
				if err := k.PressKeys(c.Context(), strings.Split(s, "+")...); err != nil {
					return err
				}
				time.Sleep(60 * time.Millisecond)
			}
			return nil
		}}
}

func (a *app) typeCommand() *cobra.Command {
	return a.on("type <vm> <text>", "Type text on the keyboard (US layout)", func(ctx context.Context, m vm.Machine, v []string) error {
		k, err := keyboard(m)
		if err != nil {
			return err
		}
		return k.TypeText(ctx, v[0])
	}, 1)
}
