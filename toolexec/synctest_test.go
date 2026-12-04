package toolexec

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VictorNaniii/harnesskit-go/tool"
)

func TestSchedulerParallelSpeedupAndCancel_Synctest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		mkCall := func(id string, reads, writes []string, d time.Duration) CallSpec {
			return CallSpec{
				ID: id, Name: "op_" + id, Reads: reads, Writes: writes,
				Run: func(ctx context.Context) (tool.Result, error) {
					select {
					case <-time.After(d):
						return tool.Result{Text: id}, nil
					case <-ctx.Done():
						return tool.Result{IsError: true}, ctx.Err()
					}
				},
			}
		}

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

		if elapsed != 100*time.Millisecond || stats.MaxConcurrent != 4 {
			t.Fatalf("unexpected virtual timing: elapsed=%s maxConc=%d", elapsed, stats.MaxConcurrent)
		}
		for i, r := range res {
			if r.Result.IsError {
				t.Fatalf("call %d failed: %+v", i, r)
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
				ID: "s1", Name: "slow", Reads: []string{"fs:/a"},
				Run: func(ctx context.Context) (tool.Result, error) {
					started.Add(1)
					<-ctx.Done()
					return tool.Result{}, ctx.Err()
				},
			},
			{
				ID: "s2", Name: "slow", Reads: []string{"fs:/b"},
				Run: func(ctx context.Context) (tool.Result, error) {
					started.Add(1)
					<-ctx.Done()
					return tool.Result{}, ctx.Err()
				},
			},
			{
				ID: "blocked", Name: "write", Writes: []string{"fs:/a"},
				Run: func(context.Context) (tool.Result, error) {
					return tool.Result{Text: "unexpected"}, nil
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

		if started.Load() != 2 || len(res) != 3 || !res[0].Result.IsError || !res[2].Result.IsError {
			t.Fatalf("unexpected cancel result: started=%d res=%+v", started.Load(), res)
		}
	})
}
