package prompt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/session"
)

func TestAtomicTurnGroupAndThinkingIsolation(t *testing.T) {
	ctx := context.Background()
	c := NewCompiler(Config{
		Policy:         PolicyIngestOffloadWatermarkMasking,
		TargetProvider: model.ProviderOpenAI,
		TargetModel:    "gpt-5",
	}, session.NewMemArtifactStore(), NewTokenEstimator())

	out, err := c.Compile(ctx, CompileInput{
		TurnGroups: []session.TurnGroup{{
			ID: "g1",
			Messages: []model.Message{
				{
					Role: model.RoleAssistant,
					Parts: []model.Part{
						{
							Kind:     model.PartThinking,
							Thinking: &model.ThinkingPart{Provider: model.ProviderAnthropic, Model: "claude", Signature: "sig_foreign"},
						},
						{Kind: model.PartToolUse, ToolCallID: "c1", ToolName: "read_file", ToolInput: json.RawMessage(`{"path":"a.go"}`)},
					},
				},
				{
					Role:  model.RoleUser,
					Parts: []model.Part{{Kind: model.PartToolResult, ToolCallID: "c1", ToolName: "read_file", Text: "package main"}},
				},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range out.Messages {
		for _, p := range m.Parts {
			if p.Kind == model.PartThinking {
				t.Fatalf("foreign thinking leaked: %+v", p)
			}
		}
	}

	// Unpaired tool_use must be rejected.
	_, err = c.Compile(ctx, CompileInput{
		TurnGroups: []session.TurnGroup{{
			ID:       "bad",
			Messages: []model.Message{{Role: model.RoleAssistant, Parts: []model.Part{{Kind: model.PartToolUse, ToolCallID: "orphan", ToolName: "read_file"}}}},
		}},
	})
	if !errors.Is(err, ErrOrphanedToolCall) {
		t.Fatalf("expected ErrOrphanedToolCall, got %v", err)
	}
}

func TestSessionIntegrationRestartPrefixStability(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "session.jsonl")
	artDir := filepath.Join(tmp, "artifacts")

	jStore, err := session.OpenJSONLStore(logPath)
	if err != nil {
		t.Fatal(err)
	}
	artStore, err := session.OpenDiskArtifactStore(artDir)
	if err != nil {
		t.Fatal(err)
	}
	defer artStore.Close()

	tree := session.NewTree("main", "code", session.WithStore(jStore))
	staticPrefix := []model.Message{{
		Role:  model.RoleSystem,
		Parts: []model.Part{{Kind: model.PartText, Text: strings.Repeat("Go coding rules. ", 60)}},
	}}

	cfg := Config{
		Policy:                 PolicyIngestOffloadWatermarkMasking,
		TargetProvider:         model.ProviderAnthropic,
		TargetModel:            "claude-sonnet",
		OffloadThresholdBytes:  4 << 10,
		WindowTokens:           8000,
		HighWaterRatio:         0.70,
		LowWaterRatio:          0.35,
		HardCeilingRatio:       0.85,
		KeepRecentGroups:       3,
		ExpectedRemainingTurns: 12,
	}
	c1 := NewCompiler(cfg, artStore, NewTokenEstimator())

	var lastReq *CompiledRequest
	for turn := 1; turn <= 14; turn++ {
		callID := fmt.Sprintf("call_%02d", turn)
		payload := strings.Repeat("ok pass line\n", 140)
		if turn%4 == 0 {
			payload = strings.Repeat("=== RUN TestX\n--- PASS: TestX\n", 260) + "--- FAIL: TestOrder (0.01s)\n    order_test.go:12: expected 200, got 500\n"
		}
		_, err := tree.AppendGroup(ctx, "main", session.TurnGroup{
			ID: fmt.Sprintf("g_%02d", turn),
			Messages: []model.Message{
				{
					Role: model.RoleAssistant,
					Parts: []model.Part{
						{
							Kind:     model.PartThinking,
							Thinking: &model.ThinkingPart{Provider: model.ProviderAnthropic, Model: "claude-sonnet", Text: "trace", Signature: "sig"},
						},
						{Kind: model.PartToolUse, ToolCallID: callID, ToolName: "run_test", ToolInput: json.RawMessage(`{"pkg":"./..."}`)},
					},
				},
				{
					Role:  model.RoleUser,
					Parts: []model.Part{{Kind: model.PartToolResult, ToolCallID: callID, ToolName: "run_test", Text: payload}},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		lastReq, err = c1.CompileBranch(ctx, tree, "main", staticPrefix, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	_ = jStore.Close()

	if lastReq.Manifest.Epoch == 0 || lastReq.MaskedCount == 0 {
		t.Fatalf("expected watermark masking to persist manifest; manifest=%+v masked=%d", lastReq.Manifest, lastReq.MaskedCount)
	}

	// Simulate fresh process reload from JSONLStore + DiskArtifactStore.
	reopened, err := session.OpenJSONLStore(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	loadedTree, err := session.LoadTree(ctx, reopened)
	if err != nil {
		t.Fatal(err)
	}
	c2 := NewCompiler(cfg, artStore, NewTokenEstimator())
	replayed, err := c2.CompileBranch(ctx, loadedTree, "main", staticPrefix, nil)
	if err != nil {
		t.Fatal(err)
	}
	if replayed.PrefixHashes != lastReq.PrefixHashes {
		t.Fatalf("replayed PrefixHashes drifted across disk restart")
	}
	if k := BreakEvenTurns(1.25, 0.10, 50000, 48000); k < 275 || k > 277 {
		t.Fatalf("unexpected break-even value: %v", k)
	}
}

type countingStore struct {
	inner session.ArtifactStore
	puts  int
}

func (s *countingStore) Put(ctx context.Context, data []byte) (session.ArtifactMeta, error) {
	s.puts++
	return s.inner.Put(ctx, data)
}

func (s *countingStore) Get(ctx context.Context, id string) ([]byte, error) {
	return s.inner.Get(ctx, id)
}

func (s *countingStore) Stat(ctx context.Context, id string) (session.ArtifactMeta, error) {
	return s.inner.Stat(ctx, id)
}

func TestOffloadPersistedOnceAcrossTurns(t *testing.T) {
	ctx := context.Background()
	cs := &countingStore{inner: session.NewMemArtifactStore()}
	tree := session.NewTree("main", "code")
	c := NewCompiler(Config{
		Policy:                PolicyIngestOffloadWatermarkMasking,
		TargetProvider:        model.ProviderAnthropic,
		OffloadThresholdBytes: 256,
		WindowTokens:          32000,
	}, cs, NewTokenEstimator())

	staticPrefix := []model.Message{{Role: model.RoleSystem, Parts: []model.Part{{Kind: model.PartText, Text: "Rules"}}}}
	_, err := tree.AppendGroup(ctx, "main", session.TurnGroup{
		ID: "big_1",
		Messages: []model.Message{
			{Role: model.RoleAssistant, Parts: []model.Part{{Kind: model.PartToolUse, ToolCallID: "c1", ToolName: "bash"}}},
			{Role: model.RoleUser, Parts: []model.Part{{Kind: model.PartToolResult, ToolCallID: "c1", ToolName: "bash", Text: strings.Repeat("verbose log\n", 100)}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var firstHashes [4][32]byte
	for i := range 5 {
		res, cerr := c.CompileBranch(ctx, tree, "main", staticPrefix, nil)
		if cerr != nil {
			t.Fatal(cerr)
		}
		if i == 0 {
			firstHashes = res.PrefixHashes
			if !res.OffloadedNow || res.OffloadedCount != 1 {
				t.Fatalf("expected initial offload on turn 0, got now=%v count=%d", res.OffloadedNow, res.OffloadedCount)
			}
		} else {
			if res.OffloadedNow || res.OffloadedCount != 1 {
				t.Fatalf("turn %d unexpectedly re-offloaded: now=%v count=%d", i, res.OffloadedNow, res.OffloadedCount)
			}
			if res.PrefixHashes != firstHashes {
				t.Fatalf("turn %d prefix hash drifted", i)
			}
		}
	}
	if cs.puts != 1 {
		t.Fatalf("expected exactly 1 ArtifactStore.Put across 5 CompileBranch calls, got %d", cs.puts)
	}
}
