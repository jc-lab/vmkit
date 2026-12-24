package main

import (
	"fmt"

	"github.com/jc-lab/vmkit/transport"
)

func platform(cmd string, _ []transport.Kind, _ string) error {
	return fmt.Errorf("%s: only on Windows; use \"run\" from your init system", cmd)
}
