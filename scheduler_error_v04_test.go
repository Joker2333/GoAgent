package agent

import (
	"context"
	"errors"
	"testing"
	"time"
)

type schedulerV04ReadErrorStore struct {
	Store
	err error
}

func (s schedulerV04ReadErrorStore) Load(context.Context) (State, error) {
	return State{}, s.err
}

func TestSchedulerV04LoadErrorRetiresExpiredTimer(t *testing.T) {
	e, store, _, _ := schedulerV04Fixture(t)
	want := errors.New("storage unavailable at deadline")
	e.cfg.Store = schedulerV04ReadErrorStore{Store: store, err: want}
	// A real timer may have fired just before this schedule pass. Reusing its
	// expired deadline after a read error would create repeated zero-time timers.
	e.schedulerNext = time.Now().Add(-time.Second)
	if err := e.schedule(); !errors.Is(err, want) {
		t.Fatalf("read error lost: %v", err)
	}
	if !e.schedulerNext.IsZero() {
		t.Fatalf("failed schedule retained stale timer %v", e.schedulerNext)
	}
}
