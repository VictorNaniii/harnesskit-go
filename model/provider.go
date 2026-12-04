package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"sync"
	"time"
)

const maxPooledCollectBufCap = 64 << 10

var collectBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 4<<10))
	},
}

func getCollectBuf() *bytes.Buffer {
	b := collectBufPool.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

func putCollectBuf(b *bytes.Buffer) {
	if b == nil || b.Cap() > maxPooledCollectBufCap {
		return
	}
	b.Reset()
	collectBufPool.Put(b)
}

// Provider is the single-method streaming interface implemented by LLM adapters.
//
// Implementations must start network I/O lazily inside the returned iter.Seq2
// closure and close response bodies via defer when iteration finishes or breaks.
// Returned iterators are single-pass.
type Provider interface {
	Stream(ctx context.Context, req *Request) iter.Seq2[StreamEvent, error]
}

// APIError captures structured upstream HTTP or provider stream failures.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
	RetryAfter time.Duration
	Temporary  bool
}

func (e *APIError) Error() string {
	if e == nil {
		return "model: nil api error"
	}
	if e.Code != "" {
		return fmt.Sprintf("model: provider error (%d %s): %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("model: provider error (%d): %s", e.StatusCode, e.Message)
}

// IsRetryable reports whether err represents a transient upstream error
// suitable for bounded retry. Canceled contexts are never retryable.
func IsRetryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok {
		return false
	}
	return apiErr.Temporary || apiErr.StatusCode == 429 || apiErr.StatusCode >= 500
}

type pendingToolCall struct {
	id   string
	name string
	buf  *bytes.Buffer
	done bool
	raw  json.RawMessage
}

// Collect consumes p.Stream(ctx, req), assembling text, thinking blocks,
// streamed tool-call JSON arguments, usage totals, and stop reason into a
// single Response.
func Collect(ctx context.Context, p Provider, req *Request) (*Response, error) {
	if p == nil {
		return nil, errors.New("model: nil provider")
	}
	textBuf := getCollectBuf()
	defer putCollectBuf(textBuf)

	thinkBuf := getCollectBuf()
	defer putCollectBuf(thinkBuf)

	var (
		hasThinking  bool
		thinkMeta    ThinkingPart
		toolCalls    []*pendingToolCall
		toolIndexMap = make(map[string]int)
		usage        Usage
		stopReason   StopReason
	)
	defer func() {
		for _, tc := range toolCalls {
			putCollectBuf(tc.buf)
		}
	}()

	ensureCall := func(id, name string) *pendingToolCall {
		if id != "" {
			if idx, ok := toolIndexMap[id]; ok {
				if name != "" && toolCalls[idx].name == "" {
					toolCalls[idx].name = name
				}
				return toolCalls[idx]
			}
		}
		if id == "" && len(toolCalls) > 0 && !toolCalls[len(toolCalls)-1].done {
			return toolCalls[len(toolCalls)-1]
		}
		tc := &pendingToolCall{
			id:   id,
			name: name,
			buf:  getCollectBuf(),
		}
		if id != "" {
			toolIndexMap[id] = len(toolCalls)
		}
		toolCalls = append(toolCalls, tc)
		return tc
	}

	for ev, err := range p.Stream(ctx, req) {
		if err != nil {
			return nil, err
		}
		switch ev.Kind {
		case EventTextDelta:
			textBuf.WriteString(ev.Text)

		case EventThinkingDelta:
			hasThinking = true
			if ev.Thinking != nil {
				if ev.Thinking.Provider != "" {
					thinkMeta.Provider = ev.Thinking.Provider
				}
				if ev.Thinking.Model != "" {
					thinkMeta.Model = ev.Thinking.Model
				}
				if ev.Thinking.Signature != "" {
					thinkMeta.Signature = ev.Thinking.Signature
				}
				if ev.Thinking.Text != "" {
					thinkBuf.WriteString(ev.Thinking.Text)
				}
			}
			if ev.Text != "" {
				thinkBuf.WriteString(ev.Text)
			}

		case EventToolCallStart:
			ensureCall(ev.ToolCallID, ev.ToolName)

		case EventToolCallDelta:
			tc := ensureCall(ev.ToolCallID, ev.ToolName)
			tc.buf.WriteString(ev.ArgsDelta)

		case EventToolCallDone:
			if ev.ToolCall != nil {
				tc := ensureCall(ev.ToolCall.ID, ev.ToolCall.Name)
				tc.done = true
				if len(ev.ToolCall.Input) > 0 {
					tc.raw = bytes.Clone(ev.ToolCall.Input)
				}
			} else {
				tc := ensureCall(ev.ToolCallID, ev.ToolName)
				tc.done = true
			}

		case EventUsage:
			if ev.Usage != nil {
				usage.Add(*ev.Usage)
			}

		case EventDone:
			if ev.Usage != nil {
				usage.Add(*ev.Usage)
			}
			if ev.StopReason != "" {
				stopReason = ev.StopReason
			}
		}
	}

	var parts []Part
	if hasThinking {
		tp := thinkMeta
		tp.Text = thinkBuf.String()
		parts = append(parts, Part{
			Kind:     PartThinking,
			Thinking: &tp,
		})
	}
	if textBuf.Len() > 0 {
		parts = append(parts, Part{
			Kind: PartText,
			Text: textBuf.String(),
		})
	}

	outCalls := make([]ToolCall, 0, len(toolCalls))
	for _, tc := range toolCalls {
		input := tc.raw
		if len(input) == 0 && tc.buf.Len() > 0 {
			input = bytes.Clone(tc.buf.Bytes())
		}
		if len(input) == 0 {
			input = json.RawMessage(`{}`)
		}
		call := ToolCall{
			ID:    tc.id,
			Name:  tc.name,
			Input: input,
		}
		outCalls = append(outCalls, call)
		parts = append(parts, Part{
			Kind:       PartToolUse,
			ToolCallID: call.ID,
			ToolName:   call.Name,
			ToolInput:  call.Input,
		})
	}

	if stopReason == "" {
		if len(outCalls) > 0 {
			stopReason = StopToolUse
		} else {
			stopReason = StopEndTurn
		}
	}

	return &Response{
		Message: Message{
			Role:  RoleAssistant,
			Parts: parts,
		},
		ToolCalls:  outCalls,
		Usage:      usage,
		StopReason: stopReason,
	}, nil
}
