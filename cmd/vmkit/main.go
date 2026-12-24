// Command vmkit creates and controls virtual machines, works inside them and
// edits their disks. Every command is a thin layer over the library.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jc-lab/vmkit/agent"
	"github.com/jc-lab/vmkit/host"
	"github.com/jc-lab/vmkit/transport"
	"github.com/jc-lab/vmkit/vm"
)

// app has what the commands share.
type app struct {
	cfg       fileConfig
	cfgPath   string
	json      bool
	timeout   time.Duration
	transport string
	ntfs      string
	host      vm.Host
}

// fileConfig is the configuration file, vmkit.json.
type fileConfig struct {
	host.Config
	// Defaults of the commands.
	Agent      string `json:"agent,omitempty"`      // vmkit-agent.exe for guests
	WindowsISO string `json:"windowsISO,omitempty"` // boot files and WinPE
	BootWIM    string `json:"bootWIM,omitempty"`    // another WinPE
	VirtioISO  string `json:"virtioISO,omitempty"`
	Network    string `json:"network,omitempty"`
	Transport  string `json:"transport,omitempty"`
	NTFS       string `json:"ntfs,omitempty"` // driver to mount NTFS on Linux
}

// exitCode ends the program with the code of a command in the guest.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit code %d", int(e)) }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a := &app{}
	err := a.root().ExecuteContext(ctx)
	if a.host != nil {
		a.host.Close()
	}
	var code exitCode
	switch {
	case errors.As(err, &code):
		os.Exit(int(code))
	case err != nil:
		fmt.Fprintln(os.Stderr, "vmkit:", err)
		os.Exit(1)
	}
}

func (a *app) root() *cobra.Command {
	var driver, storage string
	c := &cobra.Command{
		Use: "vmkit", Short: "Create virtual machines, work inside them and edit their disks",
		SilenceUsage: true, SilenceErrors: true,
		PersistentPreRunE: func(c *cobra.Command, _ []string) error {
			if err := a.loadConfig(); err != nil {
				return err
			}
			if driver != "" {
				a.cfg.Driver = driver
			}
			if storage != "" {
				a.cfg.StorageDir = storage
			}
			if a.transport == "" {
				a.transport = a.cfg.Transport
			}
			if a.timeout > 0 {
				ctx, cancel := context.WithTimeout(c.Context(), a.timeout)
				context.AfterFunc(ctx, cancel)
				c.SetContext(ctx)
			}
			return nil
		},
	}
	f := c.PersistentFlags()
	f.StringVar(&a.cfgPath, "config", "", "configuration file (default: vmkit.json here, or in the user's configuration directory)")
	f.StringVar(&driver, "driver", "", "hypervisor: hyperv or qemu")
	f.StringVar(&storage, "storage", "", "directory of the machines")
	f.BoolVar(&a.json, "json", false, "print results as JSON")
	f.DurationVar(&a.timeout, "timeout", 0, "give up after this time, for example 90s")
	f.StringVar(&a.transport, "transport", "", "channel to the agent: hvsock, vsock or virtio-serial")
	c.AddCommand(a.vmCommands()...)
	c.AddCommand(a.guestCommands()...)
	c.AddCommand(a.peCommand(), a.installCommand(), a.imagesCommand(), a.agentCommand(), a.diskCommand())
	return c
}

func (a *app) loadConfig() error {
	path := a.cfgPath
	if path == "" {
		if path = "vmkit.json"; !fileExists(path) {
			d, err := os.UserConfigDir()
			if err != nil {
				return nil
			}
			if path = filepath.Join(d, "vmkit", "vmkit.json"); !fileExists(path) {
				return nil
			}
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &a.cfg); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func (a *app) open() (vm.Host, error) {
	if a.host != nil {
		return a.host, nil
	}
	if a.cfg.StorageDir == "" && a.cfg.Driver == "qemu" {
		d, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		a.cfg.StorageDir = filepath.Join(d, "vmkit")
	}
	h, err := host.Open(a.cfg.Config)
	a.host = h
	return h, err
}

func (a *app) machine(ctx context.Context, name string) (vm.Machine, error) {
	h, err := a.open()
	if err != nil {
		return nil, err
	}
	return h.Get(ctx, name)
}

// connect waits for the agent of a machine.
func (a *app) connect(ctx context.Context, name string, wait time.Duration) (*agent.Client, error) {
	m, err := a.machine(ctx, name)
	if err != nil {
		return nil, err
	}
	d, err := m.Agent(ctx, transport.Kind(a.transport))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	return agent.Wait(ctx, d)
}

// print writes v as JSON, or calls text.
func (a *app) print(v any, text func(w io.Writer)) error {
	if a.json {
		e := json.NewEncoder(os.Stdout)
		e.SetIndent("", "  ")
		return e.Encode(v)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	text(w)
	return w.Flush()
}

func row(w io.Writer, cells ...any) {
	var s []string
	for _, c := range cells {
		s = append(s, fmt.Sprint(c))
	}
	fmt.Fprintln(w, strings.Join(s, "\t"))
}
