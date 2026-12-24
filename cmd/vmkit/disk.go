package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jc-lab/vmkit/agent"
	"github.com/jc-lab/vmkit/disk"
	"github.com/jc-lab/vmkit/vm"
)

// diskPath accepts a file, or vm:NAME for the first disk of a machine.
func (a *app) diskPath(ctx context.Context, s string) (string, error) {
	name, ok := strings.CutPrefix(s, "vm:")
	if !ok {
		return s, nil
	}
	m, err := a.machine(ctx, name)
	if err != nil {
		return "", err
	}
	i, err := m.Info(ctx)
	if err != nil {
		return "", err
	}
	if i.State != vm.Off {
		return "", fmt.Errorf("%s is %s: %w", name, i.State, vm.ErrInvalidState)
	}
	ds, err := m.Drives(ctx)
	if err != nil {
		return "", err
	}
	for _, d := range ds {
		if d.Kind == vm.Disk {
			return d.Path, nil
		}
	}
	return "", fmt.Errorf("%s has no disk", name)
}

func (a *app) diskCommand() *cobra.Command {
	c := &cobra.Command{Use: "disk", Short: "Create disks, and edit their files while no machine runs from them",
		Long: `Create disks, and edit the files in them from the host. A disk is a file, or
vm:NAME for the first disk of a machine that is off. Administrator rights are
needed. Never change a disk that is the parent of others.`}
	var part int
	c.PersistentFlags().IntVar(&part, "partition", 0, "partition number (default: the one with Windows)")
	c.PersistentFlags().StringVar(&a.ntfs, "ntfs", "", "NTFS driver on Linux: auto, ntfs-3g, ntfs3 or ntfs")

	// with runs f with a volume of the disk.
	with := func(ctx context.Context, name string, readOnly bool, f func(v *disk.Volume) error) (err error) {
		p, err := a.diskPath(ctx, name)
		if err != nil {
			return err
		}
		if a.ntfs == "" {
			a.ntfs = a.cfg.NTFS
		}
		d, err := disk.Attach(ctx, p, disk.AttachOptions{ReadOnly: readOnly, NTFS: a.ntfs})
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, d.Close()) }()
		var v *disk.Volume
		if part > 0 {
			v, err = d.Mount(ctx, part)
		} else {
			v, err = d.Windows(ctx)
		}
		if err != nil {
			return err
		}
		return f(v)
	}

	var size, parent string
	create := &cobra.Command{Use: "create <file>", Short: "Create a disk; the extension selects the format", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, v []string) error {
		o := disk.CreateOptions{Parent: parent}
		if size != "" {
			n, err := parseSize(size)
			if err != nil {
				return err
			}
			o.Size = n
		}
		return disk.Create(c.Context(), v[0], o)
	}}
	create.Flags().StringVar(&size, "size", "", "size such as 64G")
	create.Flags().StringVar(&parent, "parent", "", "store only the differences to this disk")

	convert := &cobra.Command{Use: "convert <from> <to>", Short: "Copy a disk into another format (needs qemu-img)", Args: cobra.ExactArgs(2), RunE: func(c *cobra.Command, v []string) error {
		return disk.Convert(c.Context(), v[0], v[1])
	}}

	info := &cobra.Command{Use: "info <disk>", Short: "Show a disk and its partitions", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, v []string) error {
		p, err := a.diskPath(c.Context(), v[0])
		if err != nil {
			return err
		}
		i, err := disk.Stat(c.Context(), p)
		if err != nil {
			return err
		}
		var parts []disk.Partition
		d, perr := disk.Attach(c.Context(), p, disk.AttachOptions{ReadOnly: true})
		if perr == nil {
			parts = d.Partitions
			if err := d.Close(); err != nil {
				return err
			}
		}
		return a.print(struct {
			disk.Info
			Partitions []disk.Partition `json:"partitions"`
		}{i, parts}, func(w io.Writer) {
			row(w, "path", i.Path)
			row(w, "format", i.Format)
			row(w, "size", fmt.Sprintf("%d MB, %d MB used", i.VirtualSize>>20, i.ActualSize>>20))
			if i.Parent != "" {
				row(w, "parent", i.Parent)
			}
			if perr != nil {
				row(w, "partitions", perr)
			}
			for _, p := range parts {
				row(w, fmt.Sprintf("partition %d", p.Number), fmt.Sprintf("%d MB  %s  %s", p.Size>>20, p.FS, p.Name))
			}
		})
	}}

	ls := &cobra.Command{Use: "ls <disk> [path]", Short: "List a directory", Args: cobra.RangeArgs(1, 2), RunE: func(c *cobra.Command, v []string) error {
		dir := `\`
		if len(v) > 1 {
			dir = v[1]
		}
		return with(c.Context(), v[0], true, func(vol *disk.Volume) error {
			es, err := vol.List(dir)
			if err != nil {
				return err
			}
			var out []agent.FileInfo
			for _, e := range es {
				i := agent.FileInfo{Name: e.Name(), Dir: e.IsDir()}
				if fi, err := e.Info(); err == nil {
					i.Size, i.MTime = fi.Size(), fi.ModTime()
				}
				out = append(out, i)
			}
			return a.print(out, func(w io.Writer) {
				for _, i := range out {
					size := fmt.Sprint(i.Size)
					if i.Dir {
						size = "<DIR>"
					}
					row(w, i.MTime.Local().Format("2006-01-02 15:04"), size, i.Name)
				}
			})
		})
	}}
	put := &cobra.Command{Use: "put <disk> <local> <path>", Short: "Copy a file or directory into the disk", Args: cobra.ExactArgs(3), RunE: func(c *cobra.Command, v []string) error {
		return with(c.Context(), v[0], false, func(vol *disk.Volume) error { return vol.Put(v[1], v[2]) })
	}}
	get := &cobra.Command{Use: "get <disk> <path> <local>", Short: "Copy a file or directory from the disk", Args: cobra.ExactArgs(3), RunE: func(c *cobra.Command, v []string) error {
		base := path.Base(strings.ReplaceAll(strings.TrimRight(v[1], `\/`), `\`, "/"))
		return with(c.Context(), v[0], true, func(vol *disk.Volume) error { return vol.Get(v[1], agent.LocalTarget(v[2], base)) })
	}}
	rm := &cobra.Command{Use: "rm <disk> <path>", Short: "Delete a file, or a directory with its contents", Args: cobra.ExactArgs(2), RunE: func(c *cobra.Command, v []string) error {
		return with(c.Context(), v[0], false, func(vol *disk.Volume) error { return vol.Remove(v[1]) })
	}}
	c.AddCommand(create, convert, info, ls, put, get, rm)
	return c
}
