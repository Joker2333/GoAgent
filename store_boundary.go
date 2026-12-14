package agent

import "context"

// BoundaryStore is an optional Store capability for efficient segment-bound
// observation. Reads return detached committed data. WatchBoundary returns a
// one-shot wake-up hint and an idempotent unsubscribe function; it must wake
// after a successful change to that segment's boundary or after Store.Close.
// Register before LoadBoundary to avoid losing a completion between read/wait.
// Watches do not own execution, acknowledge a result, or replace durable data.
// Stores that do not implement it remain supported through Store.Load polling.
type BoundaryStore interface {
	LoadBoundary(context.Context, SegmentID) (Boundary, bool, error)
	WatchBoundary(SegmentID) (<-chan struct{}, func())
}
