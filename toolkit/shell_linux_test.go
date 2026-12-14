//go:build linux

package toolkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func requireShell(t *testing.T) {
	t.Helper()
	for _, p := range []string{"/bin/sh", "/bin/echo", "/bin/sleep", "/usr/bin/env"} {
		if _, e := os.Stat(p); e != nil {
			t.Skip(p)
		}
	}
}

func assertProcessStopped(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		// Linux can open proc/<pid>/stat and then return ESRCH from read
		// when the task disappears in between. Both forms mean it is gone.
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		// comm may contain spaces/parentheses. State follows the final ') '.
		end := strings.LastIndex(string(b), ") ")
		if end < 0 || len(b) <= end+2 {
			t.Fatalf("malformed process stat: %s", b)
		}
		state := b[end+2]
		if state == 'Z' || state == 'X' {
			return // dead, possibly awaiting container PID 1 reaping
		}
		if time.Now().After(deadline) {
			t.Fatalf("child survived process-group cleanup: %s", b)
		}
		// SIGKILL delivery is asynchronous; observe exit rather than assuming
		// it has already completed when the syscall returns.
		time.Sleep(time.Millisecond)
	}
}

func TestShellOptInEchoExitEnvironmentAndCwd(t *testing.T) {
	requireShell(t)
	t.Setenv("TOOLKIT_HOST_SECRET", "must-not-leak")
	k := newFixture(t, Config{AllowShell: true, ShellEnv: []string{"VISIBLE=fixture"}})
	r := decoded[map[string]any](t, mustInvoke(t, k, "shell", map[string]any{"command": "/bin/echo", "args": []string{"safe", "; not an implicit shell"}}))
	if r["output"] != "safe ; not an implicit shell\n" || r["exit_code"] != float64(0) || r["truncated"] != false {
		t.Fatalf("echo %+v", r)
	}
	env := decoded[map[string]any](t, mustInvoke(t, k, "shell", map[string]any{"command": "/usr/bin/env"}))
	if env["output"] != "VISIBLE=fixture\n" {
		t.Fatalf("inherited host environment: %+v", env)
	}
	raw, e := invoke(t, k, "shell", map[string]any{"command": "/bin/sh", "args": []string{"-c", "printf fixture; exit 7"}})
	bad(t, raw, e, true)
	r = decoded[map[string]any](t, raw)
	if r["exit_code"] != float64(7) || r["output"] != "fixture" {
		t.Fatalf("exit result %+v", r)
	}
	if e := os.Mkdir(filepath.Join(k.cfg.Root, "sub"), 0700); e != nil {
		t.Fatal(e)
	}
	mustInvoke(t, k, "shell", map[string]any{"command": "/bin/sh", "args": []string{"-c", "printf local > only-here"}, "cwd": "sub"})
	if b, _ := os.ReadFile(filepath.Join(k.cfg.Root, "sub/only-here")); string(b) != "local" {
		t.Fatal("cwd not anchored")
	}
	for _, a := range []map[string]any{
		{"command": "echo"}, {"command": "/bin/echo", "cwd": "../escape"}, {"command": "/bin/echo", "args": []string{"NUL\x00"}},
		{"command": "/does-not-exist-toolkit-fixture"},
	} {
		r, e := invoke(t, k, "shell", a)
		bad(t, r, e, false)
	}
}

func TestShellOutputLimit(t *testing.T) {
	requireShell(t)
	k := newFixture(t, Config{AllowShell: true, MaxOutputBytes: 512})
	r := mustInvoke(t, k, "shell", map[string]any{"command": "/bin/sh", "args": []string{"-c", "i=0; while [ \"$i\" -lt 1000 ]; do printf 'x\\n'; i=$((i+1)); done"}})
	v := decoded[map[string]any](t, r)
	if v["truncated"] != true || v["complete"] != false || len(r.JSON) > 512 {
		t.Fatalf("output not bounded/described %s", r.JSON)
	}
	// Both stdout and stderr share one synchronized bound.
	r = mustInvoke(t, k, "shell", map[string]any{"command": "/bin/sh", "args": []string{"-c", "i=0; while [ \"$i\" -lt 100 ]; do printf abc; printf def >&2; i=$((i+1)); done"}})
	if decoded[map[string]any](t, r)["truncated"] != true {
		t.Fatal("stderr not bounded")
	}
}

func TestShellCancelKillsProcessGroup(t *testing.T) {
	requireShell(t)
	k := newFixture(t, Config{AllowShell: true, ShellTimeout: 2 * time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	type outcome struct {
		unknown bool
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		r, e := execute(t, ctx, k, "shell", json.RawMessage(`{"command":"/bin/sh","args":["-c","/bin/sleep 30 & child=$!; printf '%s' \"$child\" > child.pid; wait"]}`))
		done <- outcome{r.Unknown, e}
	}()
	var pid int
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		b, e := os.ReadFile(filepath.Join(k.cfg.Root, "child.pid"))
		if e == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
			if pid > 0 {
				break
			}
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case r := <-done:
		if !r.unknown || !errors.Is(r.err, context.Canceled) {
			t.Fatalf("cancel %+v", r)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel did not terminate process group promptly")
	}
	if pid <= 0 {
		t.Fatal("child fixture did not start")
	}
	assertProcessStopped(t, pid)
}

func TestShellTimeoutAndNoBackgroundService(t *testing.T) {
	requireShell(t)
	k := newFixture(t, Config{AllowShell: true, ShellTimeout: 25 * time.Millisecond})
	before := time.Now()
	r, e := invoke(t, k, "shell", map[string]any{"command": "/bin/sleep", "args": []string{"30"}})
	bad(t, r, e, true)
	if !errors.Is(e, context.DeadlineExceeded) || time.Since(before) > time.Second {
		t.Fatalf("timeout %v", e)
	}
	k2 := newFixture(t, Config{AllowShell: true})
	mustInvoke(t, k2, "shell", map[string]any{"command": "/bin/sh", "args": []string{"-c", "/bin/sleep 30 </dev/null >/dev/null 2>&1 & printf '%s' \"$!\" > bg.pid"}})
	b, e := os.ReadFile(filepath.Join(k2.cfg.Root, "bg.pid"))
	if e != nil {
		t.Fatal(e)
	}
	pid, _ := strconv.Atoi(string(b))
	if pid <= 0 {
		t.Fatal("bad child pid")
	}
	assertProcessStopped(t, pid)
}
