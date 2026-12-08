package agent

import (
	"context"
	"time"

	"github.com/Joker2333/GoAgent/go-agent-sdk/internal/notify"
)

// observerSignals carries only error/close wake-up hints, never execution state.
// It is embedded as an Engine field; successful boundaries are signalled by the
// Store only after commit. Both notifiers are keyed and release cancelled waits.
type observerSignals struct{ hub notify.Hub }

func (e *Engine) notifyObserverErrors(ids ...RunID) {
	if len(ids) == 0 {
		e.observerSignals.hub.Notify("global")
		return
	}
	for _, id := range ids {
		e.observerSignals.hub.Notify("run/" + string(id))
	}
}

func (h *RunHandle) awaitBoundary(ctx context.Context) (Boundary, error) {
	store, native := h.engine.cfg.Store.(BoundaryStore)
	if !native {
		return h.awaitBoundaryPolling(ctx)
	}
	for {
		// Register all hints before the durable read/error check. This works
		// for completion before entry, during registration, and after the read.
		changed, unwatch := store.WatchBoundary(h.segment)
		runError, unwatchRun := h.engine.observerSignals.hub.Watch("run/" + string(h.runID))
		globalError, unwatchGlobal := h.engine.observerSignals.hub.Watch("global")
		cleanup := func() { unwatch(); unwatchRun(); unwatchGlobal() }
		// An actor error takes precedence over a parked boundary: the watchdog
		// suspends orphaned runs so they are recoverable, but observers must
		// still see the failure loudly. runErrors only exists between an actor
		// death and the next launch, so normal suspensions are unaffected.
		if err := h.boundaryError(); err != nil {
			cleanup()
			return Boundary{}, err
		}
		b, ok, err := store.LoadBoundary(ctx, h.segment)
		if err != nil {
			cleanup()
			return Boundary{}, err
		}
		if ok {
			cleanup()
			return b, nil
		}
		h.engine.mu.Lock()
		closed := h.engine.closed
		h.engine.mu.Unlock()
		if closed {
			cleanup()
			return Boundary{}, ErrClosed
		}
		var done <-chan struct{}
		if h.controller != nil {
			done = h.controller.done
		}
		select {
		case <-ctx.Done():
			cleanup()
			return Boundary{}, ctx.Err()
		case <-changed:
		case <-runError:
		case <-globalError:
		case <-done:
			// A controller may legitimately yield into Waiting without a
			// segment boundary. Do not spin on its permanently closed done.
			cleanup()
			if err := h.boundaryError(); err != nil {
				return Boundary{}, err
			}
			return h.awaitBoundaryAfterYield(ctx, store)
		}
		cleanup()
	}
}

// A copied handle without the old actor still observes the same durable segment
// and engine error stream. Never mutate the public handle (multiple observers
// may share it), and never launch a replacement actor from an observer.
func (h *RunHandle) awaitBoundaryAfterYield(ctx context.Context, _ BoundaryStore) (Boundary, error) {
	next := *h
	next.controller = nil
	return next.awaitBoundary(ctx)
}

func (h *RunHandle) boundaryError() error {
	if h.controller != nil {
		select {
		case <-h.controller.done:
			if h.controller.err != nil {
				return h.controller.err
			}
		default:
		}
	}
	return h.engine.asyncError(h.runID)
}

// The optional capability is deliberately additive. A legacy/fault-injecting
// Store wrapper must retain its observable Load behavior instead of being
// bypassed by unwrapping it to a native adapter.
func (h *RunHandle) awaitBoundaryPolling(ctx context.Context) (Boundary, error) {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		st, err := h.engine.cfg.Store.Load(ctx)
		if err != nil {
			return Boundary{}, err
		}
		if err = h.boundaryError(); err != nil {
			return Boundary{}, err
		}
		if b, ok := st.Boundaries[h.segment]; ok {
			return b, nil
		}
		select {
		case <-ctx.Done():
			return Boundary{}, ctx.Err()
		case <-ticker.C:
		}
	}
}
