package harnesstest

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/prompt"
	"github.com/VictorNaniii/harnesskit-go/session"
	"github.com/VictorNaniii/harnesskit-go/tool"
)

func TestScriptedProviderChunkingFaultsAndEarlyBreak(t *testing.T) {
	ctx := context.Background()

	// Chunked text + chunked tool call JSON collected cleanly.
	p := NewScriptedProvider(ScriptedStep{
		Text:      "Checking repo",
		ChunkSize: 4,
		ToolCalls: []model.ToolCall{{
			ID:    "c1",
			Name:  "read_file",
			Input: json.RawMessage(`{"path":"main.go"}`),
		}},
		Usage: &model.Usage{InputTokens: 100, OutputTokens: 20},
	})
	resp, err := model.Collect(ctx, p, &model.Request{Model: "m"})
	if err != nil {
		t.Fatalf("Collect error: %v", err)
	}
	if p.ClosedCount() != 1 || len(resp.ToolCalls) != 1 || string(resp.ToolCalls[0].Input) != `{"path":"main.go"}` {
		t.Fatalf("unexpected collected response: %+v closed=%d", resp, p.ClosedCount())
	}

	// Mid-stream fault injection yields N events before returning APIError.
	apiErr := &model.APIError{StatusCode: 529, Message: "overloaded"}
	pFault := NewScriptedProvider(ScriptedStep{
		Text:           "hello world",
		ChunkSize:      3,
		Err:            apiErr,
		ErrAfterEvents: 2,
	})
	seen := 0
	var gotErr error
	for _, err := range pFault.Stream(ctx, &model.Request{Model: "m"}) {
		if err != nil {
			gotErr = err
			break
		}
		seen++
	}
	if seen != 2 || !errors.Is(gotErr, apiErr) || !model.IsRetryable(gotErr) || pFault.ClosedCount() != 1 {
		t.Fatalf("unexpected fault stream: seen=%d err=%v closed=%d", seen, gotErr, pFault.ClosedCount())
	}

	// Early break closes stream immediately.
	pBreak := NewScriptedProvider(ScriptedStep{Text: "abcdef", ChunkSize: 2})
	for range pBreak.Stream(ctx, &model.Request{Model: "m"}) {
		break
	}
	if pBreak.ClosedCount() != 1 {
		t.Fatalf("early break did not close stream")
	}
}

func TestCacheOracleAssertPrefixStableAndHarnessSynctest(t *testing.T) {
	ctx := context.Background()
	c := prompt.NewCompiler(prompt.Config{
		Policy:         prompt.PolicyIngestOffloadWatermarkMasking,
		TargetProvider: model.ProviderAnthropic,
	}, session.NewMemArtifactStore(), prompt.NewTokenEstimator())

	static := []model.Message{{
		Role:  model.RoleSystem,
		Parts: []model.Part{{Kind: model.PartText, Text: strings.Repeat("Static system prompt instructions. ", 140)}},
	}}
	g1 := session.TurnGroup{
		ID:       "g1",
		Messages: []model.Message{{Role: model.RoleUser, Parts: []model.Part{{Kind: model.PartText, Text: "Question 1"}}}},
	}
	g2 := session.TurnGroup{
		ID:       "g2",
		Messages: []model.Message{{Role: model.RoleAssistant, Parts: []model.Part{{Kind: model.PartText, Text: "Answer 1"}}}},
	}

	r1, err := c.Compile(ctx, prompt.CompileInput{StaticPrefix: static, TurnGroups: []session.TurnGroup{g1}})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := c.Compile(ctx, prompt.CompileInput{StaticPrefix: static, TurnGroups: []session.TurnGroup{g1, g2}})
	if err != nil {
		t.Fatal(err)
	}
	AssertPrefixStable(t, r1, r2, 0)

	oracle := NewCacheOracle("stable", AnthropicSonnet5m, prompt.NewTokenEstimator())
	b1 := oracle.Record(r1, 50, false)
	b2 := oracle.Record(r2, 50, false)
	if b1.CacheWriteTokens == 0 || b2.CacheReadTokens == 0 || oracle.Report().PrefixBusts != 0 {
		t.Fatalf("unexpected CacheOracle billing: b1=%+v b2=%+v rep=%+v", b1, b2, oracle.Report())
	}

	// Deterministic end-to-end harness run inside testing/synctest bubble.
	synctest.Test(t, func(t *testing.T) {
		reg := tool.NewRegistry()
		echoTool, err := tool.New("echo", "Echo text", func(_ context.Context, a struct {
			Msg string `json:"msg"`
		}) (string, error) {
			return a.Msg, nil
		}, tool.WithEffects(tool.EffectSpec{
			Kind:  tool.EffectRead,
			Reads: func(json.RawMessage) []string { return []string{"mem:echo"} },
		}))
		if err != nil {
			t.Fatal(err)
		}
		reg.Register(echoTool)

		sp := NewScriptedProvider(
			ScriptedStep{
				ChunkSize: 6,
				ToolCalls: []model.ToolCall{{ID: "t1", Name: "echo", Input: json.RawMessage(`{"msg":"pong"}`)}},
			},
			ScriptedStep{Text: "Final: pong", ChunkSize: 4},
		)
		runner := harness.New(sp, harness.Config{
			Model:    "scripted",
			Manifest: reg.Compile(),
			System: []model.SystemPart{{
				Text:            strings.Repeat("System prompt baseline instructions. ", 140),
				CacheBreakpoint: true,
			}},
		})
		res, err := runner.Run(t.Context(), harness.RunInput{Prompt: "ping"})
		if err != nil {
			t.Fatalf("synctest harness run err: %v", err)
		}
		if res.FinalText != "Final: pong" || res.LLMCalls != 2 {
			t.Fatalf("unexpected synctest result: %+v", res)
		}

		seenReqs := sp.Seen()
		if len(seenReqs) != 2 {
			t.Fatalf("expected 2 seen requests, got %d", len(seenReqs))
		}
		reqOracle := NewCacheOracle("runner-req", AnthropicSonnet5m, prompt.NewTokenEstimator())
		rb1 := reqOracle.RecordRequest(seenReqs[0], 20, false)
		rb2 := reqOracle.RecordRequest(seenReqs[1], 20, false)
		if rb1.CacheWriteTokens == 0 || rb2.CacheReadTokens == 0 || reqOracle.Report().PrefixBusts != 0 {
			t.Fatalf("unexpected RecordRequest billing: rb1=%+v rb2=%+v rep=%+v", rb1, rb2, reqOracle.Report())
		}

		mutated := *seenReqs[1]
		mutated.System = []model.SystemPart{{Text: "Changed system prompt.", CacheBreakpoint: true}}
		rb3 := reqOracle.RecordRequest(&mutated, 20, false)
		if !rb3.PrefixBust || reqOracle.Report().PrefixBusts != 1 {
			t.Fatalf("expected RecordRequest prefix bust on changed system: rb3=%+v rep=%+v", rb3, reqOracle.Report())
		}
	})

	// FuncProvider smoke check.
	fp := FuncProvider(func(_ context.Context, _ *model.Request) iter.Seq2[model.StreamEvent, error] {
		return func(yield func(model.StreamEvent, error) bool) {
			yield(model.StreamEvent{Kind: model.EventTextDelta, Text: "ok"}, nil)
		}
	})
	col, err := model.Collect(ctx, fp, &model.Request{Model: "m"})
	if err != nil || col.Message.Parts[0].Text != "ok" {
		t.Fatalf("FuncProvider failed: %+v err=%v", col, err)
	}
}
