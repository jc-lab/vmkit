package host

import (
	"github.com/jc-lab/vmkit/vm"
	"github.com/jc-lab/vmkit/vm/hyperv"
)

func openHyperV(c Config) (vm.Host, error) {
	return hyperv.New(hyperv.Config{StorageDir: c.StorageDir})
}
