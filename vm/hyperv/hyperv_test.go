//go:build windows

package hyperv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jc-lab/vmkit/agent"
	"github.com/jc-lab/vmkit/internal/wmi"
	"github.com/jc-lab/vmkit/vm"
	"golang.org/x/sys/windows"
)

// TestMachine creates and deletes a machine. It needs administrator rights,
// Hyper-V and VMKIT_TEST_HYPERV, a directory for the machine. With
// VMKIT_TEST_PE (an ISO of package winpe) it also boots it.
func TestMachine(t *testing.T) {
	dir := os.Getenv("VMKIT_TEST_HYPERV")
	if dir == "" {
		t.Skip("VMKIT_TEST_HYPERV is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	h, err := New(Config{StorageDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	pe := os.Getenv("VMKIT_TEST_PE")
	s := vm.Spec{Name: "vmkit-test 'a' $x", MemoryMB: 2048, TPM: true, Drives: []vm.DriveSpec{{Kind: vm.Disk, Size: 1 << 30}, {Kind: vm.CDROM, Path: pe}},
		Network: os.Getenv("VMKIT_TEST_SWITCH")}
	mm, err := h.Create(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	m := mm.(*Machine)
	check := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	defer func() {
		check("power off", m.PowerOff(ctx))
		check("delete", m.Delete(ctx, true))
		if _, err := os.Stat(filepath.Join(dir, s.Name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the directory is left: %v", err)
		}
		if _, err := m.Info(ctx); !errors.Is(err, vm.ErrNotFound) {
			t.Errorf("after deletion: %v", err)
		}
	}()
	if _, err := h.Create(ctx, s); err == nil {
		t.Error("a second machine of the same name was created")
	}
	i, err := m.Info(ctx)
	if err != nil || i.State != vm.Off || !i.Managed || i.MemoryMB != 2048 {
		t.Errorf("info %+v, %v", i, err)
	}
	ds, err := m.Drives(ctx)
	if err != nil || len(ds) != 2 || ds[0].Kind != vm.Disk || ds[1].Kind != vm.CDROM {
		t.Fatalf("drives %+v, %v", ds, err)
	}
	for _, d := range []vm.Drive{ds[0], ds[1]} {
		check("boot order", m.SetBootOrder(ctx, d.ID))
		check("boot order", m.with(ctx, anyway, "read", func(t2 target) error {
			f, err := findDrive(t2.set, d.ID)
			if o := t2.set.Strings("BootSourceOrder"); err == nil && (len(o) < 2 || instanceID(o[0]) != f.dev.String("InstanceID")+`\B`) {
				t.Errorf("%s is not first: %v", d.ID, o)
			}
			return err
		}))
	}
	for _, n := range []string{"one", "two"} {
		_, err = m.CreateSnapshot(ctx, n)
		check("snapshot", err)
	}
	check("revert", m.RevertSnapshot(ctx, "one"))
	sn, err := m.Snapshots(ctx)
	if err != nil || len(sn) != 2 || !sn[0].Current || sn[1].Parent != sn[0].ID {
		t.Errorf("snapshots %+v, %v", sn, err)
	}
	if len(sn) == 2 && (len(sn[0].Disks) != 1 || len(sn[1].Disks) != 1 || sn[0].Disks[0] == sn[1].Disks[0]) {
		t.Errorf("disks of the snapshots: %+v", sn)
	}
	if err := m.RevertSnapshot(ctx, "none"); !errors.Is(err, vm.ErrNotFound) {
		t.Errorf("revert to a missing snapshot: %v", err)
	}
	if m.RenameSnapshot(ctx, "two", "ONE") == nil {
		t.Error("two snapshots got the same name")
	}
	check("rename snapshot", m.RenameSnapshot(ctx, "two", "2 $x"))
	check("delete snapshot", m.DeleteSnapshot(ctx, "2 $x"))
	check("delete snapshot", m.DeleteSnapshot(ctx, "one"))
	if ds, err := m.Drives(ctx); err != nil || filepath.Ext(ds[0].Path) != ".vhdx" {
		t.Errorf("after merging: %+v, %v", ds, err)
	}
	if pe == "" {
		return
	}
	start := time.Now()
	check("start", m.Start(ctx))
	d, _ := m.Agent(ctx, "")
	wait, stop := context.WithTimeout(ctx, 60*time.Second)
	defer stop()
	c, err := agent.Wait(wait, d)
	img, serr := m.Screenshot(ctx)
	check("screenshot", serr)
	if img != nil {
		t.Logf("screen %v", img.Bounds())
	}
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	t.Logf("agent after %s: %+v", time.Since(start).Round(time.Millisecond), c.Initial())
	out, err := c.Cmd(ctx, `type X:\vmkit\agent.log`)
	t.Logf("%s%v", out, err)
	check("type", m.TypeText(ctx, "hello"))
	check("keys", m.PressKeys(ctx, "shift", "a"))
	small, err := m.Thumbnail(ctx, 320, 240)
	check("thumbnail", err)
	if small != nil && small.Bounds().Dx() != 320 {
		t.Errorf("thumbnail %v", small.Bounds())
	}
	info, err := m.GuestInfo(ctx)
	t.Logf("guest information %v, %v", info, err)
	if n, err := m.Restarts(ctx, start); err != nil || n != 0 {
		t.Errorf("restarts %d, %v", n, err)
	}
	_, err = m.Events(ctx, start.Add(-time.Hour), time.Now())
	check("events", err)
	check("eject", m.DetachDrive(ctx, ds[1].ID))
	if _, err := m.AttachDrive(ctx, vm.DriveSpec{Kind: vm.CDROM, Path: pe}); err != nil {
		t.Errorf("insert: %v", err)
	}
}

// TestGeneration1 uses an own directory and IDE.
func TestGeneration1(t *testing.T) {
	base := os.Getenv("VMKIT_TEST_HYPERV")
	if base == "" {
		t.Skip("VMKIT_TEST_HYPERV is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	dir := filepath.Join(base, "gen1")
	keep := filepath.Join(dir, "mine.txt")
	iso := filepath.Join(base, "empty.iso")
	os.MkdirAll(dir, 0o755)
	defer os.RemoveAll(dir)
	defer os.Remove(iso)
	for _, p := range []string{keep, iso} {
		if err := os.WriteFile(p, make([]byte, 1<<20), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bad := vm.Spec{Name: "vmkit-test-1", Network: "no such switch", Drives: []vm.DriveSpec{{Kind: vm.Disk, Size: 1 << 30}}, Options: map[string]string{"dir": dir}}
	if _, err := h.Create(ctx, bad); err == nil {
		t.Fatal("created with a missing switch")
	} else if l, _ := filepath.Glob(filepath.Join(dir, "*.vhdx")); len(l) > 0 {
		t.Errorf("%v left: %v", err, l)
	}
	mm, err := h.Create(ctx, vm.Spec{Name: "vmkit-test-1", MemoryMB: 512, Options: map[string]string{"generation": "1", "dir": dir},
		Drives: []vm.DriveSpec{{Kind: vm.Disk, Size: 1 << 30}}})
	if err != nil {
		t.Fatal(err)
	}
	m := mm.(*Machine)
	defer func() {
		if err := m.PowerOff(ctx); err != nil {
			t.Error(err)
		}
		if err := m.Delete(ctx, true); err != nil {
			t.Error(err)
		}
		for _, p := range []string{keep, filepath.Join(dir, "disk0.vhdx")} {
			if _, err := os.Stat(p); err != nil {
				t.Errorf("a file of the own directory is gone: %v", err)
			}
		}
	}()
	d, err := m.AttachDrive(ctx, vm.DriveSpec{Kind: vm.CDROM, Path: iso})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	i, err := m.Info(ctx)
	t.Logf("%+v, %v", i, err)
	if err := m.DetachDrive(ctx, d.ID); err != nil { // the empty drive stays
		t.Error(err)
	}
	ds, err := m.Drives(ctx)
	if err != nil || len(ds) != 2 || ds[0].ID != "ide:0:0" || ds[1].ID != "ide:1:0" || ds[1].Path != "" {
		t.Errorf("drives %+v, %v", ds, err)
	}
	if d, err = m.AttachDrive(ctx, vm.DriveSpec{Kind: vm.CDROM, Path: iso}); err != nil || d.ID != "ide:1:0" {
		t.Errorf("insert %+v, %v", d, err)
	}
}

// TestKeyProtector makes a guardian, as on a computer where Hyper-V has none.
func TestKeyProtector(t *testing.T) {
	if os.Getenv("VMKIT_TEST_HYPERV") == "" {
		t.Skip("VMKIT_TEST_HYPERV is not set")
	}
	ctx := context.Background()
	name := fmt.Sprintf("vmkit-test-%d", time.Now().UnixNano())
	defer func() {
		err := wmi.Do(ctx, `root\Microsoft\Windows\Hgs`, func(c *wmi.Conn) error {
			o, err := c.Get("MSFT_HgsGuardian")
			if err == nil {
				_, err = o.Call("Remove", map[string]any{"Name": name})
			}
			return err
		})
		if err != nil {
			t.Errorf("remove %s: %v", name, err)
		}
	}()
	for _, what := range []string{"new", "existing"} {
		if k, err := keyProtector(ctx, name); err != nil || len(k) < 1000 {
			t.Errorf("%s guardian: %d bytes, %v", what, len(k), err)
		}
	}
}

// TestEvents compares with what the logs have without a filter for a machine.
func TestEvents(t *testing.T) {
	l, err := readEvents(context.Background(), []string{workerLog, managementLog}, "*[System[TimeCreated[@SystemTime>='"+eventTime(time.Now().Add(-240*time.Hour))+"']]]", "")
	if errors.Is(err, windows.ERROR_EVT_CHANNEL_NOT_FOUND) {
		t.Skip("there are no logs of Hyper-V")
	}
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range l {
		if e.message == "" || e.message == e.xml || e.System.EventID == 0 || e.System.TimeCreated.SystemTime.IsZero() {
			t.Fatalf("%+v", e)
		}
		if i == len(l)-1 {
			t.Logf("%d events, the last: %d %s %s", len(l), e.System.EventID, e.System.TimeCreated.SystemTime, e.message)
		}
	}
}

func TestParseTime(t *testing.T) {
	got, err := parseTime("20261224150405.123456+540")
	if want := time.Date(2026, 12, 24, 6, 4, 5, 123456000, time.UTC); err != nil || !got.Equal(want) {
		t.Errorf("%v, %v", got, err)
	}
	if _, err := parseTime("x"); err == nil {
		t.Error("a wrong time was accepted")
	}
}

// TestCancelledCreate must leave nothing, whenever the context ends.
func TestCancelledCreate(t *testing.T) {
	base := os.Getenv("VMKIT_TEST_HYPERV")
	if base == "" {
		t.Skip("VMKIT_TEST_HYPERV is not set")
	}
	h, err := New(Config{StorageDir: base})
	if err != nil {
		t.Fatal(err)
	}
	s := vm.Spec{Name: "vmkit-test-cancel", MemoryMB: 512, TPM: true, Drives: []vm.DriveSpec{{Kind: vm.Disk, Size: 1 << 30}}}
	stopped := 0
	for d := 150 * time.Millisecond; d < 1500*time.Millisecond; d += 150 * time.Millisecond {
		ctx, cancel := context.WithTimeout(context.Background(), d)
		m, err := h.Create(ctx, s)
		cancel()
		if err == nil {
			if err := m.Delete(context.Background(), true); err != nil {
				t.Fatal(err)
			}
			continue
		}
		stopped++
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("after %s: %v", d, err)
		}
		if _, err := h.Get(context.Background(), s.Name); !errors.Is(err, vm.ErrNotFound) {
			t.Fatalf("after %s a machine is left: %v", d, err)
		}
		if l, _ := filepath.Glob(filepath.Join(base, s.Name, "*.vhdx")); len(l) > 0 {
			t.Fatalf("after %s: %v left", d, l)
		}
	}
	t.Logf("cancelled %d times", stopped)
}
