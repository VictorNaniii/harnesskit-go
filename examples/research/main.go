package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/VictorNaniii/harnesskit-go/budget"
	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/harnesstest"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/prompt"
	"github.com/VictorNaniii/harnesskit-go/session"
	"github.com/VictorNaniii/harnesskit-go/tool"
	"github.com/VictorNaniii/harnesskit-go/toolexec"
)

type researchSummary struct {
	ActualFetches  int32
	BlackboardHits int
	Oracle         harnesstest.OracleReport
	Ledger         budget.Snapshot
}

func runResearchDemo(ctx context.Context) (researchSummary, error) {
	artStore := session.NewMemArtifactStore()
	blackboard := toolexec.NewEpochCache()
	est := prompt.NewTokenEstimator()
	sharedOracle := harnesstest.NewCacheOracle("Research-4Agents", harnesstest.AnthropicSonnet5m, est)
	rootLedger := budget.NewLedger(budget.Envelope{SoftLimitUSD: 0.50, HardLimitUSD: 2.00})

	var fetches atomic.Int32
	docs := map[string]string{
		"https://go.dev/doc/gc":   strings.Repeat("Green Tea GC marks 8KiB spans sequentially to improve cache locality. ", 450),
		"https://go.dev/doc/sync": "sync.WaitGroup.Go simplifies structured goroutine waits.",
		"https://go.dev/doc/w0":   "Worker 0 unique notes.",
		"https://go.dev/doc/w1":   "Worker 1 unique notes.",
		"https://go.dev/doc/w2":   "Worker 2 unique notes.",
		"https://go.dev/doc/w3":   "Worker 3 unique notes.",
	}

	type fetchArg struct {
		URL string `json:"url"`
	}
	reg := tool.NewRegistry()
	fetchTool, err := tool.New("fetch_doc", "Fetch documentation", func(_ context.Context, a fetchArg) (string, error) {
		fetches.Add(1)
		if body, ok := docs[a.URL]; ok {
			return body, nil
		}
		return "not found", nil
	}, tool.WithEffects(tool.EffectSpec{
		Kind: tool.EffectRead,
		Reads: func(raw json.RawMessage) []string {
			var a fetchArg
			_ = json.Unmarshal(raw, &a)
			return []string{"url:" + a.URL}
		},
	}), tool.WithReplay(tool.ReplaySafe))
	if err != nil {
		return researchSummary{}, err
	}
	reg.Register(fetchTool)
	manifest := reg.Compile()

	sharedSys := []model.SystemPart{{
		Text:            strings.Repeat("Parallel Go systems research worker instructions and citation contract. ", 110),
		CacheBreakpoint: true,
	}}

	var (
		mu       sync.Mutex
		firstErr error
	)
	recordErr := func(e error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = e
		}
		mu.Unlock()
	}

	runWorker := func(idx int) {
		b0, _ := json.Marshal(fetchArg{URL: "https://go.dev/doc/gc"})
		b1, _ := json.Marshal(fetchArg{URL: "https://go.dev/doc/sync"})
		b2, _ := json.Marshal(fetchArg{URL: fmt.Sprintf("https://go.dev/doc/w%d", idx)})

		prov := harnesstest.NewScriptedProvider(
			harnesstest.ScriptedStep{
				ToolCalls: []model.ToolCall{
					{ID: fmt.Sprintf("w%d_c0", idx), Name: "fetch_doc", Input: b0},
					{ID: fmt.Sprintf("w%d_c1", idx), Name: "fetch_doc", Input: b1},
					{ID: fmt.Sprintf("w%d_c2", idx), Name: "fetch_doc", Input: b2},
				},
				Usage: &model.Usage{InputTokens: 200, CacheReadTokens: 1200, OutputTokens: 60},
			},
			harnesstest.ScriptedStep{
				Text:  fmt.Sprintf("Worker %d synthesis complete.", idx),
				Usage: &model.Usage{InputTokens: 100, CacheReadTokens: 1600, OutputTokens: 40},
			},
		)

		compiler := prompt.NewCompiler(prompt.Config{
			Policy:                prompt.PolicyIngestOffloadWatermarkMasking,
			TargetProvider:        model.ProviderAnthropic,
			TargetModel:           "claude-sonnet-4-5",
			OffloadThresholdBytes: 4 << 10,
		}, artStore, est)

		runner := harness.New(prov, harness.Config{
			Model:      "claude-sonnet-4-5",
			Dialect:    tool.DialectAnthropic,
			Manifest:   manifest,
			System:     sharedSys,
			Tree:       session.NewTree("worker", "research"),
			Artifacts:  artStore,
			Compiler:   compiler,
			Scheduler:  &toolexec.Scheduler{MaxConcurrency: 4, Cache: blackboard},
			Ledger:     rootLedger.Child(fmt.Sprintf("worker-%d", idx)),
			Pricing:    budget.AnthropicSonnet,
			ScopeID:    "shared-research-cohort",
			IsSubagent: true,
			CachePolicy: map[string]toolexec.CachePolicy{
				"fetch_doc": toolexec.CacheValidated,
			},
			Freshness: map[string]toolexec.FreshnessFn{
				"fetch_doc": func(context.Context) (string, error) { return "etag-2026", nil },
			},
		})

		if _, err := runner.Run(ctx, harness.RunInput{Prompt: fmt.Sprintf("Research subtopic %d", idx)}); err != nil {
			recordErr(err)
			return
		}

		mu.Lock()
		for _, seen := range prov.Seen() {
			sharedOracle.RecordRequest(seen, 50, false)
		}
		mu.Unlock()
	}

	// Worker 0 primes shared prefix and blackboard entries; workers 1..3 fan out concurrently.
	runWorker(0)
	var wg sync.WaitGroup
	for i := 1; i < 4; i++ {
		idx := i
		wg.Go(func() {
			runWorker(idx)
		})
	}
	wg.Wait()

	if firstErr != nil {
		return researchSummary{}, firstErr
	}

	actual := fetches.Load()
	return researchSummary{
		ActualFetches:  actual,
		BlackboardHits: 12 - int(actual),
		Oracle:         sharedOracle.Report(),
		Ledger:         rootLedger.Snapshot(),
	}, nil
}

func main() {
	sum, err := runResearchDemo(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("research fetches=%d/12 blackboard_hits=%d cache_hit=%.1f%% cost=$%.5f children=%d\n",
		sum.ActualFetches, sum.BlackboardHits, sum.Oracle.CacheHitRate*100, sum.Ledger.Cost.TotalUSD, len(sum.Ledger.Children))
}
