package wim_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jc-lab/vmkit/iso"
	"github.com/jc-lab/vmkit/wim"
)

// VMKIT_TEST_ISO is a Windows installation ISO; its boot.wim is edited in a
// temporary folder.
func TestEditBootWIM(t *testing.T) {
	p := os.Getenv("VMKIT_TEST_ISO")
	if p == "" {
		t.Skip("VMKIT_TEST_ISO is not set")
	}
	i, err := iso.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	src, err := i.OpenFile("sources/boot.wim")
	if err != nil {
		t.Fatal(err)
	}
	w, err := wim.New(src)
	if err != nil {
		t.Fatal(err)
	}
	infos, err := w.Images()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("boot index %d, images %+v", w.BootIndex(), infos)
	orig, err := w.Image(w.BootIndex())
	if err != nil {
		t.Fatal(err)
	}
	ini, err := orig.ReadFile(`Windows\System32\drivers\etc\hosts`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ini), "Microsoft") {
		t.Errorf("hosts: %q", ini)
	}

	out := filepath.Join(t.TempDir(), "boot.wim")
	big := bytes.Repeat([]byte("vmkit "), 100000)
	err = wim.EditReader(src, src.Size(), out, 0, []wim.Change{
		{Path: `new\dir\big.bin`, Data: big},
		{Path: "Windows/System32/winpeshl.ini", Data: []byte("[LaunchApps]\r\n")},
		{Path: `Windows\System32\drivers\etc\hosts`, Delete: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	e, err := wim.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	img, err := e.Image(e.BootIndex())
	if err != nil {
		t.Fatal(err)
	}
	if b, err := img.ReadFile("NEW/dir/BIG.bin"); err != nil || !bytes.Equal(b, big) {
		t.Errorf("added file: %d bytes, %v", len(b), err)
	}
	if b, err := img.ReadFile(`windows\system32\winpeshl.ini`); err != nil || string(b) != "[LaunchApps]\r\n" {
		t.Errorf("replaced file: %q %v", b, err)
	}
	if img.Exists(`Windows\System32\drivers\etc\hosts`) {
		t.Error("deleted file still exists")
	}
	if a, _ := orig.List(`Windows\System32`); len(a) < 100 {
		t.Errorf("only %d entries in System32", len(a))
	}
	if keep := os.Getenv("VMKIT_TEST_KEEP"); keep != "" { // for a check with DISM
		b, _ := os.ReadFile(out)
		os.WriteFile(keep, b, 0o644)
	}
}
