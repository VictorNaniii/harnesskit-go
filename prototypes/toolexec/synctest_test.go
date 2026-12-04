package toolexec

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestSchedulerParallelSpeedupAndCancel_Synctest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		mkCall := func(id string, reads, writes []string, d time.Duration) CallSpec {
			return CallSpec{
				ID:     id,
				Name:   "op_" + id,
				Reads:  reads,
				Writes: writes,
				Run: func(ctx context.Context) (Result, error) {
					select {
					case <-time.After(d):
						return Result{Text: id}, nil
					case <-ctx.Done():
						return Result{IsError: true, Err: ctx.Err()}, ctx.Err()
					}
				},
			}
		}

		// Disjoint writes (a, b, c) + read (d) all run in one 50ms wave, followed by
		// dependent read(a) in second 50ms wave = 100ms total virtual time vs 250ms sequential!
		calls := []CallSpec{
			mkCall("w_a", nil, []string{"fs:/repo/a.go"}, 50*time.Millisecond),
			mkCall("w_b", nil, []string{"fs:/repo/b.go"}, 50*time.Millisecond),
			mkCall("w_c", nil, []string{"fs:/repo/c.go"}, 50*time.Millisecond),
			mkCall("r_d", []string{"fs:/repo/d.go"}, nil, 50*time.Millisecond),
			mkCall("r_a", []string{"fs:/repo/a.go"}, nil, 50*time.Millisecond),
		}

		sched := &Scheduler{MaxConcurrency: 4}
		start := time.Now()
		res, stats := sched.Execute(ctx, calls)
		elapsed := time.Since(start)

		if elapsed != 100*time.Millisecond {
			t.Fatalf("expected virtual time 100ms, got %s", elapsed)
		}
		if stats.MaxConcurrent != 4 {
			t.Fatalf("expected max concurrency 4, got %d", stats.MaxConcurrent)
		}
		for i, r := range res {
			if r.IsError {
				t.Fatalf("call %d failed unexpectedly: %+v", i, r)
			}
		}
	})
}

func TestSchedulerCancellationNoGoroutineLeak_Synctest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()

		var started atomic.Int32
		calls := []CallSpec{
			{
				ID:    "slow1",
				Name:  "slow",
				Reads: []string{"fs:/a"},
				Run: func(ctx context.Context) (Result, error) {
					started.Add(1)
					<-ctx.Done()
					return Result{}, ctx.Err()
				},
			},
			{
				ID:    "slow2",
				Name:  "slow",
				Reads: []string{"fs:/b"},
				Run: func(ctx context.Context) (Result, error) {
					started.Add(1)
					<-ctx.Done()
					return Result{}, ctx.Err()
				},
			},
			{
				ID:     "blocked_write",
				Name:   "write",
				Writes: []string{"fs:/a"},
				Run: func(ctx context.Context) (Result, error) {
					return Result{Text: "should not succeed"}, nil
				},
			},
		}

		sched := &Scheduler{MaxConcurrency: 4}
		var wg sync.WaitGroup
		var res []Result
		wg.Go(func() {
			res, _ = sched.Execute(ctx, calls)
		})

		synctest.Wait()
		time.Sleep(30 * time.Millisecond)
		wg.Wait()

		if started.Load() != 2 {
			t.Fatalf("expected 2 concurrent starters, got %d", started.Load())
		}
		if len(res) != 3 || !res[0].IsError || !res[1].IsError || !res[2].IsError {
			t.Fatalf("expected all 3 calls canceled cleanly: %+v", res)
		}
		// synctest.Test fails automatically if any goroutine leaked inside bubble.
	})
}
