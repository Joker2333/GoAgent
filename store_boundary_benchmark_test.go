package agent

import (
	"context"
	"testing"
)

var boundaryBenchmarkSink Boundary

// This is a microbenchmark of actual MemoryStore calls against the same DTO
// fixture, not an end-to-end agent speedup claim. Both paths return defensive
// copies; only the full read copies unrelated history and snapshots.
func BenchmarkMemoryStoreBoundaryRead(b *testing.B) {
	for _, size := range []struct {
		name           string
		runs, messages int
	}{{"Small", 1, 8}, {"History", 32, 64}} {
		fixture := stateCloneBenchmarkFixture(size.runs, size.messages)
		store := NewMemoryStore()
		ctx := context.Background()
		if err := store.Update(ctx, func(st *State) error {
			*st = fixture
			return nil
		}); err != nil {
			b.Fatal(err)
		}
		b.Run(size.name+"/FullState", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				st, err := store.Load(ctx)
				if err != nil {
					b.Fatal(err)
				}
				boundaryBenchmarkSink = st.Boundaries["segment-run-0000"]
			}
		})
		b.Run(size.name+"/Boundary", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				bd, ok, err := store.LoadBoundary(ctx, "segment-run-0000")
				if err != nil || !ok {
					b.Fatalf("boundary missing: %v", err)
				}
				boundaryBenchmarkSink = bd
			}
		})
		_ = store.Close()
	}
}
