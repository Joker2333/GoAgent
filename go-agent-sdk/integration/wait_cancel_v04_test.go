package integration_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
	"github.com/Joker2333/GoAgent/go-agent-sdk/adapters/sqlite"
)

func TestWaitCancelV04SQLiteDurableCancelAndClose(t *testing.T) {
	for _, closeEngine := range []bool{false, true} {
		name := "request_cancel"
		if closeEngine {
			name = "engine_close"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "ledger.db")
			store, err := sqlite.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			e := treeFaultNewEngine(t, store, dir, "approval", nil)
			s := treeFaultSession(t, e)
			h, err := s.Start(context.Background(), treeFaultInput())
			if err != nil {
				t.Fatal(err)
			}
			before := treeFaultEventually(t, store, "explicit wait and child approval before cancel", func(st agent.State) bool {
				if st.Runs[h.RunID()].State != agent.Waiting || st.Waits[h.RunID()].OperationID == "" {
					return false
				}
				for _, r := range st.Runs {
					if r.ParentRunID == h.RunID() && r.State == agent.Suspended && r.Reason == agent.ReasonApproval {
						return true
					}
				}
				return false
			})
			waitID := before.Waits[h.RunID()].OperationID
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if !closeEngine {
				if err := e.RequestCancel(ctx, h.RunID()); err != nil {
					t.Fatal(err)
				}
				treeFaultEventually(t, store, "cancelled root", func(st agent.State) bool { return st.Runs[h.RunID()].State == agent.Cancelled })
			}
			if err := e.Close(ctx); err != nil {
				t.Fatal(err)
			}
			// Inspect a fresh adapter without NewEngine/recovery: this proves the
			// close transaction itself persisted the operation and real observation.
			reopened, err := sqlite.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			after, err := reopened.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			op := after.Operations[waitID]
			if op.State != agent.FailedKnown || !op.Observed || op.Result.Unknown || op.Result.Error == nil || op.Result.Error.Code != "wait_cancelled" {
				t.Fatalf("durable cancelled wait=%+v", op)
			}
			if after.Runs[h.RunID()].State != agent.Cancelled || after.Runs[h.RunID()].Reason != agent.ReasonCancel || len(after.Waits) != 0 {
				t.Fatal("terminal tree retained wait or lost cancel reason")
			}
			observations, audits := 0, 0
			for _, m := range after.Runs[h.RunID()].Messages {
				if m.Role == "tool" && m.OperationID == waitID && m.ToolCallID == op.CallID && m.Origin == "runtime_wait_aborted" {
					observations++
				}
			}
			for _, event := range after.Events {
				if event.Kind == "runtime_wait_aborted" && event.OperationID == waitID {
					audits++
				}
			}
			if observations != 1 || audits != 1 {
				t.Fatalf("durable abort observation=%d audit=%d", observations, audits)
			}
		})
	}
}
