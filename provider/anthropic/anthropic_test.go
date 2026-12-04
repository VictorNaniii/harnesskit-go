package anthropic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VictorNaniii/harnesskit-go/model"
)

func TestStreamWireEncodingAndSSECollection(t *testing.T) {
	var (
		gotHeaders http.Header
		gotBody    map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		gotHeaders = r.Header.Clone()
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Fatal(err)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		events := []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":120,\"cache_read_input_tokens\":400,\"cache_creation\":{\"ephemeral_5m_input_tokens\":80,\"ephemeral_1h_input_tokens\":20}}}}\n\n",
			"event: ping\ndata: {\"type\":\"ping\"}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"plan \"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"step\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig-ant\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"Checking \"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"files\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"read_file\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":2,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\\\"go.mod\\\"}\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":2}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":42}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}
		for _, frame := range events {
			_, _ = io.WriteString(w, frame)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	client := New("sk-test", func(c *Config) {
		c.BaseURL = srv.URL
		c.ThinkingBudgetTokens = 1024
	})

	img := []byte{0x89, 0x50, 0x4e, 0x47}
	req := &model.Request{
		Model: "claude-sonnet-4-5",
		System: []model.SystemPart{
			{Text: "Sys prefix", CacheBreakpoint: true},
		},
		Tools: []model.ToolSpec{{
			Name:        "read_file",
			Description: "Read a file",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		}},
		Messages: []model.Message{
			{
				Role: model.RoleAssistant,
				Parts: []model.Part{
					{
						Kind: model.PartThinking,
						Thinking: &model.ThinkingPart{
							Provider:  model.ProviderOpenAI,
							Model:     "gpt-5",
							Text:      "foreign thought",
							Signature: "sig-foreign",
						},
					},
					{
						Kind: model.PartThinking,
						Thinking: &model.ThinkingPart{
							Provider:  model.ProviderAnthropic,
							Model:     "claude-sonnet-4-5",
							Text:      "kept thought",
							Signature: "sig-keep",
						},
					},
					{Kind: model.PartText, Text: "prior answer"},
				},
			},
			{
				Role: model.RoleUser,
				Parts: []model.Part{
					{Kind: model.PartToolResult, ToolCallID: "tu_0", Text: "ok"},
					{Kind: model.PartImage, MimeType: "image/png", Data: img},
				},
			},
		},
		Breakpoints:  []int{0},
		Temperature:  new(0.2),
		MaxTokens:    new(2048),
		ExtraHeaders: map[string]string{"anthropic-beta": "interleaved-thinking"},
		ExtraBody:    map[string]json.RawMessage{"metadata": json.RawMessage(`{"user_id":"u1"}`)},
	}

	resp, err := model.Collect(context.Background(), client, req)
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}

	if gotHeaders.Get("x-api-key") != "sk-test" || gotHeaders.Get("anthropic-version") != DefaultAPIVersion {
		t.Fatalf("unexpected auth/version headers: %+v", gotHeaders)
	}
	if gotHeaders.Get("anthropic-beta") != "interleaved-thinking" {
		t.Fatalf("missing extra header: %+v", gotHeaders)
	}

	sysSlice, ok := gotBody["system"].([]any)
	if !ok || len(sysSlice) != 1 {
		t.Fatalf("unexpected system payload: %+v", gotBody["system"])
	}
	sysObj := sysSlice[0].(map[string]any)
	if sysObj["cache_control"] == nil {
		t.Fatalf("expected cache_control on system block: %+v", sysObj)
	}
	if _, ok := gotBody["metadata"]; !ok {
		t.Fatalf("expected ExtraBody metadata in payload")
	}

	rawMsgs := gotBody["messages"].([]any)
	firstContent := rawMsgs[0].(map[string]any)["content"].([]any)
	if len(firstContent) != 2 {
		t.Fatalf("expected foreign ThinkingPart stripped, got %d blocks: %+v", len(firstContent), firstContent)
	}
	if firstContent[1].(map[string]any)["cache_control"] == nil {
		t.Fatalf("expected message breakpoint cache_control on last block: %+v", firstContent[1])
	}
	userContent := rawMsgs[1].(map[string]any)["content"].([]any)
	imgBlock := userContent[1].(map[string]any)
	src := imgBlock["source"].(map[string]any)
	if src["data"] != base64.StdEncoding.EncodeToString(img) {
		t.Fatalf("unexpected image base64: %+v", src)
	}

	if resp.StopReason != model.StopToolUse {
		t.Fatalf("expected StopToolUse, got %s", resp.StopReason)
	}
	if len(resp.ToolCalls) != 1 || string(resp.ToolCalls[0].Input) != `{"path":"go.mod"}` {
		t.Fatalf("unexpected tool calls: %+v", resp.ToolCalls)
	}
	if resp.Usage.InputTokens != 120 || resp.Usage.CacheReadTokens != 400 ||
		resp.Usage.CacheWrite5mTokens != 80 || resp.Usage.CacheWrite1hTokens != 20 ||
		resp.Usage.OutputTokens != 42 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
	if resp.Message.Parts[0].Kind != model.PartThinking || resp.Message.Parts[0].Thinking.Signature != "sig-ant" {
		t.Fatalf("unexpected thinking part: %+v", resp.Message.Parts[0])
	}
	if resp.Message.Parts[1].Text != "Checking files" {
		t.Fatalf("unexpected text part: %+v", resp.Message.Parts[1])
	}
}

func TestRetriesNonRetryableAndStreamError(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"slow down"}}`)
			return
		}
		if n == 2 {
			w.WriteHeader(529)
			_, _ = io.WriteString(w, `{"error":{"type":"overloaded_error","message":"busy"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	client := New("sk-test", func(c *Config) {
		c.BaseURL = srv.URL
		c.MaxRetries = 2
		c.BaseBackoff = time.Millisecond
	})

	resp, err := model.Collect(context.Background(), client, &model.Request{Model: "claude-sonnet-4-5"})
	if err != nil {
		t.Fatalf("expected retry recovery, got err=%v", err)
	}
	if attempts.Load() != 3 || resp.Usage.OutputTokens != 3 {
		t.Fatalf("unexpected attempts=%d resp=%+v", attempts.Load(), resp)
	}

	// Non-retryable 400 fails on first attempt.
	var badAttempts atomic.Int32
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		badAttempts.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"bad prompt"}}`)
	}))
	defer badSrv.Close()

	badClient := New("sk-test", func(c *Config) {
		c.BaseURL = badSrv.URL
		c.MaxRetries = 3
		c.BaseBackoff = time.Millisecond
	})
	_, err = model.Collect(context.Background(), badClient, &model.Request{Model: "claude-sonnet-4-5"})
	if badAttempts.Load() != 1 || model.IsRetryable(err) {
		t.Fatalf("expected single non-retryable failure, attempts=%d err=%v", badAttempts.Load(), err)
	}

	// Mid-stream SSE error frame propagates as retryable *model.APIError.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"upstream stall\"}}\n\n")
	}))
	defer errSrv.Close()

	errClient := New("sk-test", func(c *Config) { c.BaseURL = errSrv.URL })
	_, err = model.Collect(context.Background(), errClient, &model.Request{Model: "claude-sonnet-4-5"})
	apiErr, ok := errors.AsType[*model.APIError](err)
	if !ok || apiErr.StatusCode != 529 || !model.IsRetryable(apiErr) {
		t.Fatalf("expected 529 overloaded APIError, got %v", err)
	}
}

func TestStreamIdleTimeoutAndEarlyBreak(t *testing.T) {
	unblock := make(chan struct{})
	defer close(unblock)

	idleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5}}}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer idleSrv.Close()

	idleClient := New("sk-test", func(c *Config) {
		c.BaseURL = idleSrv.URL
		c.StreamIdleTimeout = 30 * time.Millisecond
		c.MaxRetries = -1
	})

	_, err := model.Collect(context.Background(), idleClient, &model.Request{Model: "claude-sonnet-4-5"})
	apiErr, ok := errors.AsType[*model.APIError](err)
	if !ok || apiErr.Code != "stream_idle_timeout" {
		t.Fatalf("expected stream_idle_timeout APIError, got %v", err)
	}

	closedCh := make(chan struct{}, 1)
	breakSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for i := range 20 {
			_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"%d\"}}\n\n", i)
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				select {
				case closedCh <- struct{}{}:
				default:
				}
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}))
	defer breakSrv.Close()

	breakClient := New("sk-test", func(c *Config) { c.BaseURL = breakSrv.URL })
	for ev, err := range breakClient.Stream(context.Background(), &model.Request{Model: "claude-sonnet-4-5"}) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Kind == model.EventTextDelta {
			break
		}
	}

	select {
	case <-closedCh:
	case <-time.After(time.Second):
		t.Fatalf("server handler did not observe body close after early break")
	}
}

func TestLiveAnthropicSmoke(t *testing.T) {
	if os.Getenv("HARNESSKIT_LIVE_TEST") != "1" {
		t.Skip("set HARNESSKIT_LIVE_TEST=1 to run live Anthropic smoke test")
	}
	key := os.Getenv("ANTHROPIC_API_KEY")
	if key == "" {
		t.Skip("ANTHROPIC_API_KEY not set")
	}
	modelName := os.Getenv("ANTHROPIC_TEST_MODEL")
	if modelName == "" {
		modelName = "claude-3-5-haiku-latest"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client := New(key)
	resp, err := model.Collect(ctx, client, &model.Request{
		Model:     modelName,
		MaxTokens: new(32),
		Messages: []model.Message{{
			Role:  model.RoleUser,
			Parts: []model.Part{{Kind: model.PartText, Text: "Reply with the single word ok."}},
		}},
	})
	if err != nil {
		t.Fatalf("live Anthropic error: %v", err)
	}
	if !strings.Contains(strings.ToLower(resp.Message.Parts[0].Text), "ok") {
		t.Fatalf("unexpected live reply: %+v", resp.Message.Parts)
	}
}

func TestEmptyMessagesAndRoleSystemBreakpoint(t *testing.T) {
	client := New("sk-test")
	payload, err := client.buildPayload(&model.Request{
		Model: "claude-sonnet-4-5",
		Messages: []model.Message{{
			Role: model.RoleSystem,
			Parts: []model.Part{
				{Kind: model.PartText, Text: "sys"},
				{Kind: model.PartText, Text: ""},
			},
		}},
		Breakpoints: []int{0},
	})
	if err != nil {
		t.Fatalf("buildPayload failed: %v", err)
	}
	if !strings.Contains(string(payload), `"messages":[]`) {
		t.Fatalf("expected non-null empty messages array, got %s", payload)
	}
	var parsed map[string]any
	if err := json.Unmarshal(payload, &parsed); err != nil {
		t.Fatal(err)
	}
	sys := parsed["system"].([]any)
	if len(sys) != 1 || sys[0].(map[string]any)["cache_control"] == nil {
		t.Fatalf("expected cache_control on system block even with trailing empty part: %+v", sys)
	}
}
