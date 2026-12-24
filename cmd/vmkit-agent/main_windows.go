package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/jc-lab/vmkit/agent"
	"github.com/jc-lab/vmkit/transport"
)

const serviceName = "vmkit-agent"

func platform(cmd string, kinds []transport.Kind, list string) error {
	switch cmd {
	case "service":
		return svc.Run(serviceName, &service{kinds})
	case "install":
		return install(list)
	case "uninstall":
		return uninstall()
	case "pe":
		return runPE(kinds)
	}
	return errors.New("unknown command")
}

// logger writes lines with the time to a file and optionally the console.
func logger(path string, console bool) func(string, ...any) {
	os.MkdirAll(filepath.Dir(path), 0o755)
	var w io.Writer = io.Discard
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644); err == nil {
		w = f
	}
	if console {
		w = io.MultiWriter(os.Stdout, w)
	}
	return func(f string, a ...any) {
		fmt.Fprintf(w, "%s %s\r\n", time.Now().Format("15:04:05.000"), fmt.Sprintf(f, a...))
	}
}

type service struct{ kinds []transport.Kind }

func (s *service) Execute(_ []string, req <-chan svc.ChangeRequest, st chan<- svc.Status) (bool, uint32) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logf := logger(filepath.Join(os.Getenv("ProgramData"), "vmkit", "agent.log"), false)
	logf("vmkit-agent %s", agent.Version)
	go (&agent.Server{Transports: s.kinds, Logf: logf}).Run(ctx)
	st <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for r := range req {
		switch r.Cmd {
		case svc.Interrogate:
			st <- r.CurrentStatus
		case svc.Stop, svc.Shutdown:
			st <- svc.Status{State: svc.StopPending}
			return false, 0
		}
	}
	return false, 0
}

func installPath() string {
	return filepath.Join(os.Getenv("ProgramFiles"), "vmkit", "vmkit-agent.exe")
}

func install(list string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	dst := installPath()
	args := []string{"service"}
	if s, err := m.OpenService(serviceName); err == nil { // update
		if c, err := s.Config(); err == nil && list == "" {
			_, list, _ = strings.Cut(c.BinaryPathName, " -transport ")
			list = strings.Trim(list, `" `)
		}
		stopService(s)
		s.Delete()
		s.Close()
	}
	if !strings.EqualFold(self, dst) {
		if err := copyFile(self, dst); err != nil {
			return err
		}
	}
	if list != "" {
		args = append(args, "-transport", list)
	}
	var s *mgr.Service
	for range 20 { // a deleted service may linger for a moment
		s, err = m.CreateService(serviceName, dst, mgr.Config{
			DisplayName: "vmkit agent",
			Description: "Runs commands and transfers files for vmkit on the virtualization host.",
			StartType:   mgr.StartAutomatic,
		}, args...)
		if !errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		return err
	}
	defer s.Close()
	again := mgr.RecoveryAction{Type: mgr.ServiceRestart, Delay: 2 * time.Second}
	s.SetRecoveryActions([]mgr.RecoveryAction{again, again, again}, 3600)
	return s.Start()
}

func stopService(s *mgr.Service) {
	if _, err := s.Control(svc.Stop); err != nil {
		return
	}
	for range 50 {
		if q, err := s.Query(); err != nil || q.State == svc.Stopped {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func uninstall() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return err
	}
	defer s.Close()
	stopService(s)
	return s.Delete()
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o755)
}

// runPE is the shell of WinPE. PE restarts when it returns, so it does not.
func runPE(kinds []transport.Kind) error {
	root := os.Getenv("SystemDrive") + `\`
	logf := logger(filepath.Join(root, "vmkit", "agent.log"), true)
	logf("vmkit-agent %s", agent.Version)
	s := &agent.Server{Transports: kinds, Logf: logf}
	go s.Run(context.Background())

	sys := filepath.Join(os.Getenv("SystemRoot"), "System32")
	step := func(name string, args ...string) {
		start := time.Now()
		out, err := exec.Command(filepath.Join(sys, name), args...).CombinedOutput()
		if err != nil {
			logf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
			return
		}
		logf("%s %s: done in %s", name, strings.Join(args, " "), time.Since(start).Round(time.Millisecond))
	}
	filepath.WalkDir(filepath.Join(root, "vmkit", "drivers"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.EqualFold(filepath.Ext(p), ".inf") {
			step("drvload.exe", p)
		}
		return nil
	})
	step("wpeinit.exe")
	s.SetPEReady()
	logf("Windows PE is ready")
	select {}
}
