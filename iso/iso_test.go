package iso

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
)

func TestRoundTrip(t *testing.T) {
	b := &Builder{Label: "TEST", EFIBoot: "efi/boot.bin"}
	want := map[string][]byte{"efi/boot.bin": bytes.Repeat([]byte{7}, 3000), "empty.txt": {}, "a/b/c/깊은 파일.txt": []byte("hi")}
	for i := 0; i < 200; i++ { // directories longer than one sector
		want[fmt.Sprintf("many/File number %03d.dat", i)] = bytes.Repeat([]byte{byte(i)}, i*37)
	}
	for n, d := range want {
		b.AddBytes(n, d)
	}
	p := filepath.Join(t.TempDir(), "t.iso")
	if err := b.WriteFile(p); err != nil {
		t.Fatal(err)
	}
	i, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	if i.Kind() != "joliet" {
		t.Errorf("kind %s", i.Kind())
	}
	n := 0
	fs.WalkDir(i, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			t.Error(p, err)
		} else if !d.IsDir() {
			n++
		}
		return nil
	})
	if n != len(want) {
		t.Errorf("%d files, want %d", n, len(want))
	}
	for name, d := range want {
		got, err := fs.ReadFile(i, name)
		if err != nil || !bytes.Equal(got, d) {
			t.Errorf("%s: %d bytes, want %d (%v)", name, len(got), len(d), err)
		}
	}
	if _, err := i.Stat("EFI/BOOT.BIN"); err != nil {
		t.Error("case-insensitive lookup:", err)
	}
	sub, err := fs.Sub(i, "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := fstest.TestFS(sub, "b/c/깊은 파일.txt"); err != nil {
		t.Error(err)
	}
}

// VMKIT_TEST_ISO is a Windows installation ISO.
func TestWindowsMedia(t *testing.T) {
	p := os.Getenv("VMKIT_TEST_ISO")
	if p == "" {
		t.Skip("VMKIT_TEST_ISO is not set")
	}
	i, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	for _, n := range []string{"sources/boot.wim", "efi/microsoft/boot/efisys_noprompt.bin", "boot/boot.sdi"} {
		st, err := i.Stat(n)
		if err != nil {
			t.Error(err)
			continue
		}
		t.Log(i.Kind(), n, st.Size(), st.ModTime())
	}
}
