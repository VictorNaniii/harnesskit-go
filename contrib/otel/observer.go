package otel

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/VictorNaniii/harnesskit-go/harness"
)

// InstrumentationName is the default OpenTelemetry tracer and meter scope name.
const InstrumentationName = "github.com/VictorNaniii/harnesskit-go/contrib/otel"

// Config configures an OpenTelemetry harness Observer.
type Config struct {
	TracerProvider trace.TracerProvider
	MeterProvider  metric.MeterProvider
	TracerName     string
	MeterName      string
}

type turnKey struct {
	branch string
	turn   int
}

type toolKey struct {
	branch string
	turn   int
	callID string
}

// Observer implements harness.Observer by recording turn/tool spans and
// runtime metrics via OpenTelemetry.
type Observer struct {
	tracer trace.Tracer

	turnsCounter       metric.Int64Counter
	toolCallsCounter   metric.Int64Counter
	tokensCounter      metric.Int64Counter
	costCounter        metric.Float64Counter
	loopBreaksCounter  metric.Int64Counter
	softLimitsCounter  metric.Int64Counter

	mu        sync.Mutex
	turnSpans map[turnKey][]trace.Span
	toolSpans map[toolKey][]trace.Span
}

// New constructs an Observer backed by cfg's TracerProvider and MeterProvider.
func New(cfg Config) (*Observer, error) {
	tp := cfg.TracerProvider
	if tp == nil {
		tp = otel.GetTracerProvider()
	}
	mp := cfg.MeterProvider
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	tracerName := cfg.TracerName
	if tracerName == "" {
		tracerName = InstrumentationName
	}
	meterName := cfg.MeterName
	if meterName == "" {
		meterName = InstrumentationName
	}

	meter := mp.Meter(meterName)
	turnsCounter, err := meter.Int64Counter("harness.turns", metric.WithDescription("Completed harness turns"))
	if err != nil {
		return nil, err
	}
	toolCallsCounter, err := meter.Int64Counter("harness.tool.calls", metric.WithDescription("Completed harness tool calls"))
	if err != nil {
		return nil, err
	}
	tokensCounter, err := meter.Int64Counter("harness.tokens", metric.WithDescription("Tokens reported by harness runs"))
	if err != nil {
		return nil, err
	}
	costCounter, err := meter.Float64Counter("harness.cost.usd", metric.WithDescription("USD cost reported by harness runs"))
	if err != nil {
		return nil, err
	}
	loopBreaksCounter, err := meter.Int64Counter("harness.loop.breaks", metric.WithDescription("Doom-loop circuit breaker trips"))
	if err != nil {
		return nil, err
	}
	softLimitsCounter, err := meter.Int64Counter("harness.budget.soft_limits", metric.WithDescription("Budget soft-limit notices"))
	if err != nil {
		return nil, err
	}

	return &Observer{
		tracer:            tp.Tracer(tracerName),
		turnsCounter:      turnsCounter,
		toolCallsCounter:  toolCallsCounter,
		tokensCounter:     tokensCounter,
		costCounter:       costCounter,
		loopBreaksCounter: loopBreaksCounter,
		softLimitsCounter: softLimitsCounter,
		turnSpans:         make(map[turnKey][]trace.Span),
		toolSpans:         make(map[toolKey][]trace.Span),
	}, nil
}

// OnEvent records OpenTelemetry spans, events, and counters for ev.
func (o *Observer) OnEvent(ctx context.Context, ev harness.Event) {
	if o == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	tk := turnKey{branch: ev.Branch, turn: ev.Turn}

	switch ev.Kind {
	case harness.EventTurnStart:
		_, span := o.tracer.Start(ctx, "harness.turn", trace.WithAttributes(
			attribute.Int("harness.turn", ev.Turn),
			attribute.String("harness.branch", ev.Branch),
		))
		o.mu.Lock()
		pushSpan(o.turnSpans, tk, span)
		o.mu.Unlock()

	case harness.EventTurnEnd:
		o.mu.Lock()
		span := popSpan(o.turnSpans, tk)
		o.mu.Unlock()
		if span != nil {
			span.End()
		}
		o.turnsCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("harness.branch", ev.Branch)))

	case harness.EventToolStart:
		if ev.ToolCall == nil {
			return
		}
		o.mu.Lock()
		parent := peekSpan(o.turnSpans, tk)
		o.mu.Unlock()

		spanCtx := ctx
		if parent != nil {
			spanCtx = trace.ContextWithSpan(ctx, parent)
		}
		_, span := o.tracer.Start(spanCtx, "harness.tool", trace.WithAttributes(
			attribute.Int("harness.turn", ev.Turn),
			attribute.String("harness.branch", ev.Branch),
			attribute.String("harness.tool.call_id", ev.ToolCall.ID),
			attribute.String("harness.tool.name", ev.ToolCall.Name),
		))
		k := toolKey{branch: ev.Branch, turn: ev.Turn, callID: ev.ToolCall.ID}
		o.mu.Lock()
		pushSpan(o.toolSpans, k, span)
		o.mu.Unlock()

	case harness.EventToolResult:
		var (
			callID    string
			toolName  string
			fromCache bool
			isError   bool
			panicked  bool
		)
		if ev.ToolCall != nil {
			callID = ev.ToolCall.ID
			toolName = ev.ToolCall.Name
		}
		if ev.ToolResult != nil {
			if callID == "" {
				callID = ev.ToolResult.CallID
			}
			if toolName == "" {
				toolName = ev.ToolResult.Name
			}
			fromCache = ev.ToolResult.FromCache
			isError = ev.ToolResult.Result.IsError
			panicked = ev.ToolResult.Panicked
		}
		k := toolKey{branch: ev.Branch, turn: ev.Turn, callID: callID}
		o.mu.Lock()
		span := popSpan(o.toolSpans, k)
		o.mu.Unlock()
		if span != nil {
			span.SetAttributes(
				attribute.Bool("harness.tool.from_cache", fromCache),
				attribute.Bool("harness.tool.is_error", isError),
				attribute.Bool("harness.tool.panicked", panicked),
			)
			if panicked {
				span.SetStatus(codes.Error, "tool panicked")
			} else if isError {
				span.SetStatus(codes.Error, "tool returned error")
			}
			span.End()
		}
		o.toolCallsCounter.Add(ctx, 1, metric.WithAttributes(
			attribute.String("harness.tool.name", toolName),
			attribute.Bool("harness.tool.from_cache", fromCache),
			attribute.Bool("harness.tool.is_error", isError),
			attribute.Bool("harness.tool.panicked", panicked),
		))

	case harness.EventBudgetSoftLimit:
		o.mu.Lock()
		span := peekSpan(o.turnSpans, tk)
		o.mu.Unlock()
		if span != nil {
			span.AddEvent("harness.budget.soft_limit", trace.WithAttributes(
				attribute.Int("harness.turn", ev.Turn),
				attribute.String("harness.branch", ev.Branch),
			))
		}
		o.softLimitsCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("harness.branch", ev.Branch)))

	case harness.EventLoopNudge:
		o.mu.Lock()
		span := peekSpan(o.turnSpans, tk)
		o.mu.Unlock()
		if span != nil {
			attrs := []attribute.KeyValue{attribute.String("message", ev.Message)}
			if ev.ToolCall != nil {
				attrs = append(attrs, attribute.String("harness.tool.name", ev.ToolCall.Name))
			}
			span.AddEvent("harness.loop.nudge", trace.WithAttributes(attrs...))
		}

	case harness.EventLoopBreak:
		o.mu.Lock()
		span := peekSpan(o.turnSpans, tk)
		o.mu.Unlock()
		if span != nil {
			attrs := []attribute.KeyValue{attribute.String("message", ev.Message)}
			if ev.ToolCall != nil {
				attrs = append(attrs, attribute.String("harness.tool.name", ev.ToolCall.Name))
			}
			span.AddEvent("harness.loop.break", trace.WithAttributes(attrs...))
		}
		toolName := ""
		if ev.ToolCall != nil {
			toolName = ev.ToolCall.Name
		}
		o.loopBreaksCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("harness.tool.name", toolName)))

	case harness.EventDone:
		if ev.Result != nil {
			branchAttr := attribute.String("harness.branch", ev.Branch)
			u := ev.Result.Usage
			if u.InputTokens > 0 {
				o.tokensCounter.Add(ctx, int64(u.InputTokens), metric.WithAttributes(branchAttr, attribute.String("token.kind", "input")))
			}
			if u.CacheReadTokens > 0 {
				o.tokensCounter.Add(ctx, int64(u.CacheReadTokens), metric.WithAttributes(branchAttr, attribute.String("token.kind", "cache_read")))
			}
			if u.CacheWrite5mTokens > 0 {
				o.tokensCounter.Add(ctx, int64(u.CacheWrite5mTokens), metric.WithAttributes(branchAttr, attribute.String("token.kind", "cache_write_5m")))
			}
			if u.CacheWrite1hTokens > 0 {
				o.tokensCounter.Add(ctx, int64(u.CacheWrite1hTokens), metric.WithAttributes(branchAttr, attribute.String("token.kind", "cache_write_1h")))
			}
			if u.OutputTokens > 0 {
				o.tokensCounter.Add(ctx, int64(u.OutputTokens), metric.WithAttributes(branchAttr, attribute.String("token.kind", "output")))
			}
			if u.ReasoningTokens > 0 {
				o.tokensCounter.Add(ctx, int64(u.ReasoningTokens), metric.WithAttributes(branchAttr, attribute.String("token.kind", "reasoning")))
			}
			if ev.Result.CostUSD > 0 {
				o.costCounter.Add(ctx, ev.Result.CostUSD, metric.WithAttributes(branchAttr))
			}
		}
	}
}

// Close ends any still-open turn or tool spans cleanly (e.g. after fatal errors
// or early stream cancellation). Calling Close multiple times is safe.
func (o *Observer) Close() {
	if o == nil {
		return
	}
	o.mu.Lock()
	var openTools, openTurns []trace.Span
	for k, list := range o.toolSpans {
		openTools = append(openTools, list...)
		delete(o.toolSpans, k)
	}
	for k, list := range o.turnSpans {
		openTurns = append(openTurns, list...)
		delete(o.turnSpans, k)
	}
	o.mu.Unlock()

	for _, sp := range openTools {
		sp.End()
	}
	for _, sp := range openTurns {
		sp.End()
	}
}

func pushSpan[K comparable](m map[K][]trace.Span, k K, sp trace.Span) {
	m[k] = append(m[k], sp)
}

func peekSpan[K comparable](m map[K][]trace.Span, k K) trace.Span {
	list := m[k]
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1]
}

func popSpan[K comparable](m map[K][]trace.Span, k K) trace.Span {
	list := m[k]
	if len(list) == 0 {
		return nil
	}
	sp := list[0]
	if len(list) == 1 {
		delete(m, k)
	} else {
		m[k] = list[1:]
	}
	return sp
}
