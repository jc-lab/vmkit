package winpe

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jc-lab/vmkit/agent"
	"github.com/jc-lab/vmkit/transport"
	"github.com/jc-lab/vmkit/vm"
)

// Session is a machine that runs Windows PE from an ISO of [Build].
type Session struct {
	*agent.Client
	m      vm.Machine
	drives []string
}

// Boot starts a machine that is off in PE and waits until PE is ready. The
// extra drives are attached for the time of the session. If it fails, it
// restores the machine as [Session.End] does.
func Boot(ctx context.Context, m vm.Machine, kind transport.Kind, isoPath string, extra ...vm.DriveSpec) (_ *Session, err error) {
	i, err := m.Info(ctx)
	if err != nil {
		return nil, err
	}
	if i.State != vm.Off {
		return nil, fmt.Errorf("%s is %s: %w", m.Name(), i.State, vm.ErrInvalidState)
	}
	s := &Session{m: m}
	defer func() {
		if err != nil {
			err = errors.Join(err, s.restore(context.WithoutCancel(ctx), true))
		}
	}()
	for _, d := range append([]vm.DriveSpec{{Kind: vm.CDROM, Path: isoPath}}, extra...) {
		a, err := m.AttachDrive(ctx, d)
		if err != nil {
			return nil, err
		}
		s.drives = append(s.drives, a.ID)
	}
	if err := m.SetBootOrder(ctx, s.drives[0]); err != nil {
		return nil, err
	}
	if err := m.Start(ctx); err != nil {
		return nil, err
	}
	d, err := m.Agent(ctx, kind)
	if err != nil {
		return nil, err
	}
	if s.Client, err = agent.WaitFor(ctx, d, agent.PEReady); err != nil {
		return nil, fmt.Errorf("Windows PE: %w", err)
	}
	return s, nil
}

// End shuts PE down, waits until the machine is off and detaches the drives
// of the session. The machine boots from its own disks again.
func (s *Session) End(ctx context.Context) error {
	err := s.Shutdown(ctx, false, false)
	s.Close()
	if err == nil {
		off, cancel := context.WithTimeout(ctx, 2*time.Minute)
		err = vm.WaitState(off, s.m, vm.Off)
		cancel()
	}
	return errors.Join(err, s.restore(ctx, err != nil))
}

func (s *Session) restore(ctx context.Context, off bool) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if off {
		if err := s.m.PowerOff(ctx); err != nil {
			return err
		}
	}
	var errs []error
	for _, id := range slices.Backward(s.drives) {
		errs = append(errs, s.m.DetachDrive(ctx, id))
	}
	s.drives = nil
	return errors.Join(errs...)
}

// Eject detaches an ISO from a machine that is off, for programs that did
// not keep the session.
func Eject(ctx context.Context, m vm.Machine, isoPath string, same func(a, b string) bool) error {
	ds, err := m.Drives(ctx)
	if err != nil {
		return err
	}
	for _, d := range slices.Backward(ds) {
		if d.Kind == vm.CDROM && same(d.Path, isoPath) {
			if err := m.DetachDrive(ctx, d.ID); err != nil {
				return err
			}
		}
	}
	return nil
}
