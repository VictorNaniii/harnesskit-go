package harnesstest

import (
	"context"
	"iter"
	"sync"
	"sync/atomic"

	"github.com/VictorNaniii/harnesskit-go/model"
)

// ScriptedStep configures one scripted response or fault injection on ScriptedProvider.
type ScriptedStep struct {
	Thinking       *model.ThinkingPart
	Text           string
	ToolCalls      []model.ToolCall
	Usage          *model.Usage
	StopReason     model.StopReason
	Err            error
	ErrAfterEvents int // when >0 and Err!=nil, yields up to N events before failing
	ChunkSize      int // when >0, splits text and tool arguments into ChunkSize byte deltas
}

// FuncProvider adapts a streaming function to model.Provider.
type FuncProvider func(ctx context.Context, req *model.Request) iter.Seq2[model.StreamEvent, error]

// Stream invokes f lazily.
func (f FuncProvider) Stream(ctx context.Context, req *model.Request) iter.Seq2[model.StreamEvent, error] {
	return f(ctx, req)
}

// ScriptedProvider replays deterministic ScriptedSteps lazily and captures all
// requests observed for test assertions.
type ScriptedProvider struct {
	mu     sync.Mutex
	steps  []ScriptedStep
	idx    int
	seen   []*model.Request
	closed atomic.Int32
}

// NewScriptedProvider creates a ScriptedProvider returning steps sequentially.
func NewScriptedProvider(steps ...ScriptedStep) *ScriptedProvider {
	cp := make([]ScriptedStep, len(steps))
	copy(cp, steps)
	return &ScriptedProvider{steps: cp}
}

// Seen returns a snapshot of all *model.Requests received so far.
func (p *ScriptedProvider) Seen() []*model.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*model.Request, len(p.seen))
	copy(out, p.seen)
	return out
}

// ClosedCount returns how many opened streams completed or broke cleanly.
func (p *ScriptedProvider) ClosedCount() int {
	return int(p.closed.Load())
}

// Stream implements model.Provider lazily inside the returned iter.Seq2 closure.
func (p *ScriptedProvider) Stream(ctx context.Context, req *model.Request) iter.Seq2[model.StreamEvent, error] {
	return func(yield func(model.StreamEvent, error) bool) {
		defer p.closed.Add(1)

		p.mu.Lock()
		p.seen = append(p.seen, req)
		var step ScriptedStep
		if p.idx < len(p.steps) {
			step = p.steps[p.idx]
			p.idx++
		} else {
			step = ScriptedStep{Text: "done", StopReason: model.StopEndTurn}
		}
		p.mu.Unlock()

		if step.Err != nil && step.ErrAfterEvents <= 0 {
			yield(model.StreamEvent{}, step.Err)
			return
		}

		emitted := 0
		emit := func(ev model.StreamEvent) bool {
			if err := ctx.Err(); err != nil {
				yield(model.StreamEvent{}, err)
				return false
			}
			if !yield(ev, nil) {
				return false
			}
			emitted++
			if step.Err != nil && emitted >= step.ErrAfterEvents {
				yield(model.StreamEvent{}, step.Err)
				return false
			}
			return true
		}

		if step.Thinking != nil {
			tp := *step.Thinking
			if !emit(model.StreamEvent{Kind: model.EventThinkingDelta, Thinking: &tp}) {
				return
			}
		}

		if step.Text != "" {
			if step.ChunkSize > 0 {
				for i := 0; i < len(step.Text); i += step.ChunkSize {
					end := min(len(step.Text), i+step.ChunkSize)
					if !emit(model.StreamEvent{Kind: model.EventTextDelta, Text: step.Text[i:end]}) {
						return
					}
				}
			} else {
				if !emit(model.StreamEvent{Kind: model.EventTextDelta, Text: step.Text}) {
					return
				}
			}
		}

		for _, tc := range step.ToolCalls {
			if step.ChunkSize > 0 && len(tc.Input) > 0 {
				if !emit(model.StreamEvent{Kind: model.EventToolCallStart, ToolCallID: tc.ID, ToolName: tc.Name}) {
					return
				}
				raw := string(tc.Input)
				for i := 0; i < len(raw); i += step.ChunkSize {
					end := min(len(raw), i+step.ChunkSize)
					if !emit(model.StreamEvent{Kind: model.EventToolCallDelta, ToolCallID: tc.ID, ArgsDelta: raw[i:end]}) {
						return
					}
				}
				if !emit(model.StreamEvent{Kind: model.EventToolCallDone, ToolCallID: tc.ID, ToolName: tc.Name}) {
					return
				}
			} else {
				tcCopy := tc
				if !emit(model.StreamEvent{Kind: model.EventToolCallDone, ToolCall: &tcCopy}) {
					return
				}
			}
		}

		if step.Err != nil {
			yield(model.StreamEvent{}, step.Err)
			return
		}

		stop := step.StopReason
		if stop == "" {
			if len(step.ToolCalls) > 0 {
				stop = model.StopToolUse
			} else {
				stop = model.StopEndTurn
			}
		}
		var u *model.Usage
		if step.Usage != nil {
			uc := *step.Usage
			u = &uc
		}
		_ = emit(model.StreamEvent{
			Kind:       model.EventDone,
			Usage:      u,
			StopReason: stop,
		})
	}
}
