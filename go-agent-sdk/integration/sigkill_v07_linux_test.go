//go:build linux

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"time"
)

// Unlike cooperative Close or helper os.Exit, the parent sends real SIGKILL
// while the child holds SQLite ownership. No child defer or handshake cleanup
// can run. The durable marker proves the exact committed dispatch boundary.
func TestV07SIGKILLInFlightNeverReplays(t *testing.T) {
	for _, tc := range []struct {
		point   agent.FaultPoint
		effects int
	}{{agent.AfterInFlight, 0}, {agent.AfterToolReturn, 1}} {
		t.Run(string(tc.point), func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCrashHelper$", "-test.timeout=8s")
			cmd.Env = append(os.Environ(), faultHelperEnv+"=1", "AGENT_RUNTIME_CRASH_DIR="+dir, "AGENT_RUNTIME_CRASH_POINT="+string(tc.point), "AGENT_RUNTIME_CRASH_MODE=non-idempotent")
			var output bytes.Buffer
			cmd.Stdout = &output
			cmd.Stderr = &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waited := false
			defer func() {
				if !waited {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			ready, cancelReady := context.WithTimeout(ctx, 4*time.Second)
			defer cancelReady()
			var interrupted agent.Operation
			for {
				b, err := os.ReadFile(filepath.Join(dir, "ready.json"))
				if err == nil && json.Unmarshal(b, &interrupted) == nil {
					break
				}
				select {
				case <-ready.Done():
					t.Fatal("child did not reach persisted boundary", ready.Err())
				case <-time.After(time.Millisecond):
				}
			}
			faultRecords(t, dir, "effects", tc.effects)
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			err := cmd.Wait()
			waited = true
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("not killed: %v %s", err, output.String())
			}
			status, ok := exit.Sys().(syscall.WaitStatus)
			if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
				t.Fatalf("not SIGKILL: %v", exit)
			}
			store := faultOpen(t, dir)
			engine, recovered := faultRecovered(t, store, dir, "non-idempotent")
			if recovered.Reason != agent.ReasonReconcile {
				t.Fatal(recovered.Reason)
			}
			next := faultContinue(t, engine, recovered, "sigkill-continue").Run
			st := faultLoad(t, store)
			op := st.Operations[interrupted.ID]
			if next.State != agent.Suspended || next.Reason != agent.ReasonReconcile || op.State != agent.Unknown || !op.Result.Unknown || !reflect.DeepEqual(op.Attempts, interrupted.Attempts) || op.Digest != interrupted.Digest || len(st.Operations) != 1 {
				t.Fatalf("unsafe recovery %+v %+v", next, op)
			}
			faultRecords(t, dir, "effects", tc.effects)
			faultRecords(t, dir, "executions", tc.effects)
		})
	}
}
