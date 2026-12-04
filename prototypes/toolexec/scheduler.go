package toolexec

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
)

// Result holds the execution result of a single scheduled tool call.
type Result struct {
	CallID    string
	Name      string
	Text      string
	IsError   bool
	Panicked  bool
	FromCache bool
	Err       error
}

// CallSpec describes a tool invocation with explicit hierarchical read/write
// keys and optional intra-batch / validated caching policy.
type CallSpec struct {
	ID          string
	Name        string
	Input       json.RawMessage
	Reads       []string
	Writes      []string
	ScopeID     string
	CachePolicy CachePolicy
	FreshnessFn func(context.Context) (string, error)
	Run         func(context.Context) (Result, error)
}

func normalizedRW(c CallSpec) ([]string, []string) {
	if len(c.Reads) == 0 && len(c.Writes) == 0 {
		// Fail-closed default: unclassified tools act as full barriers.
		return nil, []string{"*"}
	}
	return c.Reads, c.Writes
}

// RunStats captures concurrency and cache behavior for a single batch execution.
type RunStats struct {
	MaxConcurrent int
	CacheHits     int
	Waves         int
}

// Scheduler dispatches tool calls respecting RAW/WAR/WAW hierarchical resource
// hazards and preserving strict model call-index output order.
type Scheduler struct {
	MaxConcurrency int
	Cache          *EpochCache
}

// Execute runs calls via the hierarchical hazard DAG using sync.WaitGroup.Go
// and a bounded semaphore. Panics inside any tool are recovered into Result.
func (s *Scheduler) Execute(ctx context.Context, calls []CallSpec) ([]Result, RunStats) {
	n := len(calls)
	if n == 0 {
		return nil, RunStats{}
	}
	maxConc := s.MaxConcurrency
	if maxConc <= 0 {
		maxConc = 8
	}

	results := make([]Result, n)
	reads := make([][]string, n)
	writes := make([][]string, n)
	for i, c := range calls {
		reads[i], writes[i] = normalizedRW(c)
	}

	// Build RAW/WAR/WAW hazard DAG preserving earlier -> later ordering.
	inDegree := make([]int, n)
	dependents := make([][]int, n)
	for i := range n {
		for j := i + 1; j < n; j++ {
			if Conflicts(reads[i], writes[i], reads[j], writes[j]) {
				dependents[i] = append(dependents[i], j)
				inDegree[j]++
			}
		}
	}

	ready := make([]int, 0, n)
	for i := range n {
		if inDegree[i] == 0 {
			ready = append(ready, i)
		}
	}

	sem := make(chan struct{}, maxConc)
	doneCh := make(chan int, n)
	var wg sync.WaitGroup
	var active atomic.Int32
	var maxObs atomic.Int32
	var cacheHits atomic.Int32
	var waves int

	intraBatch := NewEpochCache() // always safe for pure reads inside same DAG frontier

	dispatch := func(idx int) {
		call := calls[idx]
		rKeys := reads[idx]
		wKeys := writes[idx]

		// Optional intra-batch or validated cross-turn CSE lookup (only for pure reads).
		if len(wKeys) == 0 && s.Cache != nil && call.CachePolicy == CacheValidated {
			if cached, ok := s.Cache.Lookup(ctx, call.ScopeID, call.Name, call.Input, call.CachePolicy, call.FreshnessFn); ok {
				cached.CallID = call.ID
				results[idx] = cached
				cacheHits.Add(1)
				doneCh <- idx
				return
			}
		}
		if len(wKeys) == 0 && call.CachePolicy == CacheIntraBatch {
			if cached, ok := intraBatch.Lookup(ctx, call.ScopeID, call.Name, call.Input, CacheIntraBatch, nil); ok {
				cached.CallID = call.ID
				results[idx] = cached
				cacheHits.Add(1)
				doneCh <- idx
				return
			}
		}

		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			results[idx] = Result{
				CallID:  call.ID,
				Name:    call.Name,
				Text:    ctx.Err().Error(),
				IsError: true,
				Err:     ctx.Err(),
			}
			doneCh <- idx
			return
		}

		wg.Go(func() {
			defer func() {
				<-sem
				active.Add(-1)
				doneCh <- idx
			}()

			cur := active.Add(1)
			for {
				prev := maxObs.Load()
				if cur <= prev || maxObs.CompareAndSwap(prev, cur) {
					break
				}
			}

			res := runSafe(ctx, call)
			results[idx] = res

			if !res.IsError && len(wKeys) == 0 {
				if call.CachePolicy == CacheIntraBatch {
					intraBatch.Store(ctx, call.ScopeID, call.Name, call.Input, rKeys, call.CachePolicy, call.FreshnessFn, res)
				} else if s.Cache != nil && call.CachePolicy == CacheValidated {
					s.Cache.Store(ctx, call.ScopeID, call.Name, call.Input, rKeys, call.CachePolicy, call.FreshnessFn, res)
				}
			}
		})
	}

	remaining := n
	inFlight := 0
	for len(ready) > 0 || remaining > 0 {
		if len(ready) > 0 {
			waves++
			for _, idx := range ready {
				inFlight++
				dispatch(idx)
			}
			ready = ready[:0]
		}
		if remaining == 0 {
			break
		}
		finished := <-doneCh
		remaining--
		inFlight--

		// Any mutations from the finished node advance the epoch on overlapping keys.
		if len(writes[finished]) > 0 {
			if s.Cache != nil {
				s.Cache.InvalidateWrites(writes[finished])
			}
			intraBatch.InvalidateWrites(writes[finished])
		}

		for _, dep := range dependents[finished] {
			inDegree[dep]--
			if inDegree[dep] == 0 {
				ready = append(ready, dep)
			}
		}
	}
	wg.Wait()

	return results, RunStats{
		MaxConcurrent: int(maxObs.Load()),
		CacheHits:     int(cacheHits.Load()),
		Waves:         waves,
	}
}

func runSafe(ctx context.Context, call CallSpec) (res Result) {
	defer func() {
		if r := recover(); r != nil {
			res = Result{
				CallID:   call.ID,
				Name:     call.Name,
				Text:     fmt.Sprintf("tool panic recovered: %v", r),
				IsError:  true,
				Panicked: true,
			}
		}
	}()
	if ctx.Err() != nil {
		return Result{
			CallID:  call.ID,
			Name:    call.Name,
			Text:    ctx.Err().Error(),
			IsError: true,
			Err:     ctx.Err(),
		}
	}
	out, err := call.Run(ctx)
	out.CallID = call.ID
	if out.Name == "" {
		out.Name = call.Name
	}
	if err != nil {
		out.Err = err
		out.IsError = true
		if out.Text == "" {
			out.Text = err.Error()
		}
	}
	return out
}

// RunSequential executes calls strictly one-by-one for baseline comparison.
func RunSequential(ctx context.Context, calls []CallSpec) []Result {
	out := make([]Result, len(calls))
	for i, c := range calls {
		out[i] = runSafe(ctx, c)
	}
	return out
}

// RunCoarseBatches models contiguous safe/unsafe batching (sausheong/harness style):
// consecutive pure-read calls run concurrently, while every mutating/barrier
// call breaks the batch and runs alone sequentially.
func RunCoarseBatches(ctx context.Context, calls []CallSpec, maxConc int) []Result {
	if maxConc <= 0 {
		maxConc = 8
	}
	out := make([]Result, len(calls))
	type batch struct {
		safe  bool
		idxs  []int
	}
	var batches []batch
	for i, c := range calls {
		_, w := normalizedRW(c)
		safe := len(w) == 0
		if safe && len(batches) > 0 && batches[len(batches)-1].safe {
			batches[len(batches)-1].idxs = append(batches[len(batches)-1].idxs, i)
		} else {
			batches = append(batches, batch{safe: safe, idxs: []int{i}})
		}
	}

	sem := make(chan struct{}, maxConc)
	for _, b := range batches {
		if !b.safe || len(b.idxs) == 1 {
			for _, idx := range b.idxs {
				out[idx] = runSafe(ctx, calls[idx])
			}
			continue
		}
		var wg sync.WaitGroup
		for _, idx := range b.idxs {
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				out[idx] = runSafe(ctx, calls[idx])
			})
		}
		wg.Wait()
	}
	return out
}
