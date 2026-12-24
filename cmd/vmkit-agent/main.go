// Command vmkit-agent runs in a guest and serves the host's vmkit.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"

	"github.com/jc-lab/vmkit/agent"
	"github.com/jc-lab/vmkit/transport"
)

const usage = `vmkit-agent serves the host's vmkit.

Usage:
  vmkit-agent run [-transport hvsock,vsock,virtio-serial]
        listen until interrupted
  vmkit-agent install [-transport ...]
        install and start the Windows service
  vmkit-agent uninstall
        remove the Windows service
  vmkit-agent pe
        initialize Windows PE, load its drivers and listen (winpeshl.ini)
  vmkit-agent version
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "vmkit-agent:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd := ""
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	list := fs.String("transport", "", "channels to listen on, separated by commas (default: all)")
	switch cmd {
	case "run", "service", "install", "uninstall", "pe", "version":
		fs.Parse(args)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	kinds, err := parseKinds(*list)
	if err != nil {
		return err
	}
	switch cmd {
	case "version":
		fmt.Println(agent.Version)
		return nil
	case "run":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		s := &agent.Server{Transports: kinds, Logf: func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }}
		s.Run(ctx)
		return nil
	}
	return platform(cmd, kinds, *list)
}

func parseKinds(list string) ([]transport.Kind, error) {
	var out []transport.Kind
	for s := range strings.SplitSeq(list, ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		k, err := transport.ParseKind(s)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, nil
}
