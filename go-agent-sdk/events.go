package agent

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// LagError means the consumer must reopen a subscription from LastCursor.
// Events remain available in the store; no audit event is silently dropped.
type LagError struct{ LastCursor Cursor }

func (e *LagError) Error() string {
	return fmt.Sprintf("subscription lagged; resume from cursor %d", e.LastCursor)
}

type Subscription struct {
	Events <-chan Event
	Errors <-chan error
	cancel context.CancelFunc
	once   sync.Once
}

func (s *Subscription) Close() { s.once.Do(s.cancel) }

// Subscribe observes this stable Run identity across segments. It does not own
// execution and closing it never cancels or resumes a Run.
func (h *RunHandle) Subscribe(ctx context.Context, cursor Cursor) (*Subscription, error) {
	st, err := h.engine.cfg.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	if _, ok := st.Runs[h.runID]; !ok {
		return nil, ErrNotFound
	}
	if cursor > st.NextCursor {
		return nil, ErrCursorExpired
	}
	child, cancel := context.WithCancel(ctx)
	events := make(chan Event, h.engine.cfg.EventBuffer)
	errs := make(chan error, 1)
	sub := &Subscription{Events: events, Errors: errs, cancel: cancel}
	go func() {
		defer close(events)
		defer close(errs)
		defer cancel()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		position := cursor
		lastDelivered := cursor
		for {
			state, err := h.engine.cfg.Store.Load(child)
			if err != nil {
				if child.Err() == nil {
					errs <- err
				}
				return
			}
			for _, ev := range state.Events {
				if ev.Cursor <= position {
					continue
				}
				if ev.RunID != h.runID {
					position = ev.Cursor
					continue
				}
				select {
				case events <- ev:
					position = ev.Cursor
					lastDelivered = ev.Cursor
				default:
					errs <- &LagError{LastCursor: lastDelivered}
					return
				}
			}
			if run := state.Runs[h.runID]; run.State.Terminal() {
				return
			}
			select {
			case <-child.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return sub, nil
}

// Operations returns recorded results only. It never re-executes tools.
func (e *Engine) Operations(ctx context.Context, id RunID, scope Scope) ([]Operation, error) {
	st, err := e.cfg.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	r, ok := st.Runs[id]
	if !ok || r.Scope != scope {
		return nil, ErrNotFound
	}
	result := make([]Operation, 0, len(r.Operations))
	for _, oid := range r.Operations {
		result = append(result, st.Operations[oid])
	}
	return result, nil
}

// Requests returns snapshots and settled usage for diagnostics, not a replay
// execution mechanism. The host must protect Store access like its credentials.
func (e *Engine) Requests(ctx context.Context, id RunID, scope Scope) ([]RequestRecord, error) {
	st, err := e.cfg.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	r, ok := st.Runs[id]
	if !ok || r.Scope != scope {
		return nil, ErrNotFound
	}
	result := make([]RequestRecord, 0, len(r.RequestIDs))
	for _, rid := range r.RequestIDs {
		result = append(result, st.Requests[rid])
	}
	return result, nil
}
