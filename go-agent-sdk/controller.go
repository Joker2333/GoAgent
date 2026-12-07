package agent

import (
	"context"
	"fmt"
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
	inflight    bool
	ioCancel    context.CancelFunc
	stop        string
	lastActive  time.Time
	ioSequence  uint64
	activeIO    ioIdentity
}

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
				if err := c.acceptControl("cancel"); err != nil {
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
			if err := c.acceptControl("cancel"); err != nil {
				c.err = err
				return
			}
		case out := <-c.results:
			if out.owner != c.activeIO || out.owner.sequence == 0 {
				c.err = ErrConflict
				return
			}
			c.inflight = false
			if c.ioCancel != nil {
				c.ioCancel()
				c.ioCancel = nil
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
	c.ioSequence++
	owner := ioIdentity{sequence: c.ioSequence, epoch: c.epoch, segment: c.segment, kind: kind}
	c.activeIO = owner
	c.ioCancel = cancel
	c.inflight = true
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
