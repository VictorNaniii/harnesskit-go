package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VictorNaniii/harnesskit-go/budget"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/session"
	"github.com/VictorNaniii/harnesskit-go/tool"
	"github.com/VictorNaniii/harnesskit-go/toolexec"
)

type stubProvider struct {
	steps  [][]model.StreamEvent
	idx    int
	seen   []*model.Request
	closed atomic.Int32
}

func (p *stubProvider) Stream(_ context.Context, req *model.Request) iter.Seq2[model.StreamEvent, error] {
	p.seen = append(p.seen, req)
	cur := p.idx
	p.idx++
	return func(yield func(model.StreamEvent, error) bool) {
		defer p.closed.Add(1)
		if cur >= len(p.steps) {
			yield(model.StreamEvent{Kind: model.EventTextDelta, Text: "done"}, nil)
			yield(model.StreamEvent{Kind: model.EventDone, StopReason: model.StopEndTurn}, nil)
			return
		}
		for _, ev := range p.steps[cur] {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestRunnerHooksLoopFSMBudgetAndEarlyBreak(t *testing.T) {
	ctx := context.Background()
	reg := tool.NewRegistry()

	type writeArg struct {
		Path string `json:"path"`
	}
	writeTool, err := tool.New("write_file", "Write", func(_ context.Context, a writeArg) (string, error) {
		return "wrote " + a.Path, nil
	}, tool.WithEffects(tool.EffectSpec{
		Kind:   tool.EffectWrite,
		Writes: func(json.RawMessage) []string { return []string{"fs:/repo/a.go"} },
	}))
	if err != nil {
		t.Fatal(err)
	}

	type sendArg struct {
		Text string `json:"text"`
	}
	sendTool, err := tool.New("send_to_user", "Deliver", func(_ context.Context, a sendArg) (string, error) {
		return "sent:" + a.Text, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	type quizArg struct {
		Q string `json:"q"`
	}
	quizTool, err := tool.New("quiz", "Quiz", func(_ context.Context, a quizArg) (string, error) {
		return "ok", nil
	})
	if err != nil {
		t.Fatal(err)
	}

	reg.Register(writeTool)
	reg.Register(sendTool)
	reg.Register(quizTool)

	var deliveredSig string
	hooks := Hooks{
		BeforeTool: func(_ context.Context, call model.ToolCall, resp *model.Response) string {
			if call.Name == "quiz" {
				for _, p := range resp.Message.Parts {
					if p.Kind == model.PartThinking && p.Thinking != nil && p.Thinking.Signature != deliveredSig {
						return "narration guard: call send_to_user first"
					}
				}
			}
			return ""
		},
		AfterTool: func(_ context.Context, call model.ToolCall, res toolexec.Result, resp *model.Response) {
			if call.Name == "send_to_user" && !res.Result.IsError {
				for _, p := range resp.Message.Parts {
					if p.Kind == model.PartThinking && p.Thinking != nil {
						deliveredSig = p.Thinking.Signature
					}
				}
			}
		},
		PostMutateCheck: func(_ context.Context, call model.ToolCall, _ toolexec.Result) string {
			if call.Name == "write_file" {
				return "[auto_check: ok]"
			}
			return ""
		},
	}

	prov := &stubProvider{
		steps: [][]model.StreamEvent{
			// Turn 1: quiz blocked by NarrationGuard.
			{
				{Kind: model.EventThinkingDelta, Thinking: &model.ThinkingPart{Provider: model.ProviderAnthropic, Signature: "sig1", Text: "narration"}},
				{Kind: model.EventToolCallDone, ToolCall: &model.ToolCall{ID: "c1", Name: "quiz", Input: json.RawMessage(`{"q":"why?"}`)}},
				{Kind: model.EventDone, Usage: &model.Usage{InputTokens: 100, OutputTokens: 50}, StopReason: model.StopToolUse},
			},
			// Turn 2: send_to_user + quiz + write_file (auto-checked by PostMutateCheck).
			{
				{Kind: model.EventThinkingDelta, Thinking: &model.ThinkingPart{Provider: model.ProviderAnthropic, Signature: "sig2", Text: "narration"}},
				{Kind: model.EventToolCallDone, ToolCall: &model.ToolCall{ID: "c2", Name: "send_to_user", Input: json.RawMessage(`{"text":"hello"}`)}},
				{Kind: model.EventToolCallDone, ToolCall: &model.ToolCall{ID: "c3", Name: "quiz", Input: json.RawMessage(`{"q":"why?"}`)}},
				{Kind: model.EventToolCallDone, ToolCall: &model.ToolCall{ID: "c4", Name: "write_file", Input: json.RawMessage(`{"path":"a.go"}`)}},
				{Kind: model.EventDone, Usage: &model.Usage{InputTokens: 200, OutputTokens: 60}, StopReason: model.StopToolUse},
			},
			// Turn 3: final response.
			{
				{Kind: model.EventTextDelta, Text: "All complete."},
				{Kind: model.EventDone, Usage: &model.Usage{InputTokens: 300, OutputTokens: 10}, StopReason: model.StopEndTurn},
			},
		},
	}

	tree := session.NewTree("main", "teach")
	pool := NewWorkerPool(2)
	pool.Submit(ctx, tree, "main", func(context.Context) (string, error) {
		time.Sleep(time.Millisecond)
		return "worker done", nil
	})
	pool.Submit(ctx, tree, "main", func(context.Context) (string, error) {
		panic("worker crash")
	})
	if peak := pool.Wait(); peak > 2 {
		t.Fatalf("worker pool exceeded cap 2: %d", peak)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	runner := New(prov, Config{
		Model:        "claude-sonnet",
		Dialect:      tool.DialectAnthropic,
		Manifest:     reg.Compile(),
		Tree:         tree,
		Scheduler:    &toolexec.Scheduler{MaxConcurrency: 4, Cache: toolexec.NewEpochCache()},
		Ledger:       budget.NewLedger(budget.Envelope{SoftLimitUSD: 0.001, HardLimitUSD: 1.0}),
		Pricing:      budget.AnthropicSonnet,
		LoopDetector: toolexec.NewLoopDetector(toolexec.LoopConfig{MaxRepeats: 3}),
		Hooks:        hooks,
		Observer:     SlogObserver(logger),
	})

	res, err := runner.Run(ctx, RunInput{Prompt: "Teach me"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if res.FinalText != "All complete." || res.LLMCalls != 3 || res.BudgetStatus != budget.StatusSoftLimit {
		t.Fatalf("unexpected RunResult: %+v", res)
	}
	if len(tree.PendingSteers("main")) != 0 {
		t.Fatalf("expected steers acked cleanly, left: %+v", tree.PendingSteers("main"))
	}
	// Verify steer message reached Turn 1 request and PostMutateCheck reached Turn 3 request.
	if !strings.Contains(prov.seen[0].Messages[len(prov.seen[0].Messages)-1].Parts[0].Text, "worker") {
		t.Fatalf("expected steer injected in Turn 1 volatile tail")
	}
	lastGroupMsg := tree.Groups("main")[2].Messages[1]
	if !strings.Contains(lastGroupMsg.Parts[2].Text, "[auto_check: ok]") {
		t.Fatalf("expected PostMutateCheck appended to write_file result: %s", lastGroupMsg.Parts[2].Text)
	}

	// Early stream break must close underlying provider stream cleanly.
	p2 := &stubProvider{
		steps: [][]model.StreamEvent{{
			{Kind: model.EventTextDelta, Text: "one"},
			{Kind: model.EventTextDelta, Text: "two"},
			{Kind: model.EventDone},
		}},
	}
	r2 := New(p2, Config{Model: "m"})
	for ev, err := range r2.Stream(ctx, RunInput{Prompt: "hi"}) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Kind == EventModelEvent {
			break
		}
	}
	if p2.closed.Load() != 1 {
		t.Fatalf("early break did not close provider stream")
	}
}

func TestRunnerFatalErrorAndHardBudget(t *testing.T) {
	ctx := context.Background()
	reg := tool.NewRegistry()
	fatalTool, _ := tool.New("boom", "Fatal", func(context.Context, struct{}) (string, error) {
		return "", tool.Fatal(errors.New("sandbox lost"))
	})
	reg.Register(fatalTool)

	prov := &stubProvider{
		steps: [][]model.StreamEvent{{
			{Kind: model.EventToolCallDone, ToolCall: &model.ToolCall{ID: "c1", Name: "boom"}},
			{Kind: model.EventDone, Usage: &model.Usage{OutputTokens: 100}},
		}},
	}
	r := New(prov, Config{Model: "m", Manifest: reg.Compile()})
	if _, err := r.Run(ctx, RunInput{Prompt: "go"}); !tool.IsFatal(err) {
		t.Fatalf("expected fatal error propagation, got %v", err)
	}

	// Hard budget exceeded returns *budget.BudgetError.
	prov2 := &stubProvider{
		steps: [][]model.StreamEvent{{
			{Kind: model.EventTextDelta, Text: "expensive"},
			{Kind: model.EventDone, Usage: &model.Usage{OutputTokens: 10000}},
		}},
	}
	r2 := New(prov2, Config{
		Model:   "m",
		Ledger:  budget.NewLedger(budget.Envelope{HardLimitUSD: 0.01}),
		Pricing: budget.AnthropicSonnet,
	})
	if _, err := r2.Run(ctx, RunInput{Prompt: "go"}); !budget.IsExceeded(err) {
		t.Fatalf("expected budget exceeded error, got %v", err)
	}
}

func TestRunnerSystemNotDuplicatedAndMultimodalParts(t *testing.T) {
	ctx := context.Background()
	reg := tool.NewRegistry()

	type snapArg struct {
		Target string `json:"target"`
	}
	imgBytes := []byte{0x89, 0x50, 0x4e, 0x47}
	imgTool, err := tool.New("screenshot", "Capture image", func(_ context.Context, a snapArg) (tool.Result, error) {
		return tool.Result{
			Text: "captured " + a.Target,
			Parts: []model.Part{{
				Kind:     model.PartImage,
				MimeType: "image/png",
				Data:     bytes.Clone(imgBytes),
			}},
		}, nil
	}, tool.WithEffects(tool.EffectSpec{
		Kind:  tool.EffectRead,
		Reads: func(json.RawMessage) []string { return []string{"screen:main"} },
	}))
	if err != nil {
		t.Fatal(err)
	}
	reg.Register(imgTool)

	tree := session.NewTree("main", "")
	prov := &stubProvider{
		steps: [][]model.StreamEvent{
			{
				{Kind: model.EventToolCallDone, ToolCall: &model.ToolCall{ID: "c1", Name: "screenshot", Input: json.RawMessage(`{"target":"app"}`)}},
				{Kind: model.EventDone, StopReason: model.StopToolUse},
			},
			{
				{Kind: model.EventTextDelta, Text: "saw screenshot"},
				{Kind: model.EventDone, StopReason: model.StopEndTurn},
			},
		},
	}

	sys := []model.SystemPart{{Text: "You are a concise Go agent.", CacheBreakpoint: true}}
	r := New(prov, Config{
		Model:    "m",
		Manifest: reg.Compile(),
		System:   sys,
		Tree:     tree,
	})
	res, err := r.Run(ctx, RunInput{Prompt: "take a screenshot"})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.FinalText != "saw screenshot" || len(prov.seen) != 2 {
		t.Fatalf("unexpected run result: %+v seen=%d", res, len(prov.seen))
	}

	for i, req := range prov.seen {
		if len(req.System) != 1 || req.System[0].Text != "You are a concise Go agent." {
			t.Fatalf("request %d unexpected System: %+v", i, req.System)
		}
		for _, m := range req.Messages {
			if m.Role == model.RoleSystem {
				t.Fatalf("request %d duplicated RoleSystem in req.Messages: %+v", i, req.Messages)
			}
		}
	}

	var sawImgInReq bool
	for _, m := range prov.seen[1].Messages {
		for _, p := range m.Parts {
			if p.Kind == model.PartImage && p.MimeType == "image/png" && bytes.Equal(p.Data, imgBytes) {
				sawImgInReq = true
			}
		}
	}
	if !sawImgInReq {
		t.Fatalf("expected multimodal PartImage in second request messages: %+v", prov.seen[1].Messages)
	}

	var sawImgInTree bool
	for _, g := range tree.Groups("main") {
		for _, m := range g.Messages {
			for _, p := range m.Parts {
				if p.Kind == model.PartImage && p.MimeType == "image/png" && bytes.Equal(p.Data, imgBytes) {
					sawImgInTree = true
				}
			}
		}
	}
	if !sawImgInTree {
		t.Fatalf("expected multimodal PartImage in tree.Groups")
	}
}
