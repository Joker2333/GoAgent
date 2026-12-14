package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/Joker2333/GoAgent/go-agent-sdk/internal/notify"
)

func clone[T any](v T) T {
	// Only known DTOs take the non-serializing path. Keep the JSON behavior for
	// other types; never attempt a generic reflective/plugin implementation copy.
	switch value := any(v).(type) {
	case State:
		return any(cloneState(value)).(T)
	case *State:
		return any(stateClonePointer(value, cloneState)).(T)
	case Run:
		return any(cloneRun(value)).(T)
	case Message:
		return any(cloneMessage(value)).(T)
	case []Message:
		return any(stateCloneSlice(value, cloneMessage)).(T)
	case ModelRequest:
		return any(cloneModelRequest(value)).(T)
	case ContextSnapshot:
		return any(cloneContextSnapshot(value)).(T)
	case CompactionInput:
		return any(cloneCompactionInput(value)).(T)
	case CompactionRecord:
		return any(cloneCompactionRecord(value)).(T)
	case json.RawMessage:
		// A nil raw value is absence, not the four bytes spelling JSON null.
		return any(stateCloneSlice(value, nil)).(T)
	}
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var out T
	if err = json.Unmarshal(b, &out); err != nil {
		panic(err)
	}
	return out
}

type MemoryStore struct {
	mu         sync.Mutex
	state      State
	closed     bool
	boundaries notify.Hub
}

// NewMemoryStore explicitly selects non-durable execution, suitable for tests.
func NewMemoryStore() *MemoryStore   { return &MemoryStore{state: NewState()} }
func (m *MemoryStore) Durable() bool { return false }
func (m *MemoryStore) Load(ctx context.Context) (State, error) {
	m.mu.Lock()
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return State{}, err
	}
	if m.closed {
		m.mu.Unlock()
		return State{}, ErrClosed
	}
	// Published states are never mutated: Update clones both before the
	// callback and before publication. Capture that immutable revision, then
	// detach the caller's copy without holding the global writer mutex.
	snapshot := m.state
	m.mu.Unlock()
	return clone(snapshot), nil
}
func (m *MemoryStore) Update(ctx context.Context, fn func(*State) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.closed {
		return ErrClosed
	}
	s := clone(m.state)
	if err := fn(&s); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	committed := clone(s)
	previous := m.state
	m.state = committed
	// Only registered segment keys are inspected. An unrelated commit must not
	// wake every observer; failed/cancelled transactions never publish hints.
	for _, key := range m.boundaries.Keys() {
		segment := SegmentID(key)
		before, hadBefore := previous.Boundaries[segment]
		after, hasAfter := committed.Boundaries[segment]
		if hadBefore != hasAfter || !reflect.DeepEqual(before, after) {
			m.boundaries.Notify(key)
		}
	}
	return nil
}

func (m *MemoryStore) LoadBoundary(ctx context.Context, segment SegmentID) (Boundary, bool, error) {
	m.mu.Lock()
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return Boundary{}, false, err
	}
	if m.closed {
		m.mu.Unlock()
		return Boundary{}, false, ErrClosed
	}
	b, ok := m.state.Boundaries[segment]
	m.mu.Unlock()
	return b.Clone(), ok, nil
}

func (m *MemoryStore) WatchBoundary(segment SegmentID) (<-chan struct{}, func()) {
	return m.boundaries.Watch(string(segment))
}

func (m *MemoryStore) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	m.boundaries.Close()
	return nil
}

var _ BoundaryStore = (*MemoryStore)(nil)

type realClock struct{}

func (realClock) Now() time.Time { return time.Now().UTC() }

// monotonicClock is the engine's default clock. Wall clocks step backwards
// (NTP corrections, a VM resuming from sleep) while the ledger records
// CreatedAt/UpdatedAt pairs whose order hosts and tests rely on; a settled
// operation whose UpdatedAt precedes its CreatedAt is then a pure clock
// artifact. Inside one engine process time therefore never moves back: a
// reading that is not after the previous one is bumped by a nanosecond. The
// skew this can introduce equals the size of a backward step and stays far
// below any timeout or TTL the engine enforces. A host-supplied Clock is
// wrapped in nothing and keeps its own semantics.
type monotonicClock struct {
	mu   sync.Mutex
	last time.Time
}

func (c *monotonicClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now().UTC()
	if !now.After(c.last) {
		now = c.last.Add(time.Nanosecond)
	}
	c.last = now
	return now
}

type randomIDs struct{}

func (randomIDs) NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

type synchronizedIDs struct {
	mu     sync.Mutex
	source IDSource
}

func (s *synchronizedIDs) NewID() string { s.mu.Lock(); defer s.mu.Unlock(); return s.source.NewID() }
func validTransition(from, to RunState) bool {
	switch from {
	case Created:
		return to == Running || to == Suspended || to == Cancelled
	case Running:
		return to == Waiting || to == Suspended || to == Cancelling || to == Completed || to == Failed
	case Waiting:
		return to == Running || to == Suspended || to == Cancelling || to == Cancelled || to == Failed
	case Suspended:
		return to == Running || to == Cancelled || to == Failed
	case Cancelling:
		return to == Waiting || to == Cancelled || to == Suspended
	default:
		return false
	}
}
func transition(r *Run, to RunState) error {
	if !validTransition(r.State, to) {
		return fmt.Errorf("invalid run transition %s -> %s", r.State, to)
	}
	r.State = to
	return nil
}
func appendEvent(s *State, r Run, kind, detail string, clock Clock, op OperationID, req RequestID) {
	s.NextCursor++
	s.Events = append(s.Events, Event{Cursor: s.NextCursor, RunID: r.ID, SegmentID: r.SegmentID, Kind: kind, Detail: detail, Time: clock.Now(), OperationID: op, RequestID: req})
}
