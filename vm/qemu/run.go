package qemu

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/jc-lab/vmkit/transport"
	"github.com/jc-lab/vmkit/vm"
)

// buses maps the option "disk-bus" to a device and, for buses without a
// built-in controller, the controller.
var buses = map[string]struct{ device, controller string }{
	"":       {"ide-hd", ""},
	"sata":   {"ide-hd", ""},
	"virtio": {"virtio-blk-pci", ""},
	"nvme":   {"nvme", ""},
	"scsi":   {"scsi-hd", "virtio-scsi-pci,id=vmkit-scsi"},
}

func (m *Machine) accel(c *config) string {
	for _, a := range []string{c.Spec.Options["accel"], m.h.cfg.Accel} {
		if a != "" {
			return a
		}
	}
	if kvmUsable() {
		return "kvm"
	}
	return "tcg"
}

// escape protects a value in QEMU's comma separated options.
func escape(s string) string { return strings.ReplaceAll(s, ",", ",,") }

func (m *Machine) args(c *config) ([]string, error) {
	s, accel := c.Spec, m.accel(c)
	machine, cpu := "q35,accel="+accel, s.Options["cpu"]
	if s.SecureBoot {
		machine += ",smm=on"
	}
	if cpu == "" {
		switch accel {
		case "tcg":
			cpu = "max"
		case "kvm":
			cpu = "host,hv_relaxed,hv_vapic,hv_spinlocks=0x1fff,hv_time"
		default:
			cpu = "host"
		}
		if !s.Nested && accel == "kvm" {
			cpu += ",vmx=off,svm=off"
		}
	}
	rtc := s.Options["rtc"]
	if rtc == "" {
		rtc = "localtime"
	}
	a := []string{"-name", escape(m.name), "-uuid", c.UUID, "-machine", machine, "-cpu", cpu,
		"-smp", strconv.Itoa(s.CPUs), "-m", strconv.Itoa(s.MemoryMB), "-nodefaults", "-display", "none", "-vga", "std",
		"-rtc", "base=" + rtc, "-device", "qemu-xhci", "-device", "usb-tablet",
		"-qmp", "unix:" + escape(m.path("qmp.sock")) + ",server=on,wait=off",
		"-drive", "if=pflash,unit=0,format=raw,readonly=on,file=" + escape(c.Firmware.Code),
		"-drive", "if=pflash,unit=1,format=raw,file=" + escape(m.path("vars.fd"))}
	if s.SecureBoot {
		a = append(a, "-global", "driver=cfi.pflash01,property=secure,value=on")
	}
	bus := buses[s.Options["disk-bus"]]
	if bus.controller != "" {
		a = append(a, "-device", bus.controller)
	}
	port := 0
	sata := func() (string, error) {
		if port++; port > 6 {
			return "", errors.New("more than 6 SATA drives; use another disk-bus")
		}
		return fmt.Sprintf(",bus=ide.%d", port-1), nil
	}
	for i, d := range c.Drives {
		dev, media := bus.device, "disk"
		if d.Kind == vm.CDROM {
			dev, media = "ide-cd", "cdrom,readonly=on"
		}
		opt := "if=none,id=" + d.ID + ",media=" + media
		if d.Path != "" {
			opt += ",file=" + escape(d.Path) + ",format=" + d.Format
		}
		dev += fmt.Sprintf(",id=dev-%s,drive=%s,bootindex=%d", d.ID, d.ID, i)
		switch {
		case strings.HasPrefix(dev, "ide-"):
			b, err := sata()
			if err != nil {
				return nil, err
			}
			dev += b
		case strings.HasPrefix(dev, "nvme"):
			dev += ",serial=" + d.ID
		}
		a = append(a, "-drive", opt, "-device", dev)
	}
	if s.Network != "" {
		n := "bridge,id=net0,br=" + escape(s.Network)
		if s.Network == "user" {
			n = "user,id=net0"
		}
		nic := s.Options["nic"]
		if nic == "" {
			nic = "e1000e"
		}
		a = append(a, "-netdev", n, "-device", nic+",netdev=net0,mac="+c.MAC)
	}
	for _, k := range s.Transports {
		switch k {
		case transport.VirtioSerial:
			a = append(a, "-device", "virtio-serial-pci,id=vmkit-serial",
				"-chardev", "socket,id=vmkit-agent,server=on,wait=off,path="+escape(m.path("agent.sock")),
				"-device", "virtserialport,bus=vmkit-serial.0,chardev=vmkit-agent,name="+transport.PortName)
		case transport.VSock:
			a = append(a, "-device", fmt.Sprintf("vhost-vsock-pci,guest-cid=%d", c.CID))
		}
	}
	if s.TPM {
		a = append(a, "-chardev", "socket,id=vmkit-tpm,path="+escape(m.path("tpm.sock")),
			"-tpmdev", "emulator,id=tpm0,chardev=vmkit-tpm", "-device", "tpm-crb,tpmdev=tpm0")
	}
	return append(a, strings.Fields(s.Options["args"])...), nil
}

func (m *Machine) alive() bool {
	b, err := os.ReadFile(m.path("qemu.pid"))
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	return err == nil && processAlive(pid, m.id)
}

func (m *Machine) startTPM() error {
	if err := os.MkdirAll(m.path("tpm"), 0o700); err != nil {
		return err
	}
	os.Remove(m.path("tpm.sock"))
	// It ends with QEMU's connection (--terminate).
	out, err := exec.Command(m.h.cfg.SWTPM, "socket", "--tpm2", "--daemon", "--terminate",
		"--tpmstate", "dir="+m.path("tpm"), "--ctrl", "type=unixio,path="+m.path("tpm.sock"),
		"--log", "file="+m.path("swtpm.log")).CombinedOutput()
	if err != nil {
		return fmt.Errorf("swtpm: %w: %s", err, out)
	}
	return nil
}

func (m *Machine) Start(ctx context.Context) error {
	return m.locked("start", func(c *config) error {
		switch s, err := m.state(ctx); {
		case err != nil:
			return err
		case s == vm.Paused:
			return m.monitor(ctx, func(q *qmp) error { return q.call("cont", nil, nil) })
		case s != vm.Off:
			return nil
		}
		for _, d := range c.Drives {
			if d.Path != "" && !exists(d.Path) {
				return fmt.Errorf("%s: %w", d.Path, os.ErrNotExist)
			}
		}
		args, err := m.args(c)
		if err != nil {
			return err
		}
		os.Remove(m.path("qmp.sock"))
		os.Remove(m.path("agent.sock"))
		if c.Spec.TPM {
			if err := m.startTPM(); err != nil {
				return err
			}
		}
		log, err := os.Create(m.path("qemu.log"))
		if err != nil {
			return err
		}
		defer log.Close()
		cmd := exec.Command(m.h.cfg.Binary, args...)
		cmd.Stdout, cmd.Stderr, cmd.SysProcAttr = log, log, detached()
		if err := cmd.Start(); err != nil {
			return err
		}
		os.WriteFile(m.path("qemu.pid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)
		ended := make(chan error, 1)
		go func() { ended <- cmd.Wait() }()
		for {
			if q, err := dialQMP(ctx, m.path("qmp.sock")); err == nil {
				q.close()
				return nil
			}
			select {
			case err := <-ended:
				b, _ := os.ReadFile(m.path("qemu.log"))
				return fmt.Errorf("QEMU ended (%v): %s", err, strings.TrimSpace(string(b)))
			case <-ctx.Done():
				cmd.Process.Kill()
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	})
}

// monitor calls f with the monitor of the running machine.
func (m *Machine) monitor(ctx context.Context, f func(*qmp) error) error {
	s, err := m.state(ctx)
	if err != nil {
		return err
	}
	if s == vm.Off {
		return fmt.Errorf("%s: %w", m.name, vm.ErrInvalidState)
	}
	q, err := dialQMP(ctx, m.path("qmp.sock"))
	if err != nil {
		return err
	}
	defer q.close()
	return f(q)
}

func (m *Machine) Shutdown(ctx context.Context) error {
	return m.monitor(ctx, func(q *qmp) error { return q.call("system_powerdown", nil, nil) })
}

func (m *Machine) PowerOff(ctx context.Context) error {
	s, err := m.state(ctx)
	if err != nil || s == vm.Off {
		return err
	}
	// The connection may end before the answer arrives.
	if err := m.monitor(ctx, func(q *qmp) error { q.call("quit", nil, nil); return nil }); err != nil && !errors.Is(err, vm.ErrInvalidState) {
		return err
	}
	for m.alive() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil
}

func (m *Machine) Screenshot(ctx context.Context) (image.Image, error) {
	f, err := os.CreateTemp(m.h.dir(m.name), "screen-*.png")
	if err != nil {
		return nil, err
	}
	f.Close()
	defer os.Remove(f.Name())
	if err := m.monitor(ctx, func(q *qmp) error {
		return q.call("screendump", map[string]any{"filename": f.Name(), "format": "png"}, nil)
	}); err != nil {
		return nil, err
	}
	r, err := os.Open(f.Name())
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return png.Decode(r)
}

func (m *Machine) TypeText(ctx context.Context, text string) error {
	list, err := vm.TextKeys(text)
	if err != nil {
		return err
	}
	for _, k := range list {
		if err := m.PressKeys(ctx, k...); err != nil {
			return err
		}
		time.Sleep(60 * time.Millisecond) // the keys are released after 50 ms
	}
	return nil
}

func (m *Machine) PressKeys(ctx context.Context, names ...string) error {
	keys, err := vm.LookupKeys(names)
	if err != nil {
		return err
	}
	var list []map[string]any
	for _, k := range keys {
		list = append(list, map[string]any{"type": "qcode", "data": k.QEMU})
	}
	return m.monitor(ctx, func(q *qmp) error {
		return q.call("send-key", map[string]any{"keys": list, "hold-time": 50}, nil)
	})
}
