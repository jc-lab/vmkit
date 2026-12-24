package disk

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

// makeWindowsDisk writes a disk with an EFI, a reserved and an NTFS partition.
func makeWindowsDisk(t *testing.T, path string) {
	t.Helper()
	if err := Create(t.Context(), path, CreateOptions{Size: 600 << 20}); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		// diskpart reads scripts in the ANSI code page, so use a plain name.
		tmp := filepath.Join(filepath.Dir(path), "tmp"+filepath.Ext(path))
		if err := os.Rename(path, tmp); err != nil {
			t.Fatal(err)
		}
		defer os.Rename(tmp, path)
		script := tmp + ".txt"
		os.WriteFile(script, []byte("select vdisk file=\""+tmp+"\"\r\nattach vdisk noerr\r\nconvert gpt\r\ncreate partition efi size=100\r\nformat fs=fat32 quick\r\n"+
			"create partition primary\r\nformat fs=ntfs quick label=Test\r\ndetach vdisk\r\n"), 0o600)
		if out, err := exec.Command("diskpart", "/s", script).CombinedOutput(); err != nil {
			t.Fatalf("diskpart: %v\n%s", err, out)
		}
		return
	}
	var a attached
	if err := a.attach(t.Context(), path, AttachOptions{}); err != nil {
		t.Fatal(err)
	}
	sh := exec.Command("sh", "-ec", `
sfdisk -q "$1" <<E
label: gpt
size=100M, type=U
size=16M, type=E3C9E316-0B5C-4DB8-817D-F92DF00215AE
type=EBD0A0A2-B9E5-4433-87C0-68B6B72699C7
E
sleep 1; mkfs.vfat -F32 "$1p1" >/dev/null; mkntfs -Q -q -L Test "$1p3"`, "sh", a.device)
	out, err := sh.CombinedOutput()
	if derr := a.detach(); err == nil {
		err = derr
	}
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestDisk(t *testing.T) {
	if os.Getenv("VMKIT_TEST_DISK") == "" {
		t.Skip("VMKIT_TEST_DISK is not set (needs administrator rights)")
	}
	exts, drivers := []string{".vhdx", ".vhd"}, []string{""}
	if runtime.GOOS == "linux" {
		exts, drivers = []string{".qcow2", ".vhdx", ".vhd", ".raw"}, []string{NTFS3G, NTFS3}
	}
	for _, ext := range exts {
		for _, drv := range drivers {
			t.Run(ext+drv, func(t *testing.T) { testDisk(t, ext, drv) })
		}
	}
}

func testDisk(t *testing.T, ext, driver string) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "디스크 1"+ext)
	makeWindowsDisk(t, path)
	i, err := Stat(ctx, path)
	if err != nil || i.VirtualSize < 600<<20 || i.VirtualSize > 601<<20 || i.Parent != "" {
		t.Errorf("info %+v, %v", i, err)
	}

	src := filepath.Join(dir, "src")
	data := bytes.Repeat([]byte("0123456789abcdef"), 1<<18) // 4 MiB
	os.MkdirAll(filepath.Join(src, "한글 폴더"), 0o755)
	os.WriteFile(filepath.Join(src, "한글 폴더", "a.bin"), data, 0o644)

	with := func(path string, o AttachOptions, f func(d *Disk, v *Volume)) {
		t.Helper()
		o.NTFS = driver
		d, err := Attach(ctx, path, o)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := d.Close(); err != nil {
				t.Error(err)
			}
		}()
		v, err := d.Windows(ctx)
		if err != nil {
			t.Error(err)
			return
		}
		f(d, v)
	}
	with(path, AttachOptions{}, func(d *Disk, v *Volume) {
		efi := slices.IndexFunc(d.Partitions, func(p Partition) bool { return p.FS == "fat" })
		if len(d.Partitions) != 3 || efi < 0 {
			t.Errorf("partitions %+v", d.Partitions)
			return
		}
		if err := v.Put(src, `C:\Windows\Temp\New`); err != nil {
			t.Error(err)
		}
		esp, err := d.Mount(ctx, d.Partitions[efi].Number)
		if err != nil {
			t.Error(err)
			return
		}
		if err := esp.Put(filepath.Join(src, "한글 폴더", "a.bin"), "EFI/Boot/bootx64.efi"); err != nil {
			t.Error(err)
		}
	})
	with(path, AttachOptions{ReadOnly: true}, func(d *Disk, v *Volume) {
		back := filepath.Join(dir, "back")
		if err := v.Get(`c:\WINDOWS\temp\new`, back); err != nil {
			t.Error(err)
		}
		if b, err := os.ReadFile(filepath.Join(back, "한글 폴더", "a.bin")); err != nil || !bytes.Equal(b, data) {
			t.Errorf("%d bytes, %v", len(b), err)
		}
		if err := v.Remove(`Windows`); err == nil {
			t.Error("a read-only volume was changed")
		}
		if _, err := v.Path(`..\x`); err == nil {
			t.Error(".. was accepted")
		}
	})
	if ext != ".vhdx" && ext != ".qcow2" || ext == ".vhdx" && runtime.GOOS == "linux" {
		return
	}
	child := filepath.Join(dir, "child"+ext)
	if err := Create(ctx, child, CreateOptions{Parent: path}); err != nil {
		t.Fatal(err)
	}
	if i, err := Stat(ctx, child); err != nil || filepath.Base(i.Parent) != filepath.Base(path) {
		t.Errorf("child %+v, %v", i, err)
	}
	with(child, AttachOptions{}, func(d *Disk, v *Volume) {
		if err := v.Remove(`Windows\Temp\New`); err != nil {
			t.Error(err)
		}
		if _, err := v.List(`Windows\Temp\New`); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("removed directory: %v", err)
		}
	})
	with(path, AttachOptions{ReadOnly: true}, func(d *Disk, v *Volume) {
		if l, err := v.List(`Windows\Temp\New`); err != nil || len(l) != 1 {
			t.Errorf("the parent changed: %v, %v", l, err)
		}
	})
}
