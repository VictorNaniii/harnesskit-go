package model

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"sync/atomic"
	"testing"
)

type fakeStreamProvider struct {
	events []StreamEvent
	closed atomic.Bool
}

func (f *fakeStreamProvider) Stream(_ context.Context, _ *Request) iter.Seq2[StreamEvent, error] {
	return func(yield func(StreamEvent, error) bool) {
		defer f.closed.Store(true)
		for _, ev := range f.events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestCollectMultiPartAndToolDeltas(t *testing.T) {
	p := &fakeStreamProvider{
		events: []StreamEvent{
			{Kind: EventThinkingDelta, Thinking: &ThinkingPart{Provider: ProviderAnthropic, Model: "claude-sonnet", Text: "Step 1: ", Signature: "sig_abc"}},
			{Kind: EventThinkingDelta, Text: "read file."},
			{Kind: EventTextDelta, Text: "Checking "},
			{Kind: EventTextDelta, Text: "main.go"},
			{Kind: EventToolCallStart, ToolCallID: "call_1", ToolName: "read_file"},
			{Kind: EventToolCallDelta, ToolCallID: "call_1", ArgsDelta: `{"path":`},
			{Kind: EventToolCallDelta, ToolCallID: "call_1", ArgsDelta: `"main.go"}`},
			{Kind: EventToolCallDone, ToolCallID: "call_1"},
			{Kind: EventUsage, Usage: &Usage{InputTokens: 100, CacheReadTokens: 900, CacheWrite5mTokens: 200}},
			{Kind: EventDone, Usage: &Usage{OutputTokens: 45, ReasoningTokens: 15}, StopReason: StopToolUse},
		},
	}

	resp, err := Collect(context.Background(), p, &Request{
		Model:       "claude-sonnet",
		Temperature: new(0.2),
		MaxTokens:   new(1024),
	})
	if err != nil {
		t.Fatalf("Collect error: %v", err)
	}
	if !p.closed.Load() {
		t.Fatalf("expected iterator cleanup to close stream")
	}
	if resp.StopReason != StopToolUse {
		t.Fatalf("unexpected stop reason: %s", resp.StopReason)
	}
	if len(resp.ToolCalls) != 1 || string(resp.ToolCalls[0].Input) != `{"path":"main.go"}` {
		t.Fatalf("unexpected tool calls: %+v", resp.ToolCalls)
	}
	if resp.Usage.TotalInputTokens() != 1200 || resp.Usage.OutputTokens != 45 || resp.Usage.ReasoningTokens != 15 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
	if len(resp.Message.Parts) != 3 {
		t.Fatalf("expected thinking + text + tool_use parts, got %d", len(resp.Message.Parts))
	}
	tp := resp.Message.Parts[0].Thinking
	if tp == nil || tp.Signature != "sig_abc" || tp.Text != "Step 1: read file." {
		t.Fatalf("unexpected thinking part: %+v", tp)
	}
}

func TestStreamEarlyBreakClosesResource(t *testing.T) {
	p := &fakeStreamProvider{
		events: []StreamEvent{
			{Kind: EventTextDelta, Text: "a"},
			{Kind: EventTextDelta, Text: "b"},
			{Kind: EventTextDelta, Text: "c"},
		},
	}

	count := 0
	for ev, err := range p.Stream(context.Background(), &Request{Model: "m"}) {
		if err != nil {
			t.Fatal(err)
		}
		count++
		if ev.Text == "a" {
			break
		}
	}
	if count != 1 || !p.closed.Load() {
		t.Fatalf("early break did not close iterator cleanly: count=%d closed=%v", count, p.closed.Load())
	}
}

func TestIsRetryableWithErrorsAsType(t *testing.T) {
	err429 := fmt.Errorf("wrapped: %w", &APIError{StatusCode: 429, Code: "rate_limit", Message: "slow down"})
	err529 := &APIError{StatusCode: 529, Message: "overloaded"}
	err400 := &APIError{StatusCode: 400, Message: "bad request"}
	errCanceled := fmt.Errorf("aborted: %w", context.Canceled)

	if !IsRetryable(err429) || !IsRetryable(err529) {
		t.Fatalf("expected 429 and 529 to be retryable")
	}
	if IsRetryable(err400) || IsRetryable(errCanceled) || IsRetryable(errors.New("plain")) {
		t.Fatalf("expected 400, canceled, and plain error not to be retryable")
	}
}
