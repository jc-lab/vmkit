package disk

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/unix"
)

func utf16String(u []uint16) string { return string(utf16.Decode(u)) }

func nativeFormat(string) bool                 { return false }
func createNative(string, CreateOptions) error { return errors.ErrUnsupported }
func statNative(string, string) (Info, error)  { return Info{}, errors.ErrUnsupported }

// attached is a disk behind /dev/nbdN. QEMU's file locks keep a running
// machine's disk from being attached.
type attached struct{ device string }

func (a *attached) attach(ctx context.Context, path string, o AttachOptions) error {
	i, err := Stat(ctx, path)
	if err != nil {
		return err
	}
	if _, err := os.Stat("/sys/block/nbd0"); err != nil {
		if out, err := exec.CommandContext(ctx, "modprobe", "nbd", "max_part=16").CombinedOutput(); err != nil {
			return fmt.Errorf("the nbd kernel module is missing: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	devs, err := filepath.Glob("/sys/block/nbd*")
	if err != nil {
		return err
	}
	last := errors.New("no free /dev/nbd device")
	for _, d := range devs {
		if exists(filepath.Join(d, "pid")) {
			continue // in use
		}
		dev := "/dev/" + filepath.Base(d)
		args := []string{"--connect=" + dev, "--format=" + i.Format, "--cache=writeback"}
		if o.ReadOnly {
			args = append(args, "--read-only")
		}
		if _, err := output(ctx, "qemu-nbd", append(args, path)...); err != nil {
			last = err
			if strings.Contains(err.Error(), "lock") {
				return fmt.Errorf("the disk is in use: %w", err)
			}
			if exists(filepath.Join(d, "pid")) {
				continue // another process was faster
			}
			return err
		}
		a.device = dev
		return a.waitReady(ctx, i.VirtualSize)
	}
	return last
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// waitReady waits until the kernel knows the size of the device.
func (a *attached) waitReady(ctx context.Context, size int64) error {
	for range 100 {
		b, _ := os.ReadFile("/sys/block/" + filepath.Base(a.device) + "/size")
		if n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); n*512 >= size {
			return nil
		}
		select {
		case <-ctx.Done():
			a.detach()
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	a.detach()
	return fmt.Errorf("%s did not become ready", a.device)
}

// server returns the qemu-nbd process behind the device, 0 if unknown.
func (a *attached) server() int {
	b, _ := os.ReadFile("/sys/block/" + filepath.Base(a.device) + "/pid")
	// This is a thread of the process, and it ends earlier.
	st, _ := os.ReadFile("/proc/" + strings.TrimSpace(string(b)) + "/status")
	for _, l := range strings.Split(string(st), "\n") {
		if v, ok := strings.CutPrefix(l, "Tgid:"); ok {
			n, _ := strconv.Atoi(strings.TrimSpace(v))
			return n
		}
	}
	return 0
}

func (a *attached) detach() error {
	pid := a.server()
	if _, err := output(context.Background(), "qemu-nbd", "--disconnect", a.device); err != nil {
		return err
	}
	// The device is free before the process has written all data to the file
	// and unlocked it.
	running := func() bool {
		if exists("/sys/block/" + filepath.Base(a.device) + "/pid") {
			return true
		}
		b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
		return pid != 0 && strings.HasPrefix(string(b), "qemu-nbd")
	}
	for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); {
		if !running() {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("%s is still in use", a.device)
}

func (a *attached) mount(ctx context.Context, p Partition, o AttachOptions) (*Volume, error) {
	part := fmt.Sprintf("%sp%d", a.device, p.Number)
	for i := 0; !exists(part); i++ {
		if i == 0 {
			rescan(a.device)
		}
		if i == 100 {
			return nil, fmt.Errorf("%s does not exist; the nbd module may be loaded with max_part=0", part)
		}
		time.Sleep(50 * time.Millisecond)
	}
	dir, err := os.MkdirTemp("", "vmkit-mnt-")
	if err != nil {
		return nil, err
	}
	if err := mountFS(ctx, part, dir, p.FS, o); err != nil {
		os.Remove(dir)
		return nil, err
	}
	unmount := func() error {
		var err error
		for range 50 {
			if err = unix.Unmount(dir, 0); !errors.Is(err, syscall.EBUSY) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err != nil {
			return fmt.Errorf("unmount %s: %w", dir, err)
		}
		return os.Remove(dir)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return nil, errors.Join(err, unmount())
	}
	if !o.ReadOnly && st.Flags&unix.ST_RDONLY != 0 {
		return nil, errors.Join(ErrReadOnly, unmount())
	}
	return &Volume{Root: dir, unmount: unmount}, nil
}

func rescan(dev string) {
	f, err := os.Open(dev)
	if err != nil {
		return
	}
	defer f.Close()
	unix.IoctlSetInt(int(f.Fd()), unix.BLKRRPART, 0)
}

func mountFS(ctx context.Context, dev, dir, fs string, o AttachOptions) error {
	var flags uintptr
	if o.ReadOnly {
		flags = unix.MS_RDONLY
	}
	switch fs {
	case "fat":
		return kernelMount(ctx, dev, dir, "vfat", flags, "iocharset=utf8")
	case "ext":
		return kernelMount(ctx, dev, dir, "ext4", flags, "")
	case "ntfs":
	default:
		return errors.ErrUnsupported
	}
	driver := o.NTFS
	if driver == "" || driver == NTFSAuto {
		driver = chooseNTFS()
	}
	switch driver {
	case NTFS3G:
		opt := "rw,inherit,windows_names,big_writes"
		if o.ReadOnly {
			opt = "ro"
		}
		_, err := output(ctx, "ntfs-3g", "-o", opt, dev, dir)
		return err
	case NTFS3:
		return kernelMount(ctx, dev, dir, "ntfs3", flags, "iocharset=utf8")
	}
	return kernelMount(ctx, dev, dir, "ntfs", flags, "nls=utf8")
}

func chooseNTFS() string {
	if _, err := exec.LookPath("ntfs-3g"); err == nil {
		return NTFS3G
	}
	if kernelFS("ntfs3") {
		return NTFS3
	}
	return NTFSKernel
}

// kernelFS reports whether the kernel has a file system, loading its module.
func kernelFS(name string) bool {
	known := func() bool {
		b, _ := os.ReadFile("/proc/filesystems")
		for _, l := range strings.Split(string(b), "\n") {
			if f := strings.Fields(l); len(f) > 0 && f[len(f)-1] == name {
				return true
			}
		}
		return false
	}
	if known() {
		return true
	}
	exec.Command("modprobe", name).Run()
	return known()
}

func kernelMount(ctx context.Context, dev, dir, fs string, flags uintptr, data string) error {
	if !kernelFS(fs) {
		return fmt.Errorf("the kernel has no %s driver: %w", fs, errors.ErrUnsupported)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Mount(dev, dir, fs, flags, data); err != nil {
		return fmt.Errorf("%s driver: %w (a volume that was not shut down cleanly is refused)", fs, err)
	}
	return nil
}
