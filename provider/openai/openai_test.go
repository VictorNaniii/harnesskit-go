package openai

import (
	"context"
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

func TestResponsesAPIWireAndStreaming(t *testing.T) {
	var (
		gotHeaders http.Header
		gotBody    map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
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
		frames := []string{
			"event: response.reasoning_summary_text.delta\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"thinking...\"}\n\n",
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Calling \"}\n\n",
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"tool.\"}\n\n",
			"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"grep\"}}\n\n",
			"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"delta\":\"{\\\"q\\\":\"}\n\n",
			"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"delta\":\"\\\"go\\\"}\"}\n\n",
			"event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"call_id\":\"call_1\",\"name\":\"grep\",\"arguments\":\"{\\\"q\\\":\\\"go\\\"}\"}\n\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":1000,\"input_tokens_details\":{\"cached_tokens\":800},\"output_tokens\":55,\"output_tokens_details\":{\"reasoning_tokens\":20}}}}\n\n",
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, f)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	client := New("sk-oa", func(c *Config) {
		c.BaseURL = srv.URL
		c.Organization = "org-1"
		c.PromptCacheKey = "cache-v1"
		c.ReasoningEffort = "medium"
		c.StrictTools = true
	})

	req := &model.Request{
		Model:  "gpt-5",
		System: []model.SystemPart{{Text: "Be concise."}},
		Tools: []model.ToolSpec{{
			Name:        "grep",
			Description: "Search",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`),
		}},
		Messages: []model.Message{
			{
				Role: model.RoleAssistant,
				Parts: []model.Part{
					{Kind: model.PartThinking, Thinking: &model.ThinkingPart{Provider: model.ProviderAnthropic, Text: "strip me", Signature: "sig"}},
					{Kind: model.PartToolUse, ToolCallID: "call_0", ToolName: "grep", ToolInput: json.RawMessage(`{"q":"init"}`)},
				},
			},
			{
				Role: model.RoleUser,
				Parts: []model.Part{
					{Kind: model.PartToolResult, ToolCallID: "call_0", Text: "hit"},
					{Kind: model.PartImage, MimeType: "image/png", Data: []byte{1, 2, 3}},
				},
			},
		},
		MaxTokens: new(512),
		ExtraBody: map[string]json.RawMessage{"store": json.RawMessage(`false`)},
	}

	resp, err := model.Collect(context.Background(), client, req)
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}

	if gotHeaders.Get("Authorization") != "Bearer sk-oa" || gotHeaders.Get("OpenAI-Organization") != "org-1" {
		t.Fatalf("unexpected headers: %+v", gotHeaders)
	}
	if gotBody["instructions"] != "Be concise." || gotBody["prompt_cache_key"] != "cache-v1" {
		t.Fatalf("unexpected body metadata: %+v", gotBody)
	}
	if _, ok := gotBody["store"]; !ok {
		t.Fatalf("expected ExtraBody store field")
	}

	inputItems := gotBody["input"].([]any)
	if len(inputItems) != 3 {
		t.Fatalf("expected [function_call, function_call_output, user image message], got %d: %+v", len(inputItems), inputItems)
	}
	if inputItems[0].(map[string]any)["type"] != "function_call" ||
		inputItems[1].(map[string]any)["type"] != "function_call_output" ||
		inputItems[2].(map[string]any)["type"] != "message" {
		t.Fatalf("unexpected input items: %+v", inputItems)
	}
	if gotBody["tools"].([]any)[0].(map[string]any)["strict"] != true {
		t.Fatalf("expected strict:true on Responses tool")
	}

	if resp.StopReason != model.StopToolUse || len(resp.ToolCalls) != 1 || string(resp.ToolCalls[0].Input) != `{"q":"go"}` {
		t.Fatalf("unexpected tool calls/stop reason: %+v", resp)
	}
	if resp.Usage.InputTokens != 200 || resp.Usage.CacheReadTokens != 800 || resp.Usage.TotalInputTokens() != 1000 ||
		resp.Usage.OutputTokens != 35 || resp.Usage.ReasoningTokens != 20 {
		t.Fatalf("unexpected usage (double-count check failed): %+v", resp.Usage)
	}
}

func TestChatCompletionsWireAndStreaming(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)

		w.Header().Set("Content-Type", "text/event-stream")
		frames := []string{
			"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"plan\",\"content\":\"Hi \"}}]}\n\n",
			"data: {\"choices\":[{\"delta\":{\"content\":\"there\",\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"a\",\"arguments\":\"{\\\"x\\\":\"}}]}}]}\n\n",
			"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"1}\"}},{\"index\":1,\"id\":\"c2\",\"type\":\"function\",\"function\":{\"name\":\"b\",\"arguments\":\"{}\"}}]}}]}\n\n",
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n",
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":500,\"completion_tokens\":30,\"prompt_tokens_details\":{\"cached_tokens\":300},\"completion_tokens_details\":{\"reasoning_tokens\":10}}}\n\n",
			"data: [DONE]\n\n",
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, f)
		}
	}))
	defer srv.Close()

	client := New("sk-oa", func(c *Config) {
		c.BaseURL = srv.URL
		c.WireAPI = APIChatCompletions
	})

	resp, err := model.Collect(context.Background(), client, &model.Request{
		Model:  "gpt-4.1",
		System: []model.SystemPart{{Text: "System rule"}},
		Tools:  []model.ToolSpec{{Name: "a", Description: "A"}, {Name: "b", Description: "B"}},
		Messages: []model.Message{
			{Role: model.RoleUser, Parts: []model.Part{{Kind: model.PartText, Text: "go"}}},
		},
	})
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}

	if gotBody["stream_options"].(map[string]any)["include_usage"] != true {
		t.Fatalf("expected stream_options.include_usage=true: %+v", gotBody["stream_options"])
	}
	if len(resp.ToolCalls) != 2 || resp.ToolCalls[0].ID != "c1" || string(resp.ToolCalls[0].Input) != `{"x":1}` || resp.ToolCalls[1].ID != "c2" {
		t.Fatalf("unexpected multi-tool assembly: %+v", resp.ToolCalls)
	}
	if resp.Usage.InputTokens != 200 || resp.Usage.CacheReadTokens != 300 || resp.Usage.TotalInputTokens() != 500 ||
		resp.Usage.OutputTokens != 20 || resp.Usage.ReasoningTokens != 10 {
		t.Fatalf("unexpected chat usage: %+v", resp.Usage)
	}
	if resp.StopReason != model.StopToolUse {
		t.Fatalf("expected StopToolUse, got %s", resp.StopReason)
	}
}

func TestRetriesIdleTimeoutAndEarlyBreak(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"type":"rate_limit","code":"rate_limit_exceeded","message":"busy"}}`)
			return
		}
		if n == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"type":"server_error","message":"unavailable"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"recovered\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
	}))
	defer srv.Close()

	client := New("sk-oa", func(c *Config) {
		c.BaseURL = srv.URL
		c.MaxRetries = 2
		c.BaseBackoff = time.Millisecond
	})
	resp, err := model.Collect(context.Background(), client, &model.Request{Model: "gpt-5"})
	if err != nil || attempts.Load() != 3 || resp.Message.Parts[0].Text != "recovered" {
		t.Fatalf("unexpected retry outcome: attempts=%d resp=%+v err=%v", attempts.Load(), resp, err)
	}

	// Non-retryable 401 does not retry.
	var authAttempts atomic.Int32
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		authAttempts.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":"invalid_api_key","message":"bad key"}}`)
	}))
	defer authSrv.Close()

	authClient := New("bad", func(c *Config) {
		c.BaseURL = authSrv.URL
		c.MaxRetries = 3
		c.BaseBackoff = time.Millisecond
	})
	_, err = model.Collect(context.Background(), authClient, &model.Request{Model: "gpt-5"})
	if authAttempts.Load() != 1 || model.IsRetryable(err) {
		t.Fatalf("expected immediate 401 failure, attempts=%d err=%v", authAttempts.Load(), err)
	}

	// Idle stream timeout watchdog.
	unblock := make(chan struct{})
	defer close(unblock)
	idleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer idleSrv.Close()

	idleClient := New("sk-oa", func(c *Config) {
		c.BaseURL = idleSrv.URL
		c.StreamIdleTimeout = 30 * time.Millisecond
		c.MaxRetries = -1
	})
	_, err = model.Collect(context.Background(), idleClient, &model.Request{Model: "gpt-5"})
	apiErr, ok := errors.AsType[*model.APIError](err)
	if !ok || apiErr.Code != "stream_idle_timeout" {
		t.Fatalf("expected stream_idle_timeout APIError, got %v", err)
	}

	// Early consumer break closes response stream cleanly.
	closedCh := make(chan struct{}, 1)
	breakSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for i := range 20 {
			_, _ = fmt.Fprintf(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"%d\"}\n\n", i)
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

	breakClient := New("sk-oa", func(c *Config) { c.BaseURL = breakSrv.URL })
	for ev, err := range breakClient.Stream(context.Background(), &model.Request{Model: "gpt-5"}) {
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

func TestLiveOpenAISmoke(t *testing.T) {
	if os.Getenv("HARNESSKIT_LIVE_TEST") != "1" {
		t.Skip("set HARNESSKIT_LIVE_TEST=1 to run live OpenAI smoke test")
	}
	key := os.Getenv("OPENAI_API_KEY")
	if key == "" {
		t.Skip("OPENAI_API_KEY not set")
	}
	modelName := os.Getenv("OPENAI_TEST_MODEL")
	if modelName == "" {
		modelName = "gpt-4.1-mini"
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
		t.Fatalf("live OpenAI error: %v", err)
	}
	if !strings.Contains(strings.ToLower(resp.Message.Parts[0].Text), "ok") {
		t.Fatalf("unexpected live reply: %+v", resp.Message.Parts)
	}
}

func TestEmptyInputAndStreamErrorRetryability(t *testing.T) {
	cResp := New("sk-oa")
	respPayload, err := cResp.buildResponsesPayload(&model.Request{Model: "gpt-5"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(respPayload), `"input":[]`) {
		t.Fatalf("expected non-null empty input array, got %s", respPayload)
	}

	cChat := New("sk-oa", func(c *Config) { c.WireAPI = APIChatCompletions })
	chatPayload, err := cChat.buildChatPayload(&model.Request{Model: "gpt-4.1"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(chatPayload), `"messages":[]`) {
		t.Fatalf("expected non-null empty messages array, got %s", chatPayload)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if r.Header.Get("X-Case") == "rate" {
			_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"quota hit\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"invalid_request_error\",\"message\":\"bad param\"}}\n\n")
	}))
	defer srv.Close()

	client := New("sk-oa", func(c *Config) {
		c.BaseURL = srv.URL
		c.MaxRetries = -1
	})

	_, err = model.Collect(context.Background(), client, &model.Request{Model: "gpt-5"})
	apiErr, ok := errors.AsType[*model.APIError](err)
	if !ok || apiErr.StatusCode != 400 || model.IsRetryable(err) {
		t.Fatalf("expected non-retryable 400 stream error, got %v", err)
	}

	_, err = model.Collect(context.Background(), client, &model.Request{
		Model:        "gpt-5",
		ExtraHeaders: map[string]string{"X-Case": "rate"},
	})
	apiErr, ok = errors.AsType[*model.APIError](err)
	if !ok || apiErr.StatusCode != 429 || !model.IsRetryable(err) {
		t.Fatalf("expected retryable 429 stream error, got %v", err)
	}
}
