package agent

import (
	"context"
	"fmt"
	"time"

	"github.com/jc-lab/vmkit/transport"
)

// Condition is a state of the guest to wait for.
type Condition func(Info) bool

func Answering(Info) bool   { return true }
func PEReady(i Info) bool   { return i.WinPE && i.PEReady }
func Installed(i Info) bool { return !i.WinPE && !i.SetupPhase }
func Desktop(i Info) bool   { return Installed(i) && i.DesktopReady }

// Rebooted is met when the guest runs again after before was read.
func Rebooted(before Info) Condition {
	// Clocks are adjusted while a system starts, so nearly equal boot times
	// are the same boot.
	return func(i Info) bool {
		return i.WinPE != before.WinPE || i.BootTime.Sub(before.BootTime).Abs() > 20*time.Second
	}
}

// Conditions by name, for command lines. "reboot" depends on the current
// state; see [Rebooted].
var Conditions = map[string]Condition{
	"agent": Answering, "pe": PEReady, "installed": Installed, "desktop": Desktop, "reboot": Answering,
}

// WaitFor returns a connection as soon as the guest meets the condition. The
// guest may restart meanwhile.
func WaitFor(ctx context.Context, d transport.Dialer, cond Condition) (*Client, error) {
	var last *Info
	for {
		c, err := Wait(ctx, d)
		if err != nil {
			if last != nil {
				err = fmt.Errorf("%w (last state: %+v)", err, *last)
			}
			return nil, err
		}
		for {
			try, cancel := context.WithTimeout(ctx, 15*time.Second)
			i, err := c.Info(try)
			cancel()
			if err != nil {
				break
			}
			if last = i; cond(*i) {
				c.info = *i
				return c, nil
			}
			select {
			case <-ctx.Done():
				c.Close()
				return nil, fmt.Errorf("%w (last state: %+v)", ctx.Err(), *last)
			case <-time.After(time.Second):
			}
		}
		c.Close()
	}
}
