package winpe

import (
	"os"
	"strings"
	"testing"

	"github.com/jc-lab/vmkit/iso"
	"github.com/jc-lab/vmkit/wim"
)

// TestBuild needs VMKIT_TEST_ISO (a Windows ISO) and VMKIT_TEST_AGENT.
// VMKIT_TEST_VIRTIO adds drivers and VMKIT_TEST_KEEP keeps the result.
func TestBuild(t *testing.T) {
	src, agent := os.Getenv("VMKIT_TEST_ISO"), os.Getenv("VMKIT_TEST_AGENT")
	if src == "" || agent == "" {
		t.Skip("VMKIT_TEST_ISO and VMKIT_TEST_AGENT are not set")
	}
	dst := os.Getenv("VMKIT_TEST_KEEP")
	if dst == "" {
		dst = t.TempDir() + "/pe.iso"
	}
	o := Options{WindowsISO: src, Agent: agent, VirtioISO: os.Getenv("VMKIT_TEST_VIRTIO"), TempDir: t.TempDir()}
	if err := Build(o, dst); err != nil {
		t.Fatal(err)
	}
	m, err := iso.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	f, err := m.OpenFile("sources/boot.wim")
	if err != nil {
		t.Fatal(err)
	}
	w, err := wim.New(f)
	if err != nil {
		t.Fatal(err)
	}
	img, err := w.Image(w.BootIndex())
	if err != nil {
		t.Fatal(err)
	}
	ini, err := img.ReadFile("Windows/System32/winpeshl.ini")
	if err != nil || !strings.Contains(string(ini), "vmkit-agent.exe, pe") {
		t.Errorf("winpeshl.ini = %q, %v", ini, err)
	}
	if o.VirtioISO != "" && !img.Exists("vmkit/drivers/00-vioserial/vioser.inf") {
		t.Error("vioserial is missing")
	}
}
