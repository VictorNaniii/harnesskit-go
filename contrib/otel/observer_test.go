package otel_test

import (
	"context"
	"encoding/json"
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/VictorNaniii/harnesskit-go/budget"
	hkotel "github.com/VictorNaniii/harnesskit-go/contrib/otel"
	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/harnesstest"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/tool"
	"github.com/VictorNaniii/harnesskit-go/toolexec"
)

func TestObserverTracesAndMetrics(t *testing.T) {
	ctx := context.Background()

	spanExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spanExp))
	defer func() { _ = tp.Shutdown(ctx) }()

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(ctx) }()

	obs, err := hkotel.New(hkotel.Config{
		TracerProvider: tp,
		MeterProvider:  mp,
	})
	if err != nil {
		t.Fatalf("hkotel.New failed: %v", err)
	}
	defer obs.Close()

	reg := tool.NewRegistry()
	type echoArg struct {
		Msg string `json:"msg"`
	}
	echoTool, err := tool.New("echo", "Echo", func(_ context.Context, a echoArg) (string, error) {
		return a.Msg, nil
	}, tool.WithEffects(tool.EffectSpec{
		Kind:  tool.EffectRead,
		Reads: func(json.RawMessage) []string { return []string{"mem:echo"} },
	}))
	if err != nil {
		t.Fatal(err)
	}
	reg.Register(echoTool)

	prov := harnesstest.NewScriptedProvider(
		harnesstest.ScriptedStep{
			ToolCalls: []model.ToolCall{{ID: "c1", Name: "echo", Input: json.RawMessage(`{"msg":"one"}`)}},
			Usage:     &model.Usage{InputTokens: 500, OutputTokens: 100},
		},
		harnesstest.ScriptedStep{
			ToolCalls: []model.ToolCall{{ID: "c2", Name: "echo", Input: json.RawMessage(`{"msg":"one"}`)}},
			Usage:     &model.Usage{InputTokens: 600, CacheReadTokens: 400, OutputTokens: 50},
		},
		harnesstest.ScriptedStep{
			ToolCalls: []model.ToolCall{{ID: "c3", Name: "echo", Input: json.RawMessage(`{"msg":"one"}`)}},
			Usage:     &model.Usage{InputTokens: 700, OutputTokens: 20},
		},
		harnesstest.ScriptedStep{
			Text:  "all done",
			Usage: &model.Usage{InputTokens: 800, OutputTokens: 10},
		},
	)

	runner := harness.New(prov, harness.Config{
		Model:        "claude-sonnet-4-5",
		Manifest:     reg.Compile(),
		Ledger:       budget.NewLedger(budget.Envelope{SoftLimitUSD: 0.001, HardLimitUSD: 1.0}),
		Pricing:      budget.AnthropicSonnet,
		LoopDetector: toolexec.NewLoopDetector(toolexec.LoopConfig{MaxRepeats: 3}),
		Observer:     obs,
	})

	res, err := runner.Run(ctx, harness.RunInput{Prompt: "run checks"})
	if err != nil {
		t.Fatalf("runner.Run error: %v", err)
	}
	if !res.LoopBroken || res.LLMCalls != 4 {
		t.Fatalf("unexpected run result: %+v", res)
	}

	spans := spanExp.GetSpans()
	var turnCount, toolCount, loopBreakEvents, softLimitEvents int
	for _, s := range spans {
		switch s.Name {
		case "harness.turn":
			turnCount++
			for _, ev := range s.Events {
				if ev.Name == "harness.loop.break" {
					loopBreakEvents++
				}
				if ev.Name == "harness.budget.soft_limit" {
					softLimitEvents++
				}
			}
		case "harness.tool":
			toolCount++
		}
	}
	if turnCount != 4 || toolCount != 3 || loopBreakEvents != 1 || softLimitEvents != 1 {
		t.Fatalf("unexpected spans/events: turns=%d tools=%d loopBreaks=%d softLimits=%d",
			turnCount, toolCount, loopBreakEvents, softLimitEvents)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatal(err)
	}
	seenMetrics := make(map[string]bool)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			seenMetrics[m.Name] = true
		}
	}
	for _, want := range []string{
		"harness.turns",
		"harness.tool.calls",
		"harness.tokens",
		"harness.cost.usd",
		"harness.loop.breaks",
		"harness.budget.soft_limits",
	} {
		if !seenMetrics[want] {
			t.Fatalf("missing metric %q in collected metrics: %+v", want, seenMetrics)
		}
	}

	// Early stream break leaves open turn span until Close ends it cleanly.
	spanExp.Reset()
	p2 := harnesstest.NewScriptedProvider(
		harnesstest.ScriptedStep{Text: "partial"},
	)
	r2 := harness.New(p2, harness.Config{Model: "m", Observer: obs})
	for _, err := range r2.Stream(ctx, harness.RunInput{Prompt: "hi"}) {
		if err != nil {
			t.Fatal(err)
		}
		break
	}
	if len(spanExp.GetSpans()) != 0 {
		t.Fatalf("expected open turn span not yet ended before Close()")
	}
	obs.Close()
	if len(spanExp.GetSpans()) != 1 {
		t.Fatalf("expected Close() to flush 1 open turn span, got %d", len(spanExp.GetSpans()))
	}
}

func TestConcurrentSameBranchTurnSpans(t *testing.T) {
	ctx := context.Background()
	spanExp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spanExp))
	defer func() { _ = tp.Shutdown(ctx) }()

	obs, err := hkotel.New(hkotel.Config{TracerProvider: tp})
	if err != nil {
		t.Fatal(err)
	}
	defer obs.Close()

	// Two concurrent runs with identical Branch and Turn should not prematurely end each other.
	obs.OnEvent(ctx, harness.Event{Kind: harness.EventTurnStart, Turn: 1, Branch: "worker"})
	obs.OnEvent(ctx, harness.Event{Kind: harness.EventTurnStart, Turn: 1, Branch: "worker"})
	if len(spanExp.GetSpans()) != 0 {
		t.Fatalf("expected second start not to prematurely end first span, got %d", len(spanExp.GetSpans()))
	}
	obs.OnEvent(ctx, harness.Event{Kind: harness.EventTurnEnd, Turn: 1, Branch: "worker"})
	if len(spanExp.GetSpans()) != 1 {
		t.Fatalf("expected 1 completed span after first TurnEnd, got %d", len(spanExp.GetSpans()))
	}
	obs.OnEvent(ctx, harness.Event{Kind: harness.EventTurnEnd, Turn: 1, Branch: "worker"})
	if len(spanExp.GetSpans()) != 2 {
		t.Fatalf("expected 2 completed spans after second TurnEnd, got %d", len(spanExp.GetSpans()))
	}
}
