// Package winpe builds a bootable Windows PE ISO with the vmkit agent.
//
// PE comes from a Windows installation ISO or from a boot.wim of the user.
// The work is done on the files, without mounting images and without the
// ADK, so it runs on Windows and Linux.
package winpe

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jc-lab/vmkit/iso"
	"github.com/jc-lab/vmkit/transport"
	"github.com/jc-lab/vmkit/wim"
)

// Options describe the PE to build.
type Options struct {
	// WindowsISO supplies the boot files and, unless BootWIM is set, PE.
	WindowsISO string
	// BootWIM is a PE image to use instead of the one in WindowsISO.
	BootWIM string
	// Image is the index in the boot.wim; 0 uses the one marked as bootable
	// (Windows Setup's PE in installation media).
	Image int
	// Agent is the path of vmkit-agent.exe for the PE's architecture.
	Agent string
	// Transports the agent listens on; nil means all.
	Transports []transport.Kind
	// Drivers are directories with .inf files which PE loads when it starts.
	Drivers []string
	// VirtioISO is a virtio-win ISO. The drivers of the virtio transports
	// (and of DriverNames) are taken from it.
	VirtioISO string
	// DriverNames are the drivers to take from VirtioISO; nil means those of
	// DefaultVirtioDrivers which the ISO has.
	DriverNames []string
	// Warn receives remarks about the result, such as a missing driver.
	Warn func(string)
	// Files are added to PE: path in PE → file on the host.
	Files map[string]string
	// TempDir holds the edited boot.wim while building.
	TempDir string
}

// DefaultVirtioDrivers are the drivers which PE needs in a QEMU guest: the
// agent's channels, disks and the network. PE loads them in this order, so
// the host can connect early.
var DefaultVirtioDrivers = []string{"vioserial", "viosock", "viostor", "vioscsi", "NetKVM"}

// channelDrivers are the drivers without which a channel does not work.
var channelDrivers = map[transport.Kind]string{transport.VirtioSerial: "vioserial", transport.VSock: "viosock"}

// MissingDriver returns the name of the driver which a channel needs, if it is
// not among the drivers from a virtio-win ISO; otherwise "".
func MissingDriver(k transport.Kind, drivers []DriverFile) string {
	n := channelDrivers[k]
	if n == "" || slices.ContainsFunc(drivers, func(f DriverFile) bool {
		dir, _, _ := strings.Cut(f.Name, "/")
		return strings.HasSuffix(dir, "-"+n)
	}) {
		return ""
	}
	return n
}

const driverDir = "vmkit/drivers/"

// Build writes the ISO to dst.
func Build(o Options, dst string) (err error) {
	media, err := iso.Open(o.WindowsISO)
	if err != nil {
		return err
	}
	defer media.Close()

	tmp, err := os.CreateTemp(o.TempDir, "vmkit-boot-*.wim")
	if err != nil {
		return err
	}
	tmp.Close()
	defer os.Remove(tmp.Name())

	var src io.ReaderAt
	var size int64
	if o.BootWIM != "" {
		f, err := os.Open(o.BootWIM)
		if err != nil {
			return err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		src, size = f, st.Size()
	} else {
		f, err := media.OpenFile("sources/boot.wim")
		if err != nil {
			return fmt.Errorf("%s: %w", o.WindowsISO, err)
		}
		src, size = f, f.Size()
	}
	arch, build, err := imageInfo(src, o.Image)
	if err != nil {
		return err
	}
	changes, err := o.changes(arch, build)
	if err != nil {
		return err
	}
	if err := wim.EditReader(src, size, tmp.Name(), o.Image, changes); err != nil {
		return err
	}

	b := iso.Builder{Label: "VMKIT_PE", EFIBoot: "efi/microsoft/boot/efisys_noprompt.bin"}
	if err := addMedia(&b, media); err != nil {
		return err
	}
	if err := b.AddFile("sources/boot.wim", tmp.Name()); err != nil {
		return err
	}
	return b.WriteFile(dst)
}

// imageInfo returns the architecture ("amd64", "arm64", "x86") and build.
func imageInfo(r io.ReaderAt, index int) (string, int, error) {
	w, err := wim.New(r)
	if err != nil {
		return "", 0, err
	}
	if index == 0 {
		if index = w.BootIndex(); index == 0 {
			index = 1
		}
	}
	images, err := w.Images()
	if err != nil {
		return "", 0, err
	}
	for _, i := range images {
		if i.Index == index {
			return i.ArchName(), i.Build, nil
		}
	}
	return "", 0, fmt.Errorf("boot.wim has no image %d", index)
}

// addMedia copies the files that boot PE from the installation media.
func addMedia(b *iso.Builder, media *iso.FS) error {
	var walk func(dir string) error
	add := func(name string) error {
		f, err := media.OpenFile(name)
		if err != nil {
			return err
		}
		b.Add(name, f.Size(), func() (io.ReadCloser, error) { return media.OpenFile(name) })
		return nil
	}
	walk = func(dir string) error {
		es, err := media.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range es {
			p := path.Join(dir, e.Name())
			if e.IsDir() {
				err = walk(p)
			} else {
				err = add(p)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	for _, d := range []string{"efi", "boot"} {
		if err := walk(d); err != nil {
			return fmt.Errorf("installation media: %w", err)
		}
	}
	for _, f := range []string{"bootmgr", "bootmgr.efi"} {
		if err := add(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (o *Options) changes(arch string, build int) ([]wim.Change, error) {
	if o.Agent == "" {
		return nil, errors.New("the agent's path is missing")
	}
	line := `%SYSTEMROOT%\System32\vmkit-agent.exe, pe`
	if len(o.Transports) > 0 {
		var s []string
		for _, k := range o.Transports {
			s = append(s, string(k))
		}
		line += " -transport " + strings.Join(s, ",")
	}
	cs := []wim.Change{
		{Path: "Windows/System32/vmkit-agent.exe", Source: o.Agent},
		{Path: "Windows/System32/winpeshl.ini", Data: []byte("[LaunchApps]\r\n" + line + "\r\n")},
	}
	for _, d := range o.Drivers {
		err := filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			rel, err := filepath.Rel(filepath.Dir(filepath.Clean(d)), p)
			if err != nil {
				return err
			}
			cs = append(cs, wim.Change{Path: driverDir + filepath.ToSlash(rel), Source: p})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if o.VirtioISO != "" {
		files, err := VirtioDrivers(o.VirtioISO, arch, build, o.DriverNames)
		if err != nil {
			return nil, err
		}
		for _, k := range []transport.Kind{transport.VirtioSerial, transport.VSock} {
			if n := MissingDriver(k, files); n != "" && o.Warn != nil && len(o.Drivers) == 0 {
				o.Warn(fmt.Sprintf("%s has no driver %s for %s; PE cannot use %s", o.VirtioISO, n, arch, k))
			}
		}
		for _, f := range files {
			cs = append(cs, wim.Change{Path: driverDir + f.Name, Data: f.Data})
		}
	}
	for p, src := range o.Files {
		cs = append(cs, wim.Change{Path: p, Source: src})
	}
	return cs, nil
}

// DriverFile is a file of a driver package: Name is "NN-driver/file", numbered
// in the order in which the drivers were asked for.
type DriverFile struct {
	Name string
	Data []byte
}

// VirtioDrivers reads driver packages from a virtio-win ISO, in the variant
// for a Windows build. names nil means DefaultVirtioDrivers without those that
// the ISO does not have: older ones lack viosock, for example.
func VirtioDrivers(isoPath, arch string, build int, names []string) ([]DriverFile, error) {
	v, err := iso.Open(isoPath)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	optional := names == nil
	if optional {
		names = DefaultVirtioDrivers
	}
	oses := []string{"w10"}
	if build >= 22000 {
		oses = []string{"w11", "w10"}
	}
	var out []DriverFile
	for i, n := range names {
		found := false
		for _, osName := range oses {
			dir := path.Join(n, osName, arch)
			es, err := v.ReadDir(dir)
			if err != nil {
				continue
			}
			found = true
			for _, e := range es {
				// Debug symbols are large and never needed to load a driver.
				if e.IsDir() || strings.EqualFold(path.Ext(e.Name()), ".pdb") {
					continue
				}
				data, err := readAll(v, path.Join(dir, e.Name()))
				if err != nil {
					return nil, err
				}
				out = append(out, DriverFile{Name: fmt.Sprintf("%02d-%s/%s", i, n, e.Name()), Data: data})
			}
			break
		}
		if !found && !optional {
			return nil, fmt.Errorf("%s has no driver %s for %s", isoPath, n, arch)
		}
	}
	if len(out) == 0 && len(names) > 0 {
		return nil, fmt.Errorf("%s has no virtio drivers for %s", isoPath, arch)
	}
	return out, nil
}

func readAll(v *iso.FS, name string) ([]byte, error) {
	f, err := v.OpenFile(name)
	if err != nil {
		return nil, err
	}
	b := make([]byte, f.Size())
	_, err = io.ReadFull(f, b)
	return b, err
}
