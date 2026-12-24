package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type guestCmd struct{ *exec.Cmd }

func (c *guestCmd) release()     {}
func (c *guestCmd) start() error { return c.Start() }

func command(ctx context.Context, r *ExecRequest) (*guestCmd, error) {
	if r.AsUser {
		return nil, errors.New("running as the console user is not supported on Linux")
	}
	args := r.Args
	switch r.Shell {
	case ShellNone:
	case ShellCmd:
		args = []string{"/bin/sh", "-c", r.Line}
	default:
		return nil, errors.New("no such shell on Linux")
	}
	if len(args) == 0 {
		return nil, errors.New("empty command")
	}
	c := exec.CommandContext(ctx, args[0], args[1:]...)
	c.Dir, c.Env = r.Dir, append(os.Environ(), r.Env...)
	return &guestCmd{c}, nil
}

func oemToUTF8(b []byte) []byte { return b }

func guestInfo() Info {
	var i Info
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		s, _, _ := strings.Cut(string(b), " ")
		if up, err := strconv.ParseFloat(s, 64); err == nil {
			i.BootTime = time.Now().Add(-time.Duration(up * float64(time.Second))).Truncate(time.Second)
		}
	}
	return i
}

func power(reboot, force bool) error {
	arg := "poweroff"
	if reboot {
		arg = "reboot"
	}
	return exec.Command("systemctl", arg).Start()
}
