package harness

import (
	"context"
	"log/slog"

	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/prompt"
	"github.com/VictorNaniii/harnesskit-go/toolexec"
)

// Hooks allows deterministic interception and enrichment around model and tool
// steps without modifying the core runner loop.
type Hooks struct {
	BeforeModel     func(ctx context.Context, req *model.Request, compiled *prompt.CompiledRequest) error
	AfterModel      func(ctx context.Context, resp *model.Response)
	BeforeTool      func(ctx context.Context, call model.ToolCall, resp *model.Response) (blockReason string)
	AfterTool       func(ctx context.Context, call model.ToolCall, res toolexec.Result, resp *model.Response)
	PostMutateCheck func(ctx context.Context, call model.ToolCall, res toolexec.Result) (extraObservation string)
}

// EventKind identifies one lifecycle event emitted by Runner.Stream.
type EventKind uint8

const (
	EventTurnStart EventKind = iota
	EventModelEvent
	EventToolStart
	EventToolResult
	EventBudgetSoftLimit
	EventLoopNudge
	EventLoopBreak
	EventTurnEnd
	EventDone
)

// Event represents a single harness runtime event yielded to callers/observers.
type Event struct {
	Kind       EventKind
	Turn       int
	Branch     string
	Model      *model.StreamEvent
	ToolCall   *model.ToolCall
	ToolResult *toolexec.Result
	Message    string
	Result     *RunResult
}

// Observer receives harness lifecycle events asynchronously or inline for
// logging and metrics.
type Observer interface {
	OnEvent(ctx context.Context, ev Event)
}

type slogObserver struct {
	log *slog.Logger
}

// SlogObserver adapts a standard library *slog.Logger as an Observer.
func SlogObserver(logger *slog.Logger) Observer {
	if logger == nil {
		return nil
	}
	return slogObserver{log: logger}
}

func (o slogObserver) OnEvent(ctx context.Context, ev Event) {
	switch ev.Kind {
	case EventTurnStart:
		o.log.DebugContext(ctx, "harness turn start", slog.Int("turn", ev.Turn), slog.String("branch", ev.Branch))
	case EventToolStart:
		if ev.ToolCall != nil {
			o.log.DebugContext(ctx, "harness tool start", slog.Int("turn", ev.Turn), slog.String("tool", ev.ToolCall.Name), slog.String("id", ev.ToolCall.ID))
		}
	case EventToolResult:
		if ev.ToolResult != nil {
			o.log.DebugContext(ctx, "harness tool result",
				slog.Int("turn", ev.Turn),
				slog.String("tool", ev.ToolResult.Name),
				slog.Bool("error", ev.ToolResult.Result.IsError),
				slog.Bool("from_cache", ev.ToolResult.FromCache),
				slog.Bool("panicked", ev.ToolResult.Panicked))
		}
	case EventBudgetSoftLimit:
		o.log.WarnContext(ctx, "harness soft budget reached", slog.Int("turn", ev.Turn), slog.String("branch", ev.Branch))
	case EventLoopNudge:
		o.log.WarnContext(ctx, "harness loop nudge", slog.Int("turn", ev.Turn), slog.String("msg", ev.Message))
	case EventLoopBreak:
		o.log.WarnContext(ctx, "harness loop circuit breaker", slog.Int("turn", ev.Turn), slog.String("msg", ev.Message))
	case EventDone:
		if ev.Result != nil {
			o.log.InfoContext(ctx, "harness done",
				slog.Int("turns", ev.Result.Turns),
				slog.Int("llm_calls", ev.Result.LLMCalls),
				slog.Float64("cost_usd", ev.Result.CostUSD))
		}
	}
}
