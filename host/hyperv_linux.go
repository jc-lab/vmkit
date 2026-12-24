package host

import (
	"fmt"

	"github.com/jc-lab/vmkit/vm"
)

func openHyperV(Config) (vm.Host, error) {
	return nil, fmt.Errorf("hyperv is only on Windows: %w", vm.ErrNotSupported)
}
