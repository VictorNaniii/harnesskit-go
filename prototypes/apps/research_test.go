package apps

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/VictorNaniii/harnesskit-go/prototypes/prompt"
	"github.com/VictorNaniii/harnesskit-go/prototypes/toolexec"
	"github.com/VictorNaniii/harnesskit-go/prototypes/typedtool"
)

type researchMetrics struct {
	Reports        []RunResult
	SharedOracle   prompt.OracleReport
	ActualDocFetches int32
	BlackboardHits int
}

func runResearchApp(t *testing.T) researchMetrics {
	t.Helper()
	ctx := context.Background()

	// Shared ArtifactStore + EpochCache blackboard + CacheOracle across 4 subagents.
	artStore := prompt.NewMemArtifactStore()
	blackboard := toolexec.NewEpochCache()
	est := prompt.NewTokenEstimator()
	sharedOracle := prompt.NewCacheOracle("Research-4Agents", prompt.AnthropicSonnet5m, est)

	var fetches atomic.Int32
	type fetchArg struct {
		URL string `json:"url"`
	}
	docs := map[string]string{
		"https://go.dev/doc/gc":    strings.Repeat("Green Tea GC marks 8KiB spans sequentially to improve cache locality. ", 450), // >24 KiB -> offloaded!
		"https://go.dev/doc/sync":  "sync.WaitGroup.Go simplifies structured goroutine waits.",
		"https://go.dev/doc/tools": "testing/synctest provides virtual time bubbles for deterministic concurrency tests.",
		"https://go.dev/doc/w0":    "Worker 0 unique primary source notes.",
		"https://go.dev/doc/w1":    "Worker 1 unique primary source notes.",
		"https://go.dev/doc/w2":    "Worker 2 unique primary source notes.",
		"https://go.dev/doc/w3":    "Worker 3 unique primary source notes.",
	}

	reg := typedtool.NewRegistry()
	fetchTool, err := typedtool.New("fetch_doc", "Fetch documentation", func(ctx context.Context, a fetchArg) (string, error) {
		fetches.Add(1)
		if body, ok := docs[a.URL]; ok {
			return body, nil
		}
		return "not found", nil
	}, typedtool.WithEffects(typedtool.EffectSpec{
		Kind: typedtool.EffectRead,
		Reads: func(raw json.RawMessage) []string {
			var a fetchArg
			_ = json.Unmarshal(raw, &a)
			return []string{"url:" + a.URL}
		},
	}), typedtool.WithReplay(typedtool.ReplaySafe))
	if err != nil {
		t.Fatal(err)
	}
	reg.Register(fetchTool)
	manifest := reg.Compile()

	// Identical byte-for-byte static prefix across all 4 subagents (>1300 tokens).
	sharedStaticPrefix := []prompt.Message{{
		Role:  "system",
		Parts: []prompt.Part{{Kind: prompt.PartText, Text: strings.Repeat("You are a parallel Go systems research worker. Cite exact doc claims concisely. ", 100)}},
	}}

	// Run 4 concurrent subagents sharing the static prefix + blackboard.
	// Worker 0 seeds the shared KV prefix & blackboard; workers 1..3 run in parallel.
	var wg sync.WaitGroup
	var mu sync.Mutex
	reports := make([]RunResult, 4)

	runWorker := func(idx int) {
		uniqueURL := fmt.Sprintf("https://go.dev/doc/w%d", idx)
		b0, _ := json.Marshal(fetchArg{URL: "https://go.dev/doc/gc"})
		b1, _ := json.Marshal(fetchArg{URL: "https://go.dev/doc/sync"})
		b2, _ := json.Marshal(fetchArg{URL: uniqueURL})

		prov := &ScriptedProvider{
			Provider: prompt.ProviderAnthropic,
			Model:    "claude-sonnet",
			Steps: []ScriptedStep{
				{ToolCalls: []ScriptedCall{
					{ID: fmt.Sprintf("w%d_c0", idx), Name: "fetch_doc", Input: b0},
					{ID: fmt.Sprintf("w%d_c1", idx), Name: "fetch_doc", Input: b1},
					{ID: fmt.Sprintf("w%d_c2", idx), Name: "fetch_doc", Input: b2},
				}},
				{Text: fmt.Sprintf("Worker %d synthesis complete.", idx)},
			},
		}

		// Local per-worker oracle for budget guard + feed sharedOracle under lock.
		localOracle := prompt.NewCacheOracle("w", prompt.AnthropicSonnet5m, est)
		compiler := prompt.NewCompiler(prompt.Config{
			Policy:                prompt.PolicyIngestOffloadWatermarkMasking,
			TargetProvider:        prompt.ProviderAnthropic,
			TargetModel:           "claude-sonnet",
			OffloadThresholdBytes: 4 << 10,
		}, artStore, est)

		sched := &toolexec.Scheduler{MaxConcurrency: 4, Cache: blackboard}
		sess := NewBranchSession("worker", "research")
		h := NewMiniHarness(MiniConfig{
			StaticPrefix: sharedStaticPrefix,
			Provider:     prov,
			Manifest:     manifest,
			Compiler:     compiler,
			Scheduler:    sched,
			Oracle:       localOracle,
			Session:      sess,
			Budget:       BudgetEnvelope{SoftLimitUSD: 0.05, HardLimitUSD: 0.50},
			ScopeID:      "shared-research-cohort",
			IsSubagent:   true,
			CachePolicyFor: map[string]toolexec.CachePolicy{
				"fetch_doc": toolexec.CacheValidated,
			},
			FreshnessFor: map[string]func(context.Context) (string, error){
				"fetch_doc": func(context.Context) (string, error) { return "etag-2026", nil },
			},
		})
		res, err := h.RunClean(ctx, "worker", fmt.Sprintf("Research subtopic %d", idx))
		if err != nil {
			t.Errorf("worker %d error: %v", idx, err)
			return
		}

		mu.Lock()
		for _, seen := range prov.Seen {
			sharedOracle.Record(seen, 120, false)
		}
		reports[idx] = res
		mu.Unlock()
	}

	// Worker 0 primes prefix & shared blackboard; workers 1..3 execute concurrently.
	runWorker(0)
	for i := 1; i < 4; i++ {
		idx := i
		wg.Go(func() {
			runWorker(idx)
		})
	}
	wg.Wait()

	// 4 workers * 3 calls = 12 doc reads total; 2 shared docs fetched once + 4 unique = 6 actual I/O fetches!
	actualFetches := fetches.Load()
	if actualFetches != 6 {
		t.Fatalf("expected blackboard to deduplicate 12 reads into 6 I/O fetches, got %d", actualFetches)
	}
	rep := sharedOracle.Report()
	if rep.CacheHitRate < 0.70 {
		t.Fatalf("expected shared KV prefix cache hit rate >=70%%, got %.1f%%", rep.CacheHitRate*100)
	}
	return researchMetrics{
		Reports:          reports,
		SharedOracle:     rep,
		ActualDocFetches: actualFetches,
		BlackboardHits:   12 - int(actualFetches),
	}
}

func TestParallelResearchHarness(t *testing.T) {
	m := runResearchApp(t)
	if m.BlackboardHits != 6 {
		t.Fatalf("expected 6 blackboard cache hits, got %d", m.BlackboardHits)
	}
}
