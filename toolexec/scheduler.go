package toolexec

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/VictorNaniii/harnesskit-go/tool"
)

// Result holds the execution outcome of one scheduled tool invocation.
type Result struct {
	CallID    string
	Name      string
	Result    tool.Result
	Panicked  bool
	FromCache bool
	Err       error
}

// CallSpec describes a tool call with hierarchical resource keys and optional caching.
type CallSpec struct {
	ID          string
	Name        string
	Input       json.RawMessage
	Reads       []string
	Writes      []string
	ScopeID     string
	CachePolicy CachePolicy
	FreshnessFn FreshnessFn
	Run         func(context.Context) (tool.Result, error)
}

// NewCallSpecFromEntry constructs a CallSpec from a compiled *tool.Entry.
func NewCallSpecFromEntry(
	id string,
	entry *tool.Entry,
	input json.RawMessage,
	scopeID string,
	policy CachePolicy,
	freshFn FreshnessFn,
) CallSpec {
	reads, writes := entry.Keys(input)
	return CallSpec{
		ID:          id,
		Name:        entry.Name(),
		Input:       input,
		Reads:       reads,
		Writes:      writes,
		ScopeID:     scopeID,
		CachePolicy: policy,
		FreshnessFn: freshFn,
		Run: func(ctx context.Context) (tool.Result, error) {
			return entry.Execute(ctx, input)
		},
	}
}

func normalizedRW(c CallSpec) ([]string, []string) {
	if len(c.Reads) == 0 && len(c.Writes) == 0 {
		// Fail-closed default: unclassified tools serialize as full barriers.
		return nil, []string{"*"}
	}
	return c.Reads, c.Writes
}

// RunStats records observed parallelism and cache reuse across a batch run.
type RunStats struct {
	MaxConcurrent int
	CacheHits     int
	Waves         int
}

// Scheduler dispatches tool calls respecting RAW/WAR/WAW hierarchical resource
// hazards and returning results in strict model call-index order.
type Scheduler struct {
	MaxConcurrency int
	Cache          *EpochCache
}

// Execute runs calls via the RAW/WAR/WAW DAG using sync.WaitGroup.Go, bounded
// concurrency, panic recovery, and index-addressed zero-mutex result slots.
func (s *Scheduler) Execute(ctx context.Context, calls []CallSpec) ([]Result, RunStats) {
	n := len(calls)
	if n == 0 {
		return nil, RunStats{}
	}
	maxConc := 8
	if s != nil && s.MaxConcurrency > 0 {
		maxConc = s.MaxConcurrency
	}
	var cache *EpochCache
	if s != nil {
		cache = s.Cache
	}

	results := make([]Result, n)
	reads := make([][]string, n)
	writes := make([][]string, n)
	for i, c := range calls {
		reads[i], writes[i] = normalizedRW(c)
	}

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

	intraBatch := NewEpochCache()

	dispatch := func(idx int) {
		call := calls[idx]
		rKeys := reads[idx]
		wKeys := writes[idx]

		if len(wKeys) == 0 && cache != nil && call.CachePolicy == CacheValidated {
			if cached, ok := cache.Lookup(ctx, call.ScopeID, call.Name, call.Input, call.CachePolicy, call.FreshnessFn); ok {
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
				CallID: call.ID,
				Name:   call.Name,
				Result: tool.Result{Text: ctx.Err().Error(), IsError: true},
				Err:    ctx.Err(),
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

			if res.Err == nil && !res.Result.IsError && len(wKeys) == 0 {
				if call.CachePolicy == CacheIntraBatch {
					intraBatch.Store(ctx, call.ScopeID, call.Name, call.Input, rKeys, call.CachePolicy, call.FreshnessFn, res)
				} else if cache != nil && call.CachePolicy == CacheValidated {
					cache.Store(ctx, call.ScopeID, call.Name, call.Input, rKeys, call.CachePolicy, call.FreshnessFn, res)
				}
			}
		})
	}

	remaining := n
	for len(ready) > 0 || remaining > 0 {
		if len(ready) > 0 {
			waves++
			for _, idx := range ready {
				dispatch(idx)
			}
			ready = ready[:0]
		}
		if remaining == 0 {
			break
		}
		finished := <-doneCh
		remaining--

		if len(writes[finished]) > 0 {
			if cache != nil {
				cache.InvalidateWrites(writes[finished])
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
				Result:   tool.Result{Text: fmt.Sprintf("tool panic recovered: %v", r), IsError: true},
				Panicked: true,
			}
		}
	}()
	if ctx.Err() != nil {
		return Result{
			CallID: call.ID,
			Name:   call.Name,
			Result: tool.Result{Text: ctx.Err().Error(), IsError: true},
			Err:    ctx.Err(),
		}
	}
	if call.Run == nil {
		return Result{
			CallID: call.ID,
			Name:   call.Name,
			Result: tool.Result{Text: "nil tool runner", IsError: true},
		}
	}
	tr, err := call.Run(ctx)
	if err != nil {
		if tr.Text == "" {
			tr.Text = err.Error()
		}
		tr.IsError = true
	}
	return Result{
		CallID: call.ID,
		Name:   call.Name,
		Result: tr,
		Err:    err,
	}
}
