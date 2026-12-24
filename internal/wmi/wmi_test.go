//go:build windows

package wmi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// run connects to the namespace that every Windows has.
func run(t *testing.T, f func(c *Conn) error) {
	t.Helper()
	if err := Do(context.Background(), `root\cimv2`, f); err != nil {
		t.Fatal(err)
	}
}

func TestQuery(t *testing.T) {
	run(t, func(c *Conn) error {
		l, err := c.Query("SELECT * FROM Win32_OperatingSystem")
		if err != nil || len(l) != 1 {
			t.Fatalf("%d objects, %v", len(l), err)
		}
		o := l[0]
		if !strings.HasPrefix(o.String("Version"), "10.") || o.Int("TotalVisibleMemorySize") < 1<<18 || !o.Bool("Primary") || len(o.Strings("MUILanguages")) == 0 {
			t.Errorf("version %q, memory %d, languages %v", o.String("Version"), o.Int("TotalVisibleMemorySize"), o.Strings("MUILanguages"))
		}
		if _, err := o.Get("NoSuchProperty"); !errors.Is(err, ErrNotFound) {
			t.Errorf("a missing property: %v", err)
		}
		again, err := c.Get(o.Path())
		if err != nil || again.String("Version") != o.String("Version") {
			t.Errorf("by path: %v", err)
		}
		if n, err := o.Related("Win32_ComputerSystem"); err != nil || len(n) != 1 {
			t.Errorf("related: %d, %v", len(n), err)
		}
		// More than one block of results.
		if l, err = c.Query("SELECT Name FROM Win32_Service"); err != nil || len(l) < 65 {
			t.Errorf("%d services, %v", len(l), err)
		}
		if l, err = c.Query("SELECT * FROM Win32_Service WHERE Name = " + Quote(`it's a \ name`)); err != nil || len(l) != 0 {
			t.Errorf("no result: %d, %v", len(l), err)
		}
		if _, err = c.Query("SELECT nonsense"); err == nil {
			t.Error("a wrong query worked")
		}
		return nil
	})
}

func TestValues(t *testing.T) {
	run(t, func(c *Conn) error {
		o, err := c.New("Win32_ProcessStartup")
		if err != nil {
			return err
		}
		want := []string{"A=한글 & <x>", "", "B="}
		if err := o.SetAll(map[string]any{"EnvironmentVariables": want, "Title": "t 한", "X": 1 << 20, "ShowWindow": 0}); err != nil {
			return err
		}
		if got := o.Strings("EnvironmentVariables"); !slices.Equal(got, want) {
			t.Errorf("%q", got)
		}
		if o.Int("X") != 1<<20 || o.String("Title") != "t 한" {
			t.Errorf("%d %q", o.Int("X"), o.String("Title"))
		}
		if o.Set("X", struct{}{}) == nil || o.Set("None", 1) == nil {
			t.Error("a wrong value was accepted")
		}
		x, err := o.Text()
		if err != nil || !strings.Contains(x, `CLASSNAME="Win32_ProcessStartup"`) || !strings.Contains(x, "한글 & <x>") {
			t.Errorf("%s, %v", x, err)
		}
		return nil
	})
	for _, x := range []any{[]byte{0, 1, 255}, []byte{}, []string{"a", ""}, true, false, -5, 1 << 30, "x"} {
		var v variant
		if err := v.set(x); err != nil {
			t.Fatal(err)
		}
		got, err := v.value(nil)
		v.clear()
		if s, ok := x.([]byte); ok && err == nil && string(got.([]byte)) == string(s) {
			continue
		}
		if s, ok := x.([]string); ok && err == nil && slices.Equal(got.([]string), s) {
			continue
		}
		if err != nil || got != x {
			t.Errorf("%v became %v, %v", x, got, err)
		}
	}
}

func TestCall(t *testing.T) {
	run(t, func(c *Conn) error {
		// An embedded object goes in, a number comes out.
		dir := t.TempDir()
		class, err := c.Get("Win32_Process")
		if err != nil {
			return err
		}
		start, err := c.New("Win32_ProcessStartup")
		if err != nil {
			return err
		}
		if err := start.SetAll(map[string]any{"ShowWindow": 0}); err != nil {
			return err
		}
		cmd := filepath.Join(os.Getenv("SystemRoot"), `System32\cmd.exe`) + " /c exit"
		out, err := class.Call("Create", map[string]any{"CommandLine": cmd, "CurrentDirectory": dir, "ProcessStartupInformation": start})
		if err != nil || out.Int("ReturnValue") != 0 || out.Int("ProcessId") == 0 {
			t.Errorf("create: %v", err)
		}
		if _, err := class.Call("NoSuchMethod", nil); err == nil {
			t.Error("a missing method worked")
		}
		return nil
	})
}

// TestThreads uses a thread that belongs to a single threaded apartment, as
// that of a window, and many threads at once.
func TestThreads(t *testing.T) {
	done := make(chan error)
	go func() {
		runtime.LockOSThread() // the thread ends with the goroutine
		if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil {
			done <- err
			return
		}
		done <- Do(context.Background(), `root\cimv2`, func(c *Conn) error {
			_, err := c.Query("SELECT * FROM Win32_OperatingSystem")
			return err
		})
	}()
	if err := <-done; err != nil {
		t.Error(err)
	}
	for range 200 {
		go func() {
			done <- Do(context.Background(), `root\cimv2`, func(c *Conn) error {
				l, err := c.Query("SELECT * FROM Win32_ComputerSystem")
				if err == nil {
					runtime.GC()
					_ = l[0].String("Name")
				}
				return err
			})
		}()
	}
	for range 200 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

func TestErrors(t *testing.T) {
	if err := Do(context.Background(), `root\no\such`, func(*Conn) error { return nil }); !errors.Is(err, ErrInvalidNamespace) {
		t.Error(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	err := Do(ctx, `root\cimv2`, func(c *Conn) error {
		cancel()
		_, err := c.Query("SELECT * FROM Win32_Service")
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	// A provider that takes long: a ping to an address without a computer.
	ctx, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = Do(ctx, `root\cimv2`, func(c *Conn) error {
		_, err := c.Get(`Win32_PingStatus.Address="192.0.2.1",Timeout=5000,BufferSize=32,NoFragmentation=FALSE,RecordRoute=0,ResolveAddressNames=FALSE,SourceRoute="",SourceRouteType=0,TimestampRoute=0,TimeToLive=80,TypeofService=0`)
		return err
	})
	if err == nil && time.Since(start) < 300*time.Millisecond {
		t.Skip("the ping failed at once: there is no network")
	}
	if d := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || d > 2*time.Second {
		t.Errorf("a slow call ended after %s: %v", d, err)
	}
}

func BenchmarkConnect(b *testing.B) {
	for b.Loop() {
		if err := Do(context.Background(), `root\cimv2`, func(*Conn) error { return nil }); err != nil {
			b.Fatal(err)
		}
	}
}
