package qemu

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// Firmware is a UEFI build: the code and the template of its variables.
// Without a template, machines start with empty variables.
type Firmware struct {
	Code string `json:"code"`
	Vars string `json:"vars,omitempty"`
}

// Places of OVMF on systems without descriptions for QEMU.
var plainFirmware = []Firmware{
	{"/usr/share/OVMF/OVMF_CODE_4M.fd", "/usr/share/OVMF/OVMF_VARS_4M.fd"},
	{"/usr/share/OVMF/OVMF_CODE.fd", "/usr/share/OVMF/OVMF_VARS.fd"},
	{"/usr/share/edk2/ovmf/OVMF_CODE.fd", "/usr/share/edk2/ovmf/OVMF_VARS.fd"},
	{"/usr/share/edk2/x64/OVMF_CODE.4m.fd", "/usr/share/edk2/x64/OVMF_VARS.4m.fd"},
	{"/usr/share/pve-edk2-firmware/OVMF_CODE_4M.fd", "/usr/share/pve-edk2-firmware/OVMF_VARS_4M.fd"},
}

// The same with Secure Boot and Microsoft's keys.
var secureFirmware = []Firmware{
	{"/usr/share/OVMF/OVMF_CODE_4M.secboot.fd", "/usr/share/OVMF/OVMF_VARS_4M.ms.fd"},
	{"/usr/share/edk2/ovmf/OVMF_CODE.secboot.fd", "/usr/share/edk2/ovmf/OVMF_VARS.secboot.fd"},
	{"/usr/share/pve-edk2-firmware/OVMF_CODE_4M.secboot.fd", "/usr/share/pve-edk2-firmware/OVMF_VARS_4M.ms.fd"},
}

func (h *Host) firmware(secure bool) (Firmware, error) {
	set, list := h.cfg.Firmware, plainFirmware
	if secure {
		set, list = h.cfg.SecureFirmware, secureFirmware
	}
	if set.Code != "" {
		return set, nil
	}
	dirs := []string{"/etc/qemu/firmware", "/usr/share/qemu/firmware"}
	if runtime.GOOS == "windows" {
		dirs = []string{filepath.Join(filepath.Dir(h.cfg.Binary), "share", "firmware")}
	}
	if f, ok := describedFirmware(dirs, secure); ok {
		return f, nil
	}
	for _, f := range list {
		if exists(f.Code) && exists(f.Vars) {
			return f, nil
		}
	}
	if secure {
		return Firmware{}, errors.New("no UEFI firmware with Secure Boot and Microsoft's keys found; install OVMF or set it in the configuration")
	}
	return Firmware{}, errors.New("no UEFI firmware found; install OVMF or set it in the configuration")
}

// describedFirmware reads QEMU's firmware descriptions (docs/interop/
// firmware.json). Files in earlier directories replace those with the same
// name in later ones; the names order them.
func describedFirmware(dirs []string, secure bool) (Firmware, bool) {
	files := map[string]string{}
	for _, d := range dirs {
		es, _ := filepath.Glob(filepath.Join(d, "*.json"))
		for _, p := range es {
			if _, ok := files[filepath.Base(p)]; !ok {
				files[filepath.Base(p)] = p
			}
		}
	}
	var names []string
	for n := range files {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		b, err := os.ReadFile(files[n])
		if err != nil {
			continue
		}
		type file struct{ Filename, Format string }
		var d struct {
			Types   []string `json:"interface-types"`
			Mapping struct {
				Device, Mode string
				Executable   file
				NVRAM        file `json:"nvram-template"`
			}
			Targets []struct {
				Architecture string
				Machines     []string
			}
			Features []string
		}
		if json.Unmarshal(b, &d) != nil || !slices.Contains(d.Types, "uefi") || d.Mapping.Device != "flash" ||
			(d.Mapping.Mode != "" && d.Mapping.Mode != "split") || d.Mapping.Executable.Format != "raw" || d.Mapping.NVRAM.Format != "raw" {
			continue
		}
		q35 := false
		for _, t := range d.Targets {
			for _, m := range t.Machines {
				q35 = q35 || t.Architecture == "x86_64" && strings.HasPrefix(m, "pc-q35-")
			}
		}
		keys, smm := slices.Contains(d.Features, "enrolled-keys"), slices.Contains(d.Features, "requires-smm")
		if !q35 || secure != keys || !secure && smm {
			continue
		}
		// A relocated QEMU describes the paths of its build; the files are
		// next to the descriptions' directory.
		find := func(p string) string {
			if !exists(p) {
				p = filepath.Join(filepath.Dir(filepath.Dir(files[n])), filepath.Base(filepath.FromSlash(p)))
			}
			if !exists(p) {
				return ""
			}
			return p
		}
		f := Firmware{Code: find(d.Mapping.Executable.Filename), Vars: find(d.Mapping.NVRAM.Filename)}
		if f.Code != "" && (f.Vars != "" || !secure) {
			return f, true
		}
	}
	return Firmware{}, false
}

// makeVars creates the variables of a machine from the template, or empty
// ones for a firmware of 4 MiB.
func (f Firmware) makeVars(dst string) error {
	if f.Vars != "" {
		return copyFile(f.Vars, dst)
	}
	st, err := os.Stat(f.Code)
	if err != nil {
		return err
	}
	if st.Size() != 4<<20-varsSize {
		return fmt.Errorf("%s is not a firmware of 4 MiB; set the template of its variables", f.Code)
	}
	return os.WriteFile(dst, emptyVars(), 0o600)
}

const varsSize = 0x84000

// emptyVars formats an empty variable store as OVMF of 4 MiB expects it: a
// firmware volume with the variables, the event log, and the working and
// spare blocks of fault tolerant writes.
func emptyVars() []byte {
	b := bytes.Repeat([]byte{0xff}, varsSize)
	le := binary.LittleEndian
	hex := func(s string) []byte {
		v, err := hex.DecodeString(s)
		if err != nil {
			panic(err)
		}
		return v
	}
	// EFI_FIRMWARE_VOLUME_HEADER
	h := b[:0x48]
	clear(h)
	copy(h[0x10:], hex("8d2bf1ff96768b4ca9852747075b4f50")) // gEfiSystemNvDataFvGuid
	le.PutUint64(h[0x20:], varsSize)
	copy(h[0x28:], "_FVH")
	le.PutUint32(h[0x2c:], 0x4feff) // attributes
	le.PutUint16(h[0x30:], 0x48)    // header length
	h[0x37] = 2                     // revision
	le.PutUint32(h[0x38:], varsSize/0x1000)
	le.PutUint32(h[0x3c:], 0x1000)
	var sum uint16
	for i := 0; i < len(h); i += 2 {
		sum += le.Uint16(h[i:])
	}
	le.PutUint16(h[0x32:], -sum)
	// VARIABLE_STORE_HEADER
	v := b[0x48:0x64]
	clear(v)
	copy(v, hex("782cf3aa7b949a43a1802e144ec37792")) // gEfiAuthenticatedVariableGuid
	le.PutUint32(v[0x10:], 0x40000-0x48)
	v[0x14], v[0x15] = 0x5a, 0xfe // formatted, healthy
	// EFI_FAULT_TOLERANT_WORKING_BLOCK_HEADER
	w := b[0x41000:]
	copy(w, hex("2b29589e687c7d49a0ce6500fd9f1b95")) // gEdkiiWorkingBlockSignatureGuid
	copy(w[0x10:], hex("2caf2c64feffffff"))          // CRC of the header, state
	le.PutUint64(w[0x18:], 0x1000-0x20)
	return b
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }
