// Package host opens a hypervisor backend by name.
package host

import (
	"fmt"
	"runtime"

	"github.com/jc-lab/vmkit/vm"
	"github.com/jc-lab/vmkit/vm/qemu"
)

// Config selects and sets up a backend.
type Config struct {
	// Driver is "hyperv" or "qemu"; empty means the system's own.
	Driver string `json:"driver,omitempty"`
	// StorageDir holds the machines.
	StorageDir string `json:"storageDir,omitempty"`
	// QEMU has the paths of QEMU's programs and firmware.
	QEMU qemu.Config `json:"qemu,omitzero"`
}

// Open connects to the hypervisor.
func Open(c Config) (vm.Host, error) {
	d := c.Driver
	if d == "" {
		if d = "qemu"; runtime.GOOS == "windows" {
			d = "hyperv"
		}
	}
	switch d {
	case "hyperv":
		return openHyperV(c)
	case "qemu":
		q := c.QEMU
		if q.StorageDir == "" {
			q.StorageDir = c.StorageDir
		}
		return qemu.New(q)
	}
	return nil, fmt.Errorf("unknown driver %q (hyperv or qemu)", d)
}
