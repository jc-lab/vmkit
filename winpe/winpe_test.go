package winpe

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jc-lab/vmkit/iso"
	"github.com/jc-lab/vmkit/transport"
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

// An ISO without viosock is good enough for virtio-serial.
func TestVirtioDrivers(t *testing.T) {
	b := &iso.Builder{Label: "virtio-win-old"}
	for _, n := range []string{"vioserial/w11/amd64/vioser.inf", "vioserial/w11/amd64/vioser.pdb", "viostor/w10/amd64/viostor.inf"} {
		b.AddBytes(n, []byte("x"))
	}
	p := filepath.Join(t.TempDir(), "v.iso")
	if err := b.WriteFile(p); err != nil {
		t.Fatal(err)
	}
	files, err := VirtioDrivers(p, "amd64", 26100, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range files {
		names = append(names, f.Name)
	}
	if got := strings.Join(names, " "); got != "00-vioserial/vioser.inf 02-viostor/viostor.inf" {
		t.Errorf("drivers: %s", got)
	}
	for k, want := range map[transport.Kind]string{transport.VirtioSerial: "", transport.VSock: "viosock", transport.HVSock: ""} {
		if got := MissingDriver(k, files); got != want {
			t.Errorf("missing for %s: %q, want %q", k, got, want)
		}
	}
	if _, err := VirtioDrivers(p, "amd64", 26100, []string{"viosock"}); err == nil {
		t.Error("a driver that was asked for may be missing")
	}
	if _, err := VirtioDrivers(p, "arm64", 26100, nil); err == nil {
		t.Error("no driver at all is accepted")
	}
}
