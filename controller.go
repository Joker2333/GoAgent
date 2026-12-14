package agent

import (
	"context"
	"fmt"
	"sync"
	"time"
)

type controlRequest struct {
	kind string
	ack  chan error
}
type ioResult struct {
	kind     string
	owner    ioIdentity
	request  RequestID
	response ModelResponse
	decision Decision
	op       Operation
	result   ToolResult
	found    bool
	verdict  Verdict
	err      error
}
type controller struct {
	engine      *Engine
	ctx         context.Context
	run         Run
	epoch       uint64
	segment     SegmentID
	controls    chan controlRequest
	controlWake chan struct{}
	results     chan ioResult
	done        chan struct{}
	err         error
	ioMu        sync.Mutex // guards the I/O-slot fields; the scheduler watchdog reads them
	inflight    bool
	ioCancel    context.CancelFunc
	ioStarted   time.Time
	// ioLimit is the configured deadline the in-flight step was launched
	// with, captured under ioMu at launch so the scheduler watchdog never
	// reads c.run (owned by the controller goroutine, rewritten by commit
	// outside e.mu).
	ioLimit    time.Duration
	stop       string
	lastActive time.Time
	ioSequence uint64
	activeIO   ioIdentity
}

// staleIOGrace bounds how far past its own deadline an I/O step may run before
// the scheduler watchdog aborts it. Provider-side hangs (a gateway holding the
// connection open) can outlive request timeouts without this.
const staleIOGrace = 90 * time.Second

// ExecutionEpoch identifies the actor lease; sequence identifies one frozen
// I/O step within it. A late or duplicated outcome cannot settle a newer step.
type ioIdentity struct {
	sequence uint64
	epoch    uint64
	segment  SegmentID
	kind     string
}

func newController(e *Engine, ctx context.Context, r Run) *controller {
	c := &controller{engine: e, ctx: ctx, run: clone(r), segment: r.SegmentID, epoch: r.ExecutionEpoch, controls: make(chan controlRequest), controlWake: make(chan struct{}, 1), results: make(chan ioResult, 1), done: make(chan struct{}), lastActive: e.cfg.Clock.Now()}
	return c
}

// The mailbox carries a durable-ledger hint, not a lossy control payload.
// Coalescing pause/cancel is safe because receivers reread StopIntents and
// cancellation always wins in that transactionally committed map.
func (c *controller) notifyControl() {
	select {
	case c.controlWake <- struct{}{}:
	default:
	}
}

// applyRecordedStop hands an admission that was refused only because a stop is
// on record over to that stop. The stop, not a budget, owns the outcome: a
// pause landing between a step's planning and its admission used to end as
// "budget_exhausted", which a later start renews instead of resuming.
func (c *controller) applyRecordedStop(kind string) error {
	if kind == "" {
		return nil
	}
	return c.acceptControl(kind)
}

// stopAfterContext applies the stop that a cancelled root context means. The
// context is the caller's intent to stop the run; a host that recorded a
// pause just before (a dispatcher stop parks its work and cancels the task
// context right after) asked for a pause, and must get one — the race between
// the two was decided by select order and turned parked trees into cancelled
// ones.
func (c *controller) stopAfterContext() error {
	st, err := c.state()
	if err != nil {
		return err
	}
	if st.StopIntents[c.run.ID] == "pause" {
		return c.handleControl("pause")
	}
	return c.acceptControl("cancel")
}

func (c *controller) handleControl(kind string) error {
	if c.stop == "cancel" || c.stop == kind {
		return nil
	}
	return c.acceptControl(kind)
}
func (c *controller) receiveControlWake() error {
	st, err := c.state()
	if err != nil {
		return err
	}
	r, exists := st.Runs[c.run.ID]
	if !exists || r.ExecutionEpoch != c.epoch || r.SegmentID != c.segment {
		return ErrConflict
	}
	if kind := st.StopIntents[r.ID]; kind != "" {
		return c.handleControl(kind)
	}
	if budgetTimeExceeded(st, r, c.engine.cfg.Clock.Now()) && c.ioCancel != nil {
		c.ioCancel()
	}
	return nil
}
func (c *controller) control(ctx context.Context, kind string) error {
	req := controlRequest{kind: kind, ack: make(chan error, 1)}
	select {
	case <-c.done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	case c.controls <- req:
	}
	select {
	case err := <-req.ack:
		return err
	case <-c.done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (c *controller) loop() {
	defer func() {
		if p := recover(); p != nil {
			c.err = fmt.Errorf("controller panic: %v", p)
		}
		if c.ioCancel != nil {
			c.ioCancel()
		}
		c.engine.mu.Lock()
		if c.engine.controllers[c.run.ID] == c {
			delete(c.engine.controllers, c.run.ID)
			if c.err != nil {
				if c.engine.runErrors == nil {
					c.engine.runErrors = map[RunID]error{}
				}
				c.engine.runErrors[c.run.ID] = c.err
			}
		}
		c.engine.mu.Unlock()
		close(c.done)
		c.engine.notifyObserverErrors(c.run.ID)
		c.engine.notifyScheduler()
	}()
	ctxDone := c.ctx.Done()
	if c.run.CancellationRequested {
		if err := c.acceptControl("cancel"); err != nil {
			c.err = err
			return
		}
	}
	for {
		if !c.inflight {
			// Process queued controls before dispatch. Dispatch commits in this actor define ordering.
			select {
			case q := <-c.controls:
				err := c.handleControl(q.kind)
				q.ack <- err
				if err != nil {
					c.err = err
					return
				}
			case <-c.controlWake:
				if err := c.receiveControlWake(); err != nil {
					c.err = err
					return
				}
			case <-ctxDone:
				ctxDone = nil
				if err := c.stopAfterContext(); err != nil {
					c.err = err
					return
				}
			default:
			}
			if c.stop != "" {
				st, err := c.state()
				if err != nil {
					c.err = err
					return
				}
				unknown, err := unresolvedOperation(st, c.run)
				if err != nil {
					c.err = err
					return
				}
				if unknown != "" {
					if err := c.suspend(ReasonReconcile, "in-flight action result unknown", unknown); err != nil {
						c.err = err
					}
					return
				}
				if c.stop == "pause" {
					c.err = c.suspend(ReasonPause, "paused by host", "")
				} else {
					c.err = c.finish(Cancelled, ReasonCancel, c.run.Result)
				}
				return
			}
			if err := c.next(); err != nil {
				c.err = err
				return
			}
			if c.run.State == Suspended || c.run.State == Waiting || c.run.State.Terminal() {
				return
			}
			if !c.inflight {
				continue
			}
		}
		select {
		case q := <-c.controls:
			err := c.handleControl(q.kind)
			q.ack <- err
			if err != nil {
				c.err = err
				return
			}
		case <-c.controlWake:
			if err := c.receiveControlWake(); err != nil {
				c.err = err
				return
			}
		case <-ctxDone:
			ctxDone = nil
			if err := c.stopAfterContext(); err != nil {
				c.err = err
				return
			}
		case out := <-c.results:
			if out.owner != c.activeIO || out.owner.sequence == 0 {
				c.err = ErrConflict
				return
			}
			c.ioMu.Lock()
			c.inflight = false
			c.ioStarted = time.Time{}
			c.ioLimit = 0
			cancel := c.ioCancel
			c.ioCancel = nil
			c.ioMu.Unlock()
			if cancel != nil {
				cancel()
			}
			if err := c.observe(out); err != nil {
				c.err = err
				return
			}
			if c.run.State == Suspended || c.run.State == Waiting || c.run.State.Terminal() {
				return
			}
		}
	}
}

func (c *controller) spawn(kind string, timeout time.Duration, fn func(context.Context) ioResult) error {
	if c.inflight {
		return fault("invariant", "a unit may have only one active I/O step")
	}
	ctx, cancel, err := c.ioContext(timeout)
	if err != nil {
		return err
	}
	c.ioMu.Lock()
	c.ioSequence++
	owner := ioIdentity{sequence: c.ioSequence, epoch: c.epoch, segment: c.segment, kind: kind}
	c.activeIO = owner
	c.ioCancel = cancel
	c.ioStarted = c.engine.cfg.Clock.Now()
	c.ioLimit = timeout
	c.inflight = true
	c.ioMu.Unlock()
	go func() {
		out := ioResult{kind: kind}
		func() {
			defer func() {
				if p := recover(); p != nil {
					out.err = fmt.Errorf("%s panic: %v", kind, p)
				}
			}()
			out = fn(ctx)
			out.kind = kind
		}()
		out.owner = owner
		select {
		case c.results <- out:
		case <-c.done:
		}
	}()
	return nil
}
func (c *controller) observe(out ioResult) error {
	if out.owner != c.activeIO || out.owner.sequence == 0 || out.owner.epoch != c.epoch || out.owner.segment != c.segment || out.owner.kind != out.kind {
		return ErrConflict
	}
	// Retire before observing: even an observer error cannot accept it twice.
	c.activeIO = ioIdentity{}
	if st, err := c.state(); err != nil {
		return err
	} else if kind := st.StopIntents[c.run.ID]; kind != "" && c.stop != kind {
		if err := c.acceptControl(kind); err != nil {
			return err
		}
	}
	switch out.kind {
	case "prepare", "prepare_check", "prepare_host":
		return c.observePrepared(out)
	case "authorize":
		return c.observeAuthorized(out)
	case "tool":
		return c.observeTool(out)
	case "lookup":
		return c.observeLookup(out)
	case "model":
		return c.observeModel(out)
	case "verify":
		return c.observeVerification(out)
	default:
		return fmt.Errorf("unexpected I/O completion: %s", out.kind)
	}
}

// staleIO reports whether the active I/O step outlived its own deadline plus
// grace. The scheduler watchdog uses it to abort provider-side hangs that no
// client-side timeout reached (a wedged colony once held an in-flight request
// past every configured deadline).
//
// It runs on the scheduler goroutine and must not touch c.run: that field is
// owned by the controller goroutine and rewritten by commit outside e.mu, so
// reading it here raced (detected under -race in TestTreeContext…Pause). The
// deadline is the one the step was launched with, captured under ioMu in
// spawn; it is the configured budget timeout of that step kind (clamping to
// the remaining budget happens only in ioContext, and a shorter live deadline
// fires before the watchdog ever needs to).
func (c *controller) staleIO(now time.Time) bool {
	c.ioMu.Lock()
	defer c.ioMu.Unlock()
	if !c.inflight || c.ioStarted.IsZero() {
		return false
	}
	if c.ioLimit <= 0 {
		return false
	}
	return now.Sub(c.ioStarted) > c.ioLimit+staleIOGrace
}

func (c *controller) abortStaleIO() {
	c.ioMu.Lock()
	cancel := c.ioCancel
	c.ioMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *Engine) anyIOActive() bool {
	for _, c := range e.controllers {
		c.ioMu.Lock()
		active := c.inflight
		c.ioMu.Unlock()
		if active {
			return true
		}
	}
	return false
}
