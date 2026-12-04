package toolexec

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func buildMixedToolBatch() []CallSpec {
	noop := func(ctx context.Context) (Result, error) {
		return Result{Text: "ok"}, nil
	}
	return []CallSpec{
		{ID: "0", Name: "write_a", Writes: []string{"fs:/repo/a.go"}, Run: noop},
		{ID: "1", Name: "write_b", Writes: []string{"fs:/repo/b.go"}, Run: noop},
		{ID: "2", Name: "write_c", Writes: []string{"fs:/repo/c.go"}, Run: noop},
		{ID: "3", Name: "read_d", Reads: []string{"fs:/repo/d.go"}, Run: noop},
		{ID: "4", Name: "read_a", Reads: []string{"fs:/repo/a.go"}, Run: noop},
		{ID: "5", Name: "read_e", Reads: []string{"fs:/repo/e.go"}, Run: noop},
		{ID: "6", Name: "write_f", Writes: []string{"fs:/repo/f.go"}, Run: noop},
		{ID: "7", Name: "read_b", Reads: []string{"fs:/repo/b.go"}, Run: noop},
	}
}

func BenchmarkScheduler_HierarchicalDAG_8Calls(b *testing.B) {
	calls := buildMixedToolBatch()
	sched := &Scheduler{MaxConcurrency: 8}
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		res, _ := sched.Execute(ctx, calls)
		if len(res) != 8 {
			b.Fatal("bad len")
		}
	}
}

func BenchmarkScheduler_CoarseBatch_8Calls(b *testing.B) {
	calls := buildMixedToolBatch()
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		res := RunCoarseBatches(ctx, calls, 8)
		if len(res) != 8 {
			b.Fatal("bad len")
		}
	}
}

func BenchmarkEpochCache_ConcurrentBlackboard(b *testing.B) {
	cache := NewEpochCache()
	ctx := context.Background()
	args := json.RawMessage(`{"path":"pkg/server.go"}`)
	fresh := func(context.Context) (string, error) { return "etag-1", nil }
	cache.Store(ctx, "shared", "read_file", args, []string{"fs:/repo/pkg/server.go"}, CacheValidated, fresh, Result{Text: "pkg"})

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			res, ok := cache.Lookup(ctx, "shared", "read_file", args, CacheValidated, fresh)
			if !ok || !res.FromCache {
				b.Fatal("cache miss")
			}
		}
	})
}

func TestSchedulerWallClockComparison_SimulatedIO(t *testing.T) {
	// Realistic 1ms simulated disk/tool I/O per call across 8 mixed calls
	// (4 disjoint writes + 4 reads, 2 reads depending on prior writes).
	ioWork := func(ctx context.Context) (Result, error) {
		time.Sleep(2 * time.Millisecond)
		return Result{Text: "ok"}, nil
	}
	calls := make([]CallSpec, 8)
	base := buildMixedToolBatch()
	for i := range base {
		base[i].Run = ioWork
		calls[i] = base[i]
	}

	ctx := context.Background()
	t0 := time.Now()
	RunSequential(ctx, calls)
	seqDur := time.Since(t0)

	t1 := time.Now()
	RunCoarseBatches(ctx, calls, 8)
	coarseDur := time.Since(t1)

	t2 := time.Now()
	sched := &Scheduler{MaxConcurrency: 8}
	_, stats := sched.Execute(ctx, calls)
	dagDur := time.Since(t2)

	t.Logf("8-call mixed batch (2ms/op I/O): Sequential=%s CoarseBatch=%s HierarchicalDAG=%s (waves=%d maxConc=%d speedup=%.2fx vs seq, %.2fx vs coarse)",
		seqDur, coarseDur, dagDur, stats.Waves, stats.MaxConcurrent,
		float64(seqDur)/float64(dagDur), float64(coarseDur)/float64(dagDur))
	_ = fmt.Sprintf
}
