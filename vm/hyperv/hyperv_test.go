//go:build windows

package hyperv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jc-lab/vmkit/agent"
	"github.com/jc-lab/vmkit/vm"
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
	check("boot order", m.SetBootOrder(ctx, ds[1].ID))
	for _, n := range []string{"one", "two"} {
		_, err = m.CreateSnapshot(ctx, n)
		check("snapshot", err)
	}
	check("revert", m.RevertSnapshot(ctx, "one"))
	sn, err := m.Snapshots(ctx)
	if err != nil || len(sn) != 2 || !sn[0].Current || sn[1].Parent != sn[0].ID {
		t.Errorf("snapshots %+v, %v", sn, err)
	}
	check("delete snapshot", m.DeleteSnapshot(ctx, "two"))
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
	check("eject", m.DetachDrive(ctx, ds[1].ID))
	if _, err := m.AttachDrive(ctx, vm.DriveSpec{Kind: vm.CDROM, Path: pe}); err != nil {
		t.Errorf("insert: %v", err)
	}
}
