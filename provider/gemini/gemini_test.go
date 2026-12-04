package gemini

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

func TestGeminiWireEncodingAndSSECollection(t *testing.T) {
	var (
		gotPath    string
		gotRawQ    string
		gotHeaders http.Header
		gotBody    map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotRawQ = r.URL.RawQuery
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
			"data: {\"candidates\":[{\"content\":{\"parts\":[{\"thought\":true,\"text\":\"reasoning...\",\"thoughtSignature\":\"sig-gem-out\"}]}}]}\n\n",
			"data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Checking repo \"}]}}]}\n\n",
			"data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"read_file\",\"args\":{\"path\":\"go.mod\"}}}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":1000,\"cachedContentTokenCount\":700,\"candidatesTokenCount\":35,\"thoughtsTokenCount\":15}}\n\n",
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, f)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	client := New("gem-secret", func(c *Config) {
		c.BaseURL = srv.URL
		c.CachedContent = "cachedContents/abc"
		c.ThinkingBudget = 512
	})

	img := []byte{0x89, 0x50, 0x4e, 0x47}
	req := &model.Request{
		Model:  "gemini-2.5-pro",
		System: []model.SystemPart{{Text: "Sys rule"}},
		Tools: []model.ToolSpec{{
			Name:        "read_file",
			Description: "Read file",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		}},
		Messages: []model.Message{
			{
				Role: model.RoleAssistant,
				Parts: []model.Part{
					{Kind: model.PartThinking, Thinking: &model.ThinkingPart{Provider: model.ProviderAnthropic, Text: "strip foreign", Signature: "sig-ant"}},
					{Kind: model.PartThinking, Thinking: &model.ThinkingPart{Provider: model.ProviderGemini, Text: "kept thought", Signature: "sig-gem"}},
					{Kind: model.PartToolUse, ToolCallID: "call_0", ToolName: "read_file", ToolInput: json.RawMessage(`{"path":"README.md"}`)},
				},
			},
			{
				Role: model.RoleUser,
				Parts: []model.Part{
					{Kind: model.PartToolResult, ToolCallID: "call_0", Text: "permission denied", IsError: true},
					{Kind: model.PartImage, MimeType: "image/png", Data: img},
				},
			},
		},
		Temperature: new(0.1),
		MaxTokens:   new(1024),
		ExtraBody:   map[string]json.RawMessage{"safetySettings": json.RawMessage(`[]`)},
	}

	resp, err := model.Collect(context.Background(), client, req)
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}

	if gotPath != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" || gotRawQ != "alt=sse" {
		t.Fatalf("unexpected endpoint path=%q query=%q", gotPath, gotRawQ)
	}
	if strings.Contains(gotRawQ, "gem-secret") || gotHeaders.Get("x-goog-api-key") != "gem-secret" {
		t.Fatalf("expected API key in x-goog-api-key header only, query=%q hdr=%q", gotRawQ, gotHeaders.Get("x-goog-api-key"))
	}
	if gotBody["cachedContent"] != "cachedContents/abc" {
		t.Fatalf("unexpected cachedContent: %v", gotBody["cachedContent"])
	}
	if _, ok := gotBody["safetySettings"]; !ok {
		t.Fatalf("expected ExtraBody safetySettings")
	}

	genCfg := gotBody["generationConfig"].(map[string]any)
	tc := genCfg["thinkingConfig"].(map[string]any)
	if tc["thinkingBudget"] != float64(512) || tc["includeThoughts"] != true {
		t.Fatalf("unexpected thinkingConfig: %+v", tc)
	}

	contents := gotBody["contents"].([]any)
	if len(contents) != 2 {
		t.Fatalf("expected 2 contents turns, got %d", len(contents))
	}
	modelParts := contents[0].(map[string]any)["parts"].([]any)
	if len(modelParts) != 2 {
		t.Fatalf("expected foreign thinking stripped, got %d parts: %+v", len(modelParts), modelParts)
	}
	if modelParts[0].(map[string]any)["thought"] != true || modelParts[0].(map[string]any)["thoughtSignature"] != "sig-gem" {
		t.Fatalf("unexpected Gemini thought part: %+v", modelParts[0])
	}

	userParts := contents[1].(map[string]any)["parts"].([]any)
	fr := userParts[0].(map[string]any)["functionResponse"].(map[string]any)
	if fr["name"] != "read_file" || fr["response"].(map[string]any)["error"] != "permission denied" {
		t.Fatalf("expected resolved functionResponse name & error object: %+v", fr)
	}
	inline := userParts[1].(map[string]any)["inlineData"].(map[string]any)
	if inline["data"] != base64.StdEncoding.EncodeToString(img) {
		t.Fatalf("unexpected inlineData base64: %+v", inline)
	}

	if resp.StopReason != model.StopToolUse || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "call_1" {
		t.Fatalf("expected StopToolUse and synthesized call_1 ID, got %+v", resp)
	}
	if resp.Usage.InputTokens != 300 || resp.Usage.CacheReadTokens != 700 || resp.Usage.TotalInputTokens() != 1000 ||
		resp.Usage.OutputTokens != 35 || resp.Usage.ReasoningTokens != 15 {
		t.Fatalf("unexpected non-double-counted Gemini usage: %+v", resp.Usage)
	}
	if resp.Message.Parts[0].Kind != model.PartThinking || resp.Message.Parts[0].Thinking.Signature != "sig-gem-out" {
		t.Fatalf("unexpected streamed thinking part: %+v", resp.Message.Parts[0])
	}

	// Empty messages marshal as [] not null.
	emptyPayload, err := client.buildPayload(&model.Request{Model: "gemini-2.5-flash"})
	if err != nil || !strings.Contains(string(emptyPayload), `"contents":[]`) {
		t.Fatalf("expected empty contents array [], got %s err=%v", emptyPayload, err)
	}
}

func TestGeminiRetriesStreamErrorIdleTimeoutAndEarlyBreak(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota"}}`)
			return
		}
		if n == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":503,"status":"UNAVAILABLE","message":"busy"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n")
	}))
	defer srv.Close()

	client := New("gem-secret", func(c *Config) {
		c.BaseURL = srv.URL
		c.MaxRetries = 2
		c.BaseBackoff = time.Millisecond
	})
	resp, err := model.Collect(context.Background(), client, &model.Request{Model: "gemini-2.5-flash"})
	if err != nil || attempts.Load() != 3 || resp.Message.Parts[0].Text != "ok" {
		t.Fatalf("expected retry recovery: attempts=%d resp=%+v err=%v", attempts.Load(), resp, err)
	}

	// Mid-stream error classification (INVALID_ARGUMENT non-retryable, RESOURCE_EXHAUSTED retryable).
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if r.Header.Get("X-Case") == "quota" {
			_, _ = io.WriteString(w, "data: {\"error\":{\"code\":0,\"status\":\"RESOURCE_EXHAUSTED\",\"message\":\"rate limit\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"error\":{\"code\":0,\"status\":\"INVALID_ARGUMENT\",\"message\":\"bad request\"}}\n\n")
	}))
	defer errSrv.Close()

	errClient := New("gem-secret", func(c *Config) { c.BaseURL = errSrv.URL; c.MaxRetries = -1 })
	_, err = model.Collect(context.Background(), errClient, &model.Request{Model: "gemini-2.5-flash"})
	apiErr, ok := errors.AsType[*model.APIError](err)
	if !ok || apiErr.StatusCode != 400 || model.IsRetryable(err) {
		t.Fatalf("expected non-retryable 400 error, got %v", err)
	}

	_, err = model.Collect(context.Background(), errClient, &model.Request{
		Model:        "gemini-2.5-flash",
		ExtraHeaders: map[string]string{"X-Case": "quota"},
	})
	apiErr, ok = errors.AsType[*model.APIError](err)
	if !ok || apiErr.StatusCode != 429 || !model.IsRetryable(err) {
		t.Fatalf("expected retryable 429 error, got %v", err)
	}

	// Idle read timeout watchdog.
	unblock := make(chan struct{})
	defer close(unblock)
	idleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"start\"}]}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer idleSrv.Close()

	idleClient := New("gem-secret", func(c *Config) {
		c.BaseURL = idleSrv.URL
		c.StreamIdleTimeout = 30 * time.Millisecond
		c.MaxRetries = -1
	})
	_, err = model.Collect(context.Background(), idleClient, &model.Request{Model: "gemini-2.5-flash"})
	apiErr, ok = errors.AsType[*model.APIError](err)
	if !ok || apiErr.Code != "stream_idle_timeout" {
		t.Fatalf("expected stream_idle_timeout APIError, got %v", err)
	}

	// Early consumer break closes response stream cleanly.
	closedCh := make(chan struct{}, 1)
	breakSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for i := range 20 {
			_, _ = fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"%d\"}]}}]}\n\n", i)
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

	breakClient := New("gem-secret", func(c *Config) { c.BaseURL = breakSrv.URL })
	for ev, err := range breakClient.Stream(context.Background(), &model.Request{Model: "gemini-2.5-flash"}) {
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

func TestLiveGeminiSmoke(t *testing.T) {
	if os.Getenv("HARNESSKIT_LIVE_TEST") != "1" {
		t.Skip("set HARNESSKIT_LIVE_TEST=1 to run live Gemini smoke test")
	}
	key := os.Getenv("GEMINI_API_KEY")
	if key == "" {
		t.Skip("GEMINI_API_KEY not set")
	}
	modelName := os.Getenv("GEMINI_TEST_MODEL")
	if modelName == "" {
		modelName = "gemini-2.5-flash"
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
		t.Fatalf("live Gemini error: %v", err)
	}
	if !strings.Contains(strings.ToLower(resp.Message.Parts[0].Text), "ok") {
		t.Fatalf("unexpected live reply: %+v", resp.Message.Parts)
	}
}

func TestThoughtSignatureFunctionCallAndNullArgs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		contents := body["contents"].([]any)
		parts := contents[0].(map[string]any)["parts"].([]any)
		if len(parts) != 1 {
			t.Fatalf("expected 1 merged functionCall part (no empty thought block), got %d: %+v", len(parts), parts)
		}
		fcPart := parts[0].(map[string]any)
		if fcPart["thoughtSignature"] != "sig-fc-only" || fcPart["functionCall"] == nil {
			t.Fatalf("expected thoughtSignature attached onto functionCall part, got %+v", fcPart)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"noop\",\"args\":null}}]},\"finishReason\":\"STOP\"}]}\n\n")
	}))
	defer srv.Close()

	client := New("gem-key", func(c *Config) { c.BaseURL = srv.URL })
	resp, err := model.Collect(context.Background(), client, &model.Request{
		Model: "gemini-2.5-pro",
		Messages: []model.Message{{
			Role: model.RoleAssistant,
			Parts: []model.Part{
				{Kind: model.PartThinking, Thinking: &model.ThinkingPart{Provider: model.ProviderGemini, Signature: "sig-fc-only"}},
				{Kind: model.PartToolUse, ToolCallID: "c1", ToolName: "noop"},
			},
		}},
	})
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}
	if len(resp.ToolCalls) != 1 || string(resp.ToolCalls[0].Input) != "{}" {
		t.Fatalf("expected null args normalized to {}, got %+v", resp.ToolCalls)
	}
}
