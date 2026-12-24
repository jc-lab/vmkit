package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jc-lab/vmkit/agent"
	"github.com/jc-lab/vmkit/vm"
)

const agentWait = 30 * time.Second

func (a *app) guestCommands() []*cobra.Command {
	return []*cobra.Command{a.execCommand(), a.pushCommand(), a.pullCommand(), a.guestCommand(), a.waitCommand()}
}

func (a *app) execCommand() *cobra.Command {
	var r agent.ExecRequest
	var cmdLine, ps, file string
	var stdin bool
	wait := agentWait
	c := &cobra.Command{
		Use:   "exec <vm> [flags] [-- program args...]",
		Short: "Run a program, a command line or a script in the guest",
		Long: `Run something in the guest. The output is streamed, and vmkit ends with the
exit code of the command.

  vmkit exec vm1 -- ipconfig /all       a program and its arguments, as they are
  vmkit exec vm1 --cmd "dir C:\ | more" a command line for cmd.exe
  vmkit exec vm1 --ps "Get-Service"     a PowerShell script
  vmkit exec vm1 --file setup.ps1       a local script (.ps1, .cmd, .bat), copied first`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(c *cobra.Command, v []string) error {
			ctx, n := c.Context(), 0
			for _, s := range []string{cmdLine, ps, file} {
				if s != "" {
					n++
				}
			}
			if n > 1 || n == 1 && file == "" && len(v) > 1 || n == 0 && len(v) < 2 {
				return errors.New("give either a program after --, or one of --cmd, --ps and --file")
			}
			cl, err := a.connect(ctx, v[0], wait)
			if err != nil {
				return err
			}
			defer cl.Close()
			switch {
			case cmdLine != "":
				r.Shell, r.Line = agent.ShellCmd, cmdLine
			case ps != "":
				r.Shell, r.Line = agent.ShellPowerShell, ps
			case file != "":
				remote, err := uploadScript(ctx, cl, file)
				if err != nil {
					return err
				}
				defer cl.Remove(context.WithoutCancel(ctx), path.Dir(remote), true)
				remote = strings.ReplaceAll(remote, "/", `\`)
				if strings.EqualFold(filepath.Ext(file), ".ps1") {
					r.Args = append([]string{"powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", remote}, v[1:]...)
				} else {
					r.Args = append([]string{remote}, v[1:]...)
				}
			default:
				r.Args = v[1:]
			}
			s := agent.IO{Stdout: os.Stdout, Stderr: os.Stderr}
			if stdin {
				s.Stdin = os.Stdin
			}
			code, err := cl.Exec(ctx, r, s)
			if err != nil {
				return err
			}
			if code != 0 {
				return exitCode(code)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&cmdLine, "cmd", "", "command line for cmd.exe")
	f.StringVar(&ps, "ps", "", "PowerShell script")
	f.StringVar(&file, "file", "", "local script to copy and run; arguments follow --")
	f.StringVar(&r.Dir, "dir", "", "working directory in the guest")
	f.StringArrayVar(&r.Env, "env", nil, "environment variable KEY=value (repeatable)")
	f.BoolVar(&r.AsUser, "as-user", false, "run in the session of the user signed in at the console")
	f.BoolVar(&r.Raw, "raw", false, "do not convert the output to UTF-8")
	f.DurationVar(&r.Timeout, "exec-timeout", 0, "stop the command after this time")
	f.BoolVarP(&stdin, "stdin", "i", false, "pass standard input to the command")
	f.DurationVar(&wait, "wait", agentWait, "wait this long for the agent")
	return c
}

// uploadScript puts a script into a directory of its own.
func uploadScript(ctx context.Context, cl *agent.Client, file string) (string, error) {
	dir := "/tmp"
	if i := cl.Initial(); i.WinPE {
		dir = "X:/Windows/Temp"
	} else if i.OS == "windows" {
		dir = "C:/Windows/Temp"
	}
	remote := fmt.Sprintf("%s/vmkit-%x/%s", dir, time.Now().UnixNano(), filepath.Base(file))
	return remote, cl.Upload(ctx, file, remote)
}

func (a *app) pushCommand() *cobra.Command {
	return a.withAgent("push <vm> <local> <guest path>", "Copy a file or directory into the guest", 2, func(ctx context.Context, cl *agent.Client, v []string) error {
		remote := v[1]
		if strings.HasSuffix(remote, "/") || strings.HasSuffix(remote, `\`) {
			remote += filepath.Base(v[0])
		}
		return cl.Upload(ctx, v[0], remote)
	})
}

func (a *app) pullCommand() *cobra.Command {
	return a.withAgent("pull <vm> <guest path> <local>", "Copy a file or directory from the guest", 2, func(ctx context.Context, cl *agent.Client, v []string) error {
		base := path.Base(strings.ReplaceAll(strings.TrimRight(v[0], `\/`), `\`, "/"))
		return cl.Download(ctx, v[0], agent.LocalTarget(v[1], base))
	})
}

func (a *app) withAgent(use, short string, args int, f func(ctx context.Context, cl *agent.Client, v []string) error) *cobra.Command {
	wait := agentWait
	c := &cobra.Command{Use: use, Short: short, Args: cobra.ExactArgs(1 + args), RunE: func(c *cobra.Command, v []string) error {
		cl, err := a.connect(c.Context(), v[0], wait)
		if err != nil {
			return err
		}
		defer cl.Close()
		return f(c.Context(), cl, v[1:])
	}}
	c.Flags().DurationVar(&wait, "wait", agentWait, "wait this long for the agent")
	return c
}

func (a *app) guestCommand() *cobra.Command {
	return a.withAgent("guest <vm>", "Show what the agent knows about the guest", 0, func(ctx context.Context, cl *agent.Client, _ []string) error {
		i, err := cl.Info(ctx)
		if err != nil {
			return err
		}
		return a.print(i, func(w io.Writer) {
			row(w, "hostname", i.Hostname)
			row(w, "system", fmt.Sprintf("%s %s %d.%d %s", i.Product, i.Edition, i.Build, i.Revision, i.Arch))
			row(w, "booted", i.BootTime.Local().Format("2006-01-02 15:04:05"))
			if i.WinPE {
				row(w, "WinPE", "ready:", i.PEReady)
			} else {
				row(w, "setup running", i.SetupPhase)
				row(w, "console user", i.ConsoleUser, "desktop:", i.DesktopReady)
			}
			row(w, "agent", i.Agent)
		})
	})
}

func (a *app) waitCommand() *cobra.Command {
	limit := 10 * time.Minute
	c := &cobra.Command{Use: "wait <vm> <condition>", Short: "Wait until a machine reaches a state",
		Long: `Wait until a condition is met:

  off, running   state of the machine
  agent          the agent answers
  pe             Windows PE is initialized
  installed      Windows runs and its setup is finished
  desktop        a user is signed in and the desktop runs
  reboot         the guest restarted after this command began`,
		Args: cobra.ExactArgs(2), RunE: func(c *cobra.Command, v []string) error {
			ctx, cancel := context.WithTimeout(c.Context(), limit)
			defer cancel()
			m, err := a.machine(ctx, v[0])
			if err != nil {
				return err
			}
			switch v[1] {
			case "off":
				return vm.WaitState(ctx, m, vm.Off)
			case "running":
				return vm.WaitState(ctx, m, vm.Running)
			}
			cond, ok := agent.Conditions[v[1]]
			if !ok {
				return fmt.Errorf("unknown condition %q", v[1])
			}
			d, err := m.Agent(ctx, "")
			if err != nil {
				return err
			}
			if v[1] == "reboot" {
				cl, err := agent.Wait(ctx, d)
				if err != nil {
					return err
				}
				cond = agent.Rebooted(cl.Initial())
				cl.Close()
			}
			cl, err := agent.WaitFor(ctx, d, cond)
			if err != nil {
				return err
			}
			return cl.Close()
		}}
	c.Flags().DurationVar(&limit, "for", limit, "give up after this time")
	return c
}
