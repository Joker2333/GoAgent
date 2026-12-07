//go:build linux

package toolkit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

type capture struct {
	mu        sync.Mutex
	b         []byte
	max       int
	truncated bool
}

func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	keep := min(n, c.max-len(c.b))
	c.b = append(c.b, p[:keep]...)
	if keep < n {
		c.truncated = true
	}
	return n, nil
}

// shell does not infer a command from any other tool's output. The host must
// explicitly opt in; the original Gateway still owns authorization/approval.
func (t *Toolkit) shell(ctx context.Context, raw json.RawMessage) (agent.ToolResult, error) {
	if !t.cfg.AllowShell {
		return failure("disabled", errors.New("shell is not enabled by host configuration"), false)
	}
	var a struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
		Cwd     string   `json:"cwd"`
	}
	if err := decode(raw, &a); err != nil {
		return failure("arguments", err, false)
	}
	if !strings.HasPrefix(a.Command, "/") || strings.ContainsRune(a.Command, 0) || len(a.Args) > 256 {
		return failure("command", errors.New("command must be an absolute executable path; at most 256 args"), false)
	}
	for _, v := range a.Args {
		if strings.ContainsRune(v, 0) {
			return failure("arguments", errors.New("NUL argument"), false)
		}
	}
	if a.Cwd == "" {
		a.Cwd = "."
	}
	if err := validPath(a.Cwd, true); err != nil {
		return failure("path", err, false)
	}
	dir, err := openRelative(t.root, a.Cwd, true)
	if err != nil {
		return failure("cwd", err, false)
	}
	defer dir.Close()
	childCtx, cancel := context.WithTimeout(ctx, t.cfg.ShellTimeout)
	defer cancel()
	if err := childCtx.Err(); err != nil {
		return failure("cancelled", err, false)
	}
	cmd := exec.CommandContext(childCtx, a.Command, a.Args...)
	// Use the already opened directory in the child, not a re-resolved host
	// pathname. Linux fork/exec chdirs before remapping/closing inherited FDs,
	// so reference the actual parent FD, not a future ExtraFiles index.
	// The descriptor is CLOEXEC and is not leaked to the command. /proc must
	// be available; otherwise execution fails closed.
	cmd.Dir = "/proc/self/fd/" + strconv.FormatUint(uint64(dir.Fd()), 10)
	cmd.Env = append([]string{}, t.cfg.ShellEnv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		e := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(e, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return e
	}
	// An escaped descendant must not hold output pipes open indefinitely.
	cmd.WaitDelay = 250 * time.Millisecond
	out := &capture{max: (t.cfg.MaxOutputBytes - 256) / 6}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		return failure("start", err, false)
	}
	waitErr := cmd.Wait()
	// There is no background service mode. Always kill remaining members of
	// the original process group, including after a successful leader exit.
	killErr := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(killErr, syscall.ESRCH) {
		killErr = nil
	}
	out.mu.Lock()
	output := strings.ToValidUTF8(string(out.b), "\ufffd")
	truncated := out.truncated
	out.mu.Unlock()
	exit := -1
	if cmd.ProcessState != nil {
		exit = cmd.ProcessState.ExitCode()
	}
	v := struct {
		Output    string `json:"output"`
		ExitCode  int    `json:"exit_code"`
		Truncated bool   `json:"truncated"`
		Complete  bool   `json:"complete"`
		Encoding  string `json:"encoding"`
	}{output, exit, truncated, waitErr == nil && !truncated, "utf-8; invalid bytes replaced"}
	r, e := t.result(v)
	if e != nil {
		r.Unknown = true
		return r, e
	}
	if childCtx.Err() != nil {
		f, e := failure("cancelled", childCtx.Err(), true)
		f.JSON = r.JSON
		return f, e
	}
	if waitErr != nil {
		// A nonzero exit is known as a process outcome, but does NOT establish
		// whether arbitrary command side effects were committed. Do not retry.
		f, e := failure("exit", waitErr, true)
		f.JSON = r.JSON
		return f, e
	}
	if killErr != nil {
		f, e := failure("process_group", killErr, true)
		f.JSON = r.JSON
		return f, e
	}
	return r, nil
}
