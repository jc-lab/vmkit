package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func connect(t *testing.T) (*Client, context.Context) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if c, err := l.Accept(); err == nil {
			(&Server{}).ServeChannel(c)
		}
	}()
	h, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	t.Cleanup(cancel)
	c, err := NewClient(ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, ctx
}

func TestInfo(t *testing.T) {
	c, _ := connect(t)
	i := c.Initial()
	if i.OS != runtime.GOOS || i.WinPE || time.Since(i.BootTime) < 0 {
		t.Errorf("info = %+v", i)
	}
	t.Logf("%+v", i)
}

func TestFiles(t *testing.T) {
	c, ctx := connect(t)
	dir := t.TempDir()
	data := make([]byte, 9<<20+123)
	rand.Read(data)
	src := filepath.Join(dir, "src")
	os.MkdirAll(filepath.Join(src, "빈 폴더"), 0o755)
	os.WriteFile(filepath.Join(src, "큰 파일.bin"), data, 0o644)
	os.WriteFile(filepath.Join(src, "empty"), nil, 0o644)

	if err := c.Upload(ctx, src, filepath.Join(dir, "guest", "a b")); err != nil {
		t.Fatal(err)
	}
	if err := c.Download(ctx, filepath.Join(dir, "guest", "a b"), filepath.Join(dir, "back")); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "back", "큰 파일.bin"))
	if err != nil || !bytes.Equal(got, data) {
		t.Errorf("round trip differs: %d bytes, %v", len(got), err)
	}
	if !isDir(filepath.Join(dir, "back", "빈 폴더")) {
		t.Error("empty folder was lost")
	}
	one := filepath.Join(dir, "one.bin")
	if err := c.Download(ctx, filepath.Join(src, "큰 파일.bin"), one); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(one); !bytes.Equal(got, data) {
		t.Error("single file differs")
	}
	if _, err := c.GetBytes(ctx, filepath.Join(dir, "none")); !errors.Is(err, ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
	if err := c.Download(ctx, filepath.Join(dir, "none"), one); !errors.Is(err, ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
	// A target that cannot be written must report the guest's error.
	if err := c.PutBytes(ctx, data, filepath.Join(one, "x")); err == nil {
		t.Error("writing below a file succeeded")
	}
	if fs, err := c.List(ctx, src); err != nil || len(fs) != 3 {
		t.Errorf("list = %v, %v", fs, err)
	}
	if err := c.Remove(ctx, src, true); err != nil || isDir(src) {
		t.Errorf("remove: %v", err)
	}
}

func TestExec(t *testing.T) {
	c, ctx := connect(t)
	echo := `echo "a b" & exit 7`
	if runtime.GOOS != "windows" {
		echo = `echo '"a b"'; exit 7`
	}
	out, err := c.Cmd(ctx, echo)
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 7 || strings.TrimSpace(out) != `"a b"` {
		t.Errorf("out %q, err %v", out, err)
	}
	if _, err := c.Output(ctx, ExecRequest{Args: []string{"no-such-program"}}); err == nil {
		t.Error("missing program ran")
	}

	sleep := []string{"sleep", "30"}
	if runtime.GOOS == "windows" {
		sleep = []string{"ping", "-n", "30", "127.0.0.1"}
	}
	start := time.Now()
	if _, err := c.Output(ctx, ExecRequest{Args: sleep, Timeout: time.Second}); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Errorf("timeout: %v", err)
	}
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err := c.Output(short, ExecRequest{Args: sleep}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cancel: %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("stopping took %s", d)
	}
	// The connection still works.
	if _, err := c.Info(ctx); err != nil {
		t.Error(err)
	}
}

func TestExecStdin(t *testing.T) {
	c, ctx := connect(t)
	args := []string{"cat"}
	if runtime.GOOS == "windows" {
		args = []string{"findstr", "."}
	}
	var b bytes.Buffer
	code, err := c.Exec(ctx, ExecRequest{Args: args}, IO{Stdin: strings.NewReader("one\r\ntwo\r\n"), Stdout: &b})
	if err != nil || code != 0 || strings.Fields(b.String())[1] != "two" {
		t.Errorf("code %d, %v, %q", code, err, b.String())
	}
}

func TestPowerShell(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only")
	}
	c, ctx := connect(t)
	for name, pad := range map[string]string{"encoded": "", "file": strings.Repeat("# padding\n", 2000)} {
		out, err := c.PowerShell(ctx, pad+`"한글 '$(1+1)' ""q"""`)
		if err != nil || strings.TrimSpace(out) != `한글 '2' "q"` {
			t.Errorf("%s: %q, %v", name, out, err)
		}
	}
}

func TestDecoder(t *testing.T) {
	var b bytes.Buffer
	d := newDecoder(&b)
	s := []byte("한글\n끝")
	for i := range s {
		d.Write(s[i : i+1])
	}
	d.flush()
	if b.String() != string(s) {
		t.Errorf("%q", b.String())
	}
}
