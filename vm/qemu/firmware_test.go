package qemu

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestDescribedFirmware(t *testing.T) {
	share := t.TempDir()
	dir := filepath.Join(share, "firmware")
	os.Mkdir(dir, 0o755)
	add := func(name, base, features string) {
		os.WriteFile(filepath.Join(share, base+"-code.fd"), nil, 0o644)
		os.WriteFile(filepath.Join(share, base+"-vars.fd"), nil, 0o644)
		os.WriteFile(filepath.Join(dir, name), fmt.Appendf(nil, `{"interface-types":["uefi"],"mapping":{"device":"flash",
"executable":{"filename":"/gone/%s-code.fd","format":"raw"},"nvram-template":{"filename":"/gone/%[1]s-vars.fd","format":"raw"}},
"targets":[{"architecture":"x86_64","machines":["pc-q35-*"]}],"features":[%s]}`, base, features), 0o644)
	}
	add("10-smm.json", "smm", `"secure-boot","requires-smm"`)
	add("20-keys.json", "keys", `"secure-boot","requires-smm","enrolled-keys"`)
	add("30-plain.json", "plain", ``)
	os.WriteFile(filepath.Join(dir, "00-broken.json"), []byte("{"), 0o644)
	for secure, want := range map[bool]string{false: "plain", true: "keys"} {
		f, ok := describedFirmware([]string{dir}, secure)
		if !ok || f.Code != filepath.Join(share, want+"-code.fd") || f.Vars != filepath.Join(share, want+"-vars.fd") {
			t.Errorf("secure %v: %+v", secure, f)
		}
	}
}
