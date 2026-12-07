package kit

import (
	"context"
	"fmt"
	"sync"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

// DisplayDelta is unverified, ephemeral model text, NOT an execution result,
// successful final answer, tool proposal, approval, or durable audit record.
// Sequence is local to one Display and includes dropped/closed observations.
type DisplayDelta struct {
	Sequence  uint64
	RunID     agent.RunID
	SegmentID agent.SegmentID
	RequestID agent.RequestID
	AttemptID string
	Purpose   string
	Text      string
}

// Display is a bounded, single-consumer display queue shared by wrapped models.
// It never blocks execution on a slow UI. Overflow is explicit through Dropped
// and sequence gaps; it is intentionally unsuitable for audit/reconstruction.
// Individual deltas larger than 64 KiB are also dropped, never truncated.
// Use RunHandle.Subscribe for durable audit events and its LagError contract.
// Model text can contain sensitive user/tool data: route by RunID and enforce
// host identity before forwarding it to a UI. It is not a tenant authorization.
type Display struct {
	mu       sync.Mutex
	frames   chan DisplayDelta
	sequence uint64
	dropped  uint64
	closed   bool
}

// NewDisplay uses a host-selected bounded queue. No goroutine is started.
func NewDisplay(capacity int) (*Display, error) {
	if capacity < 1 || capacity > 65536 {
		return nil, fmt.Errorf("kit: display capacity must be between 1 and 65536")
	}
	return &Display{frames: make(chan DisplayDelta, capacity)}, nil
}

func (d *Display) Frames() <-chan DisplayDelta { return d.frames }
func (d *Display) Dropped() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dropped
}

// Close stops this observer only. It neither cancels requests nor closes models.
// Buffered frames remain readable. Close is safe to race with provider callbacks.
func (d *Display) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.closed {
		d.closed = true
		close(d.frames)
	}
}

func (d *Display) publish(r agent.ModelRequest, text string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sequence++
	if d.closed || len(text) > 64*1024 {
		d.dropped++
		return
	}
	frame := DisplayDelta{Sequence: d.sequence, RunID: r.RunID, SegmentID: r.SegmentID,
		RequestID: r.ID, AttemptID: r.AttemptID, Purpose: r.Purpose, Text: text}
	select {
	case d.frames <- frame:
	default:
		d.dropped++
	}
}

// Wrap forwards the original request, response and callback contract unchanged.
// It never consumes tool calls or changes Complete/usage/errors. Partial text may
// be displayed before a failed stream; the runtime boundary remains authoritative.
func (d *Display) Wrap(model agent.Model) (agent.Model, error) {
	if d == nil || nilPlugin(model) {
		return nil, fmt.Errorf("kit: display and nonnil model are required")
	}
	return agent.ModelFunc(func(ctx context.Context, r agent.ModelRequest, emit func(agent.ModelDelta) error) (agent.ModelResponse, error) {
		return model.Generate(ctx, r, func(delta agent.ModelDelta) error {
			d.publish(r, delta.Text)
			if emit != nil {
				return emit(delta)
			}
			return nil
		})
	}), nil
}
