package toolexec

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestCanonicalFileKeyAndHierarchy(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(sub, "handler.go")
	if err := os.WriteFile(target, []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(root, "alias.go")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	kRel := CanonicalFileKey(root, "pkg/./handler.go")
	kSym := CanonicalFileKey(root, "alias.go")
	if kRel != kSym {
		t.Fatalf("symlink aliasing mismatch: %q vs %q", kRel, kSym)
	}

	kDir := CanonicalFileKey(root, "pkg/")
	kFuture := CanonicalFileKey(root, "pkg/newfile.go")
	kOther := CanonicalFileKey(root, "other/b.go")

	if !KeyConflicts(kDir, kRel) || !KeyConflicts(kDir, kFuture) {
		t.Fatalf("directory prefix lock did not conflict with child %q / %q", kRel, kFuture)
	}
	if KeyConflicts(kRel, kOther) {
		t.Fatalf("disjoint files should not conflict: %q vs %q", kRel, kOther)
	}
}

func TestSchedulerHazardsOrderAndPanicContainment(t *testing.T) {
	root := t.TempDir()
	keyA := CanonicalFileKey(root, "a.go")
	keyB := CanonicalFileKey(root, "b.go")

	var mu sync.Mutex
	var trace []string
	record := func(s string) {
		mu.Lock()
		trace = append(trace, s)
		mu.Unlock()
	}

	calls := []CallSpec{
		{
			ID:     "c0",
			Name:   "write_a",
			Writes: []string{keyA},
			Run: func(ctx context.Context) (Result, error) {
				record("write_a")
				return Result{Text: "wrote a"}, nil
			},
		},
		{
			ID:     "c1",
			Name:   "write_b",
			Writes: []string{keyB},
			Run: func(ctx context.Context) (Result, error) {
				record("write_b")
				return Result{Text: "wrote b"}, nil
			},
		},
		{
			ID:    "c2",
			Name:  "read_a",
			Reads: []string{keyA},
			Run: func(ctx context.Context) (Result, error) {
				record("read_a")
				return Result{Text: "read a"}, nil
			},
		},
		{
			ID:   "c3",
			Name: "panic_barrier", // unclassified -> defaults fail-closed to barrier "*"
			Run: func(ctx context.Context) (Result, error) {
				panic("boom")
			},
		},
		{
			ID:    "c4",
			Name:  "read_after_barrier",
			Reads: []string{keyB},
			Run: func(ctx context.Context) (Result, error) {
				record("after_barrier")
				return Result{Text: "ok"}, nil
			},
		},
	}

	sched := &Scheduler{MaxConcurrency: 4}
	res, stats := sched.Execute(context.Background(), calls)

	if len(res) != 5 {
		t.Fatalf("expected 5 results, got %d", len(res))
	}
	// Results MUST match strict call-index order.
	for i, c := range calls {
		if res[i].CallID != c.ID {
			t.Fatalf("result %d order mismatch: got %s want %s", i, res[i].CallID, c.ID)
		}
	}
	if !res[3].Panicked || !res[3].IsError {
		t.Fatalf("expected panic containment on c3: %+v", res[3])
	}
	if stats.MaxConcurrent < 1 {
		t.Fatalf("unexpected concurrency stats: %+v", stats)
	}

	// Verify RAW ordering: write_a precedes read_a, and after_barrier runs last.
	idxWriteA, idxReadA, idxAfter := -1, -1, -1
	for i, s := range trace {
		switch s {
		case "write_a":
			idxWriteA = i
		case "read_a":
			idxReadA = i
		case "after_barrier":
			idxAfter = i
		}
	}
	if idxWriteA < 0 || idxReadA < idxWriteA || idxAfter != len(trace)-1 {
		t.Fatalf("hazard ordering violated: trace=%v", trace)
	}
}

func TestScopedEpochCacheFreshnessAndWorktreeIsolation(t *testing.T) {
	ctx := context.Background()
	cache := NewEpochCache()
	var reads atomic.Int32
	fileVersion := "v1"
	var verMu sync.Mutex
	freshFn := func(context.Context) (string, error) {
		verMu.Lock()
		defer verMu.Unlock()
		return fileVersion, nil
	}

	sched := &Scheduler{MaxConcurrency: 4, Cache: cache}
	mkRead := func(id, scope string) CallSpec {
		return CallSpec{
			ID:          id,
			Name:        "read_file",
			Input:       json.RawMessage(`{"path":"main.go"}`),
			Reads:       []string{"fs:/repo/main.go"},
			ScopeID:     scope,
			CachePolicy: CacheValidated,
			FreshnessFn: freshFn,
			Run: func(ctx context.Context) (Result, error) {
				reads.Add(1)
				verMu.Lock()
				v := fileVersion
				verMu.Unlock()
				return Result{Text: "content-" + v}, nil
			},
		}
	}

	// 1. First read in worktree-1 misses and populates cache.
	r1, _ := sched.Execute(ctx, []CallSpec{mkRead("1", "wt-1")})
	if r1[0].FromCache || r1[0].Text != "content-v1" {
		t.Fatalf("unexpected r1: %+v", r1[0])
	}

	// 2. Second read in worktree-1 with same freshness hits cache.
	r2, stats := sched.Execute(ctx, []CallSpec{mkRead("2", "wt-1")})
	if !r2[0].FromCache || stats.CacheHits != 1 || reads.Load() != 1 {
		t.Fatalf("expected validated hit: r2=%+v stats=%+v reads=%d", r2[0], stats, reads.Load())
	}

	// 3. Different worktree-2 MUST NOT hit wt-1's cache entry.
	r3, _ := sched.Execute(ctx, []CallSpec{mkRead("3", "wt-2")})
	if r3[0].FromCache || reads.Load() != 2 {
		t.Fatalf("worktree cross-contamination occurred: r3=%+v reads=%d", r3[0], reads.Load())
	}

	// 4. Simulate external IDE edit changing freshness token -> stale cache invalidated!
	verMu.Lock()
	fileVersion = "v2"
	verMu.Unlock()
	r4, _ := sched.Execute(ctx, []CallSpec{mkRead("4", "wt-1")})
	if r4[0].FromCache || r4[0].Text != "content-v2" {
		t.Fatalf("stale read returned after external mutation: %+v", r4[0])
	}

	// 5. NewHumanTurn clears cache immediately.
	cache.NewHumanTurn()
	r5, _ := sched.Execute(ctx, []CallSpec{mkRead("5", "wt-1")})
	if r5[0].FromCache {
		t.Fatalf("cache survived NewHumanTurn")
	}
}

func TestLoopDetectorAndCascadeLocalityGuard(t *testing.T) {
	ld := NewLoopDetector(LoopConfig{MaxRepeats: 3})
	args := json.RawMessage(`{"cmd":"go test ./..."}`)

	// Legitimate edit -> test -> edit -> test bumps epoch, so Allow!
	if d := ld.Check("bash", args, 1, false); d != DecisionAllow {
		t.Fatalf("expected Allow on epoch 1, got %v", d)
	}
	ld.RecordOutcome("bash", args, 1, "FAIL", true)
	if d := ld.Check("bash", args, 2, false); d != DecisionAllow {
		t.Fatalf("expected Allow after epoch bump, got %v", d)
	}

	// Stuck loop on unchanged epoch 2: 2nd triggers SoftNudge, 3rd triggers HardBreak.
	ld.RecordOutcome("bash", args, 2, "FAIL", true)
	if d := ld.Check("bash", args, 2, false); d != DecisionSoftNudge {
		t.Fatalf("expected SoftNudge on 2nd repeat, got %v", d)
	}
	ld.RecordOutcome("bash", args, 2, "FAIL", true)
	if d := ld.Check("bash", args, 2, false); d != DecisionHardBreak {
		t.Fatalf("expected HardBreak on 3rd repeat, got %v", d)
	}

	// Oscillation A -> B -> A -> B detection.
	osc := NewLoopDetector(LoopConfig{MaxRepeats: 4})
	aArgs := json.RawMessage(`{"op":"a"}`)
	bArgs := json.RawMessage(`{"op":"b"}`)
	osc.RecordOutcome("edit", aArgs, 1, "errA", true)
	osc.RecordOutcome("edit", bArgs, 2, "errB", true)
	osc.RecordOutcome("edit", aArgs, 3, "errA", true)
	if d := osc.RecordOutcome("edit", bArgs, 4, "errB", true); d != DecisionHardBreak {
		t.Fatalf("expected oscillation HardBreak, got %v", d)
	}

	// Cascade math verification (e.g., Sonnet $3/$15 vs Haiku-class $1/$5).
	p := CascadeParams{
		StrongInUSDPerMTok:  3.00,
		StrongOutUSDPerMTok: 15.00,
		WeakInUSDPerMTok:    1.00,
		WeakOutUSDPerMTok:   5.00,
		CacheWriteMult:      1.25,
		CacheReadMult:       0.10,
		SideTaskInputTokens: 2000,
		HotPrefixTokens:     80000,
		DeltaTurnTokens:     500,
		OutputTokens:        400,
	}
	iso := SimulateIsolatedCascade(0.80, 0.0, p)
	if iso.SavingsRatio < 0.40 {
		t.Fatalf("expected strong isolated cascade savings, got %.2f%%", iso.SavingsRatio*100)
	}
	keepStrong, switchWeak := MidThreadSwitchCost(p)
	if switchWeak <= keepStrong*2.5 {
		t.Fatalf("expected mid-thread switch ($%.5f) to cost >2.5x warm strong cache ($%.5f) at 80k prefix",
			switchWeak, keepStrong)
	}
	if ratio := PrefixInputCrossoverRatio(1.25, 0.10); ratio != 12.5 {
		t.Fatalf("unexpected crossover ratio: %v", ratio)
	}
	_ = errors.New
}
