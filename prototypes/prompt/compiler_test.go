package prompt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func build40TurnCodingWorkload() CompileInput {
	staticPrefix := []Message{
		{
			Role: "system",
			Parts: []Part{{
				Kind: PartText,
				Text: strings.Repeat("You are an expert Go coding agent operating in a repository. Follow strict test verification and edit minimally. ", 45),
			}},
		},
	}

	var groups []TurnGroup
	for turn := 1; turn <= 40; turn++ {
		callID := fmt.Sprintf("call_%02d", turn)
		var output string
		switch {
		case turn%5 == 0:
			// Simulate heavy 24 KiB noisy go test output burst every 5th turn.
			var b strings.Builder
			for line := 1; line <= 340; line++ {
				if line == 170 {
					fmt.Fprintf(&b, "--- FAIL: TestOrderBook_%02d (0.04s)\n    order_test.go:88: expected status 200, got 503\n", turn)
				} else {
					fmt.Fprintf(&b, "=== RUN   TestUnitCase_%03d_%02d\n--- PASS: TestUnitCase_%03d_%02d (0.00s)\n", line, turn, line, turn)
				}
			}
			output = b.String()
		default:
			// Standard 2.2 KiB source file read / grep output.
			output = fmt.Sprintf("// turn %d snapshot\n", turn) + strings.Repeat("func processItem(ctx context.Context, id string) error { return nil }\n", 32)
		}

		groups = append(groups, TurnGroup{
			ID: fmt.Sprintf("g_%02d", turn),
			Messages: []Message{
				{
					Role: "assistant",
					Parts: []Part{
						{
							Kind:              PartThinking,
							ThinkingProvider:  ProviderAnthropic,
							ThinkingModel:     "claude-sonnet",
							ThinkingSignature: fmt.Sprintf("sig_%02d_opaque", turn),
							Text:              "Inspecting module state",
						},
						{
							Kind:       PartToolUse,
							ToolCallID: callID,
							ToolName:   "run_check",
							ToolInput:  json.RawMessage(`{"pkg":"./..."}`),
						},
					},
				},
				{
					Role: "user",
					Parts: []Part{{
						Kind:       PartToolResult,
						ToolCallID: callID,
						ToolName:   "run_check",
						Text:       output,
					}},
				},
			},
		})
	}
	return CompileInput{
		StaticPrefix: staticPrefix,
		TurnGroups:   groups,
	}
}

func TestProtocolInvariantsAndThinkingTags(t *testing.T) {
	ctx := context.Background()
	store := NewMemArtifactStore()
	c := NewCompiler(Config{
		Policy:         PolicyIngestOffloadWatermarkMasking,
		TargetProvider: ProviderOpenAI,
		TargetModel:    "gpt-5",
	}, store, nil)

	// Foreign Anthropic thinking block must be stripped on OpenAI projection.
	in := CompileInput{
		TurnGroups: []TurnGroup{{
			ID: "g1",
			Messages: []Message{
				{
					Role: "assistant",
					Parts: []Part{
						{Kind: PartThinking, ThinkingProvider: ProviderAnthropic, ThinkingModel: "claude", ThinkingSignature: "sig_abc"},
						{Kind: PartToolUse, ToolCallID: "c1", ToolName: "read_file", ToolInput: json.RawMessage(`{"path":"a.go"}`)},
					},
				},
				{
					Role: "user",
					Parts: []Part{{Kind: PartToolResult, ToolCallID: "c1", ToolName: "read_file", Text: "package main"}},
				},
			},
		}},
	}
	out, err := c.Compile(ctx, in)
	if err != nil {
		t.Fatalf("Compile error: %v", err)
	}
	for _, m := range out.Messages {
		for _, p := range m.Parts {
			if p.Kind == PartThinking {
				t.Fatalf("foreign thinking block leaked into OpenAI request: %+v", p)
			}
		}
	}

	// Orphaned tool_use must fail validation.
	_, err = c.Compile(ctx, CompileInput{
		TurnGroups: []TurnGroup{{
			ID: "bad",
			Messages: []Message{{
				Role:  "assistant",
				Parts: []Part{{Kind: PartToolUse, ToolCallID: "orphan", ToolName: "read_file"}},
			}},
		}},
	})
	if !errors.Is(err, ErrOrphanedToolCall) {
		t.Fatalf("expected ErrOrphanedToolCall, got %v", err)
	}
}

func TestArtifactStoreSliceGrepAndRestartPrefixStability(t *testing.T) {
	ctx := context.Background()
	store := NewMemArtifactStore()
	data := []byte("line1\nline2\n--- FAIL: TestX\nline4\nline5\n")
	meta, err := store.Put(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	sl, err := Slice(ctx, store, meta.ID, 2, 4)
	if err != nil || !strings.Contains(sl, "3: --- FAIL: TestX") {
		t.Fatalf("Slice failed: %q err=%v", sl, err)
	}
	gr, err := Grep(ctx, store, meta.ID, "FAIL", 1)
	if err != nil || !strings.Contains(gr, "2: line2") || !strings.Contains(gr, "4: line4") {
		t.Fatalf("Grep failed: %q err=%v", gr, err)
	}

	// Verify durable MaskManifest reproduces byte-identical prefix hashes across restarts.
	workload := build40TurnCodingWorkload()
	cfg := Config{
		Policy:                PolicyIngestOffloadWatermarkMasking,
		TargetProvider:        ProviderAnthropic,
		TargetModel:           "claude-sonnet",
		OffloadThresholdBytes: 8 << 10,
		WindowTokens:          14000,
	}
	c1 := NewCompiler(cfg, store, NewTokenEstimator())
	var manifest MaskManifest
	var firstHashes [4][32]byte
	for turn := 1; turn <= len(workload.TurnGroups); turn++ {
		res, err := c1.Compile(ctx, CompileInput{
			StaticPrefix:     workload.StaticPrefix,
			TurnGroups:       workload.TurnGroups[:turn],
			ExistingManifest: manifest,
		})
		if err != nil {
			t.Fatal(err)
		}
		manifest = res.Manifest
		if turn == len(workload.TurnGroups) {
			firstHashes = res.PrefixHashes
		}
	}

	// Fresh Compiler instance (simulating process restart) using persisted MaskManifest.
	c2 := NewCompiler(cfg, store, NewTokenEstimator())
	replayed, err := c2.Compile(ctx, CompileInput{
		StaticPrefix:     workload.StaticPrefix,
		TurnGroups:       workload.TurnGroups,
		ExistingManifest: manifest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if replayed.PrefixHashes != firstHashes {
		t.Fatalf("replayed prefix hashes drifted across restart")
	}
}

func Test40TurnPolicyComparisonAndBreakEven(t *testing.T) {
	// Verify break-even formula values directly.
	if got := BreakEvenTurns(1.25, 0.10, 50000, 48000); got < 275 || got > 277 {
		t.Fatalf("unexpected break-even turns for 50k->48k: %v", got)
	}

	ctx := context.Background()
	workload := build40TurnCodingWorkload()
	policies := []CompactionPolicy{
		PolicyUnmanaged,
		PolicyNaiveSlidingWindow,
		PolicyWatermarkMasking,
		PolicyIngestOffloadWatermarkMasking,
	}

	var reports []OracleReport
	for _, pol := range policies {
		store := NewMemArtifactStore()
		est := NewTokenEstimator()
		c := NewCompiler(Config{
			Policy:                 pol,
			TargetProvider:         ProviderAnthropic,
			TargetModel:            "claude-sonnet",
			OffloadThresholdBytes:  8 << 10,
			WindowTokens:           14000,
			HighWaterRatio:         0.75,
			LowWaterRatio:          0.35,
			HardCeilingRatio:       0.90,
			KeepRecentGroups:       4,
			ExpectedRemainingTurns: 12,
		}, store, est)
		oracle := NewCacheOracle(pol.String(), AnthropicSonnet5m, est)
		var manifest MaskManifest

		for turn := 1; turn <= len(workload.TurnGroups); turn++ {
			res, err := c.Compile(ctx, CompileInput{
				StaticPrefix:     workload.StaticPrefix,
				TurnGroups:       workload.TurnGroups[:turn],
				ExistingManifest: manifest,
			})
			if err != nil {
				t.Fatal(err)
			}
			manifest = res.Manifest
			// Note: NaiveSlidingWindow never declares planned watermark compaction; its
			// per-turn rolling shifts are unintended prefix busts.
			planned := res.CompactedNow && pol != PolicyNaiveSlidingWindow
			oracle.Record(res, 220, planned)
		}
		rep := oracle.Report()
		reports = append(reports, rep)
		t.Logf("Policy=%-30s ActualTok=%7d ReadTok=%7d WriteTok=%7d HitRate=%5.1f%% Busts=%2d CostUSD=$%.4f",
			rep.Policy, rep.TotalActualTokens, rep.TotalCacheReadTok, rep.TotalCacheWriteTok,
			rep.CacheHitRate*100, rep.PrefixBusts, rep.TotalCostUSD)
	}

	unmanaged := reports[0]
	sliding := reports[1]
	full := reports[3]

	if sliding.PrefixBusts == 0 {
		t.Fatalf("expected NaiveSlidingWindow to cause prefix busts")
	}
	if full.PrefixBusts != 0 {
		t.Fatalf("expected IngestOffload+WatermarkMasking to have 0 unintended prefix busts, got %d", full.PrefixBusts)
	}
	if full.TotalCostUSD >= unmanaged.TotalCostUSD || full.TotalCostUSD >= sliding.TotalCostUSD {
		t.Fatalf("expected full policy ($%.4f) to beat unmanaged ($%.4f) and sliding ($%.4f)",
			full.TotalCostUSD, unmanaged.TotalCostUSD, sliding.TotalCostUSD)
	}
}
