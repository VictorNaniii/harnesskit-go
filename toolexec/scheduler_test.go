package toolexec

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/VictorNaniii/harnesskit-go/tool"
)

func TestHazardsEntryBridgeAndPanicContainment(t *testing.T) {
	ws := t.TempDir()
	keyA := tool.CanonicalFileKey(ws, "a.go")
	keyB := tool.CanonicalFileKey(ws, "b.go")

	var mu sync.Mutex
	var order []string
	rec := func(s string) {
		mu.Lock()
		order = append(order, s)
		mu.Unlock()
	}

	type fileArg struct {
		Path string `json:"path"`
	}
	readEntry, err := tool.New("read_file", "Read", func(_ context.Context, a fileArg) (string, error) {
		rec("read:" + a.Path)
		return "content:" + a.Path, nil
	}, tool.WithEffects(tool.EffectSpec{
		Kind: tool.EffectRead,
		Reads: func(raw json.RawMessage) []string {
			var a fileArg
			_ = json.Unmarshal(raw, &a)
			return []string{tool.CanonicalFileKey(ws, a.Path)}
		},
	}))
	if err != nil {
		t.Fatal(err)
	}

	calls := []CallSpec{
		{
			ID: "c0", Name: "write_a", Writes: []string{keyA},
			Run: func(context.Context) (tool.Result, error) {
				rec("write:a.go")
				return tool.Result{Text: "ok"}, nil
			},
		},
		{
			ID: "c1", Name: "write_b", Writes: []string{keyB},
			Run: func(context.Context) (tool.Result, error) {
				rec("write:b.go")
				return tool.Result{Text: "ok"}, nil
			},
		},
		NewCallSpecFromEntry("c2", readEntry, json.RawMessage(`{"path":"a.go"}`), "s1", CacheNever, nil),
		{
			ID: "c3", Name: "panic_barrier", // unclassified -> defaults to "*" barrier
			Run: func(context.Context) (tool.Result, error) {
				panic("boom")
			},
		},
		NewCallSpecFromEntry("c4", readEntry, json.RawMessage(`{"path":"b.go"}`), "s1", CacheNever, nil),
	}

	sched := &Scheduler{MaxConcurrency: 4}
	res, _ := sched.Execute(context.Background(), calls)
	for i, c := range calls {
		if res[i].CallID != c.ID {
			t.Fatalf("order mismatch at %d: got %s want %s", i, res[i].CallID, c.ID)
		}
	}
	if !res[3].Panicked || !res[3].Result.IsError {
		t.Fatalf("expected panic containment on c3: %+v", res[3])
	}
	if res[2].Result.Text != "content:a.go" {
		t.Fatalf("unexpected c2 result: %+v", res[2])
	}

	idxW, idxR, idxAfter := -1, -1, -1
	for i, s := range order {
		switch s {
		case "write:a.go":
			idxW = i
		case "read:a.go":
			idxR = i
		case "read:b.go":
			idxAfter = i
		}
	}
	if idxW < 0 || idxR < idxW || idxAfter != len(order)-1 {
		t.Fatalf("hazard order violated: %v", order)
	}
}

func TestEpochCacheFreshnessAndLoopDetector(t *testing.T) {
	ctx := context.Background()
	cache := NewEpochCache()
	var ioReads atomic.Int32
	ver := "v1"
	var mu sync.Mutex
	freshFn := func(context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		return ver, nil
	}

	sched := &Scheduler{MaxConcurrency: 4, Cache: cache}
	mkRead := func(id, scope string) CallSpec {
		return CallSpec{
			ID: id, Name: "read_file", Input: json.RawMessage(`{"path":"main.go","flag":true}`),
			Reads: []string{"fs:/repo/main.go"}, ScopeID: scope,
			CachePolicy: CacheValidated, FreshnessFn: freshFn,
			Run: func(context.Context) (tool.Result, error) {
				ioReads.Add(1)
				mu.Lock()
				v := ver
				mu.Unlock()
				return tool.Result{Text: "v=" + v}, nil
			},
		}
	}

	r1, _ := sched.Execute(ctx, []CallSpec{mkRead("1", "wt-a")})
	// Reordered JSON keys hit canonicalized cache entry cleanly!
	r2 := mkRead("2", "wt-a")
	r2.Input = json.RawMessage(`{"flag":true,"path":"main.go"}`)
	res2, stats := sched.Execute(ctx, []CallSpec{r2})
	if r1[0].FromCache || !res2[0].FromCache || stats.CacheHits != 1 || ioReads.Load() != 1 {
		t.Fatalf("expected canonical validated hit: res2=%+v stats=%+v io=%d", res2[0], stats, ioReads.Load())
	}

	// Scope isolation across worktrees.
	res3, _ := sched.Execute(ctx, []CallSpec{mkRead("3", "wt-b")})
	if res3[0].FromCache || ioReads.Load() != 2 {
		t.Fatalf("scope leak across worktrees: res3=%+v io=%d", res3[0], ioReads.Load())
	}

	// Freshness mutation invalidates stale entry.
	mu.Lock()
	ver = "v2"
	mu.Unlock()
	res4, _ := sched.Execute(ctx, []CallSpec{mkRead("4", "wt-a")})
	if res4[0].FromCache || res4[0].Result.Text != "v=v2" {
		t.Fatalf("stale cache hit after external change: %+v", res4[0])
	}

	// LoopDetector repeat & oscillation checks.
	ld := NewLoopDetector(LoopConfig{MaxRepeats: 3})
	args := json.RawMessage(`{"cmd":"go test"}`)
	ld.RecordOutcome("bash", args, 1, "FAIL", true)
	if d := ld.Check("bash", args, 1, false); d != DecisionSoftNudge {
		t.Fatalf("expected SoftNudge, got %v", d)
	}
	if d := ld.Check("bash", args, 2, false); d != DecisionAllow {
		t.Fatalf("expected Allow after epoch bump, got %v", d)
	}
	ld.RecordOutcome("bash", args, 1, "FAIL", true)
	if d := ld.Check("bash", args, 1, false); d != DecisionHardBreak {
		t.Fatalf("expected HardBreak, got %v", d)
	}
}
