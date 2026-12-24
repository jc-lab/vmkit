package qemu

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/jc-lab/vmkit/agent"
	"github.com/jc-lab/vmkit/transport"
	"github.com/jc-lab/vmkit/vm"
)

func newHost(t *testing.T) *Host {
	t.Helper()
	dir := t.TempDir()
	if d := os.Getenv("VMKIT_TEST_DIR"); d != "" { // socket paths must be short
		var err error
		if dir, err = os.MkdirTemp(d, "q"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
	}
	h, err := New(Config{StorageDir: dir, Accel: os.Getenv("VMKIT_TEST_ACCEL")})
	if err != nil {
		t.Skip(err)
	}
	return h
}

// TestSnapshots writes patterns to the disk and checks them after each
// change of the snapshots.
func TestSnapshots(t *testing.T) {
	h := newHost(t)
	io := filepath.Join(filepath.Dir(h.cfg.Img), "qemu-io"+filepath.Ext(h.cfg.Img))
	if !exists(io) {
		t.Skip("qemu-io was not found")
	}
	ctx := t.Context()
	base := filepath.Join(h.cfg.StorageDir, "own.vhdx")
	if _, err := h.img(ctx, "create", "-q", "-f", "vhdx", base, "64M"); err != nil {
		t.Fatal(err)
	}
	m, err := h.Create(ctx, vm.Spec{Name: "snap, shot", Drives: []vm.DriveSpec{{Kind: vm.Disk, Path: base}, {Kind: vm.CDROM}}})
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	qio := func(cmd string) error {
		t.Helper()
		c, err := h.load(m.Name())
		must(err)
		out, err := exec.Command(io, "-f", c.Drives[0].Format, "-c", cmd, c.Drives[0].Path).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s: %w: %s", cmd, err, out)
		}
		return nil
	}
	// Each state writes its own region and a common one.
	write := func(n int) {
		must(qio(fmt.Sprintf("write -P %d %dM 1M", n, n)))
		must(qio(fmt.Sprintf("write -P %d 0 1M", n)))
	}
	check := func(common int, regions ...int) {
		t.Helper()
		must(qio(fmt.Sprintf("read -P %d 0 1M", common)))
		for n := 1; n <= 5; n++ {
			p := 0
			for _, r := range regions {
				if r == n {
					p = n
				}
			}
			must(qio(fmt.Sprintf("read -P %d %dM 1M", p, n)))
		}
	}
	snap := func(n string) { _, err := m.CreateSnapshot(ctx, n); must(err) }
	layers := func(want int) {
		t.Helper()
		c, err := h.load(m.Name())
		must(err)
		if len(c.Layers) != want {
			t.Errorf("%d layers, want %d: %v", len(c.Layers), want, c.Layers)
		}
		for p := range c.Layers {
			if !exists(p) {
				t.Errorf("%s is missing", p)
			}
		}
		es, _ := filepath.Glob(filepath.Join(h.dir(m.Name()), "*.qcow2"))
		if len(es) != want-1 { // the base is outside
			t.Errorf("files %v, want %d", es, want-1)
		}
	}
	write(1)
	snap("a")
	write(2)
	snap("b")
	write(3)
	snap("c")
	write(4)
	check(4, 1, 2, 3, 4)
	layers(4)
	must(m.RevertSnapshot(ctx, "a")) // a second branch below a
	check(1, 1)
	write(5)
	check(5, 1, 5)
	layers(4)
	must(m.DeleteSnapshot(ctx, "b")) // b's layer goes into c's
	check(5, 1, 5)
	layers(3)
	must(m.RevertSnapshot(ctx, "c"))
	check(3, 1, 2, 3)
	layers(3)
	must(m.DeleteSnapshot(ctx, "a"))
	check(3, 1, 2, 3)
	must(m.DeleteSnapshot(ctx, "c"))
	check(3, 1, 2, 3)
	layers(1)
	if ds, _ := m.Drives(ctx); ds[0].Path != base {
		t.Errorf("the disk is %s", ds[0].Path)
	}
	must(m.Delete(ctx, true))
	if !exists(base) || exists(h.dir(m.Name())) {
		t.Error("the user's disk is gone or the directory is left")
	}
}

func TestEmptyVars(t *testing.T) {
	b := emptyVars()
	var sum uint16
	for i := 0; i < 0x48; i += 2 {
		sum += uint16(b[i]) | uint16(b[i+1])<<8
	}
	if len(b) != varsSize || sum != 0 {
		t.Errorf("%d bytes, checksum %#x", len(b), sum)
	}
	// As the firmware writes it.
	if b[0x32] != 0xaf || b[0x33] != 0xb8 {
		t.Errorf("checksum field % x", b[0x32:0x34])
	}
}

// TestBoot boots VMKIT_TEST_PE, an ISO of package winpe with virtio drivers.
// VMKIT_TEST_TRANSPORT, _BUS and _ACCEL select what it uses.
func TestBoot(t *testing.T) {
	pe := os.Getenv("VMKIT_TEST_PE")
	if pe == "" {
		t.Skip("VMKIT_TEST_PE is not set")
	}
	h := newHost(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	bus := os.Getenv("VMKIT_TEST_BUS")
	caps, err := h.Capabilities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%+v", caps)
	var kinds []transport.Kind
	if k := os.Getenv("VMKIT_TEST_TRANSPORT"); k != "" {
		kinds = append(kinds, transport.Kind(k))
	}
	m, err := h.Create(ctx, vm.Spec{Name: "boot", MemoryMB: 1536, Network: "user", TPM: caps.TPM, Transports: kinds, Options: map[string]string{"disk-bus": bus},
		Drives: []vm.DriveSpec{{Kind: vm.CDROM, Path: pe}, {Kind: vm.Disk, Size: 1 << 30}}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Delete(ctx, true)
	start := time.Now()
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.PowerOff(ctx)
	if err := m.Delete(ctx, true); !errors.Is(err, vm.ErrInvalidState) {
		t.Errorf("deleting a running machine: %v", err)
	}
	if err := m.(vm.Keyboard).TypeText(ctx, "aB\n"); err != nil {
		t.Error(err)
	}
	d, err := m.Agent(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	c, err := agent.Wait(ctx, d)
	if img, serr := m.(vm.Screenshotter).Screenshot(ctx); serr != nil {
		t.Error(serr)
	} else {
		t.Logf("screen %v", img.Bounds())
	}
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	t.Logf("agent after %s: %+v", time.Since(start), c.Initial())
	for i := c.Initial(); !i.PEReady; {
		time.Sleep(time.Second)
		n, err := c.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		i = *n
	}
	c.PutBytes(ctx, []byte("list disk\r\n"), `X:\d.txt`)
	out, err := c.Cmd(ctx, `diskpart /s X:\d.txt`)
	t.Logf("%s %v", out, err)
	// A CD drive can be changed while the machine runs.
	if err := m.DetachDrive(ctx, "drive0"); err != nil {
		t.Error(err)
	}
	if _, err := m.AttachDrive(ctx, vm.DriveSpec{Kind: vm.CDROM, Path: pe}); err != nil {
		t.Error(err)
	}
	if err := c.Shutdown(ctx, false, false); err != nil {
		t.Error(err)
	}
	if err := vm.WaitState(ctx, m, vm.Off); err != nil {
		t.Error(err)
	}
}
