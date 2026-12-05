package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VictorNaniii/harnesskit-go/model"
)

// DefaultBaseURL is the production OpenAI API endpoint.
const DefaultBaseURL = "https://api.openai.com"

const (
	defaultHeaderTimeout = 30 * time.Second
	defaultIdleTimeout   = 60 * time.Second
	defaultMaxRetries    = 2
	defaultBaseBackoff   = 250 * time.Millisecond

	// maxRetryAfter bounds how long a server-provided Retry-After may park the
	// caller; longer delays abort retrying and surface the *model.APIError
	// (with RetryAfter set) so the caller can reschedule.
	maxRetryAfter = 60 * time.Second
	// maxRetryAfterSecs clamps parsed delta-seconds to avoid Duration overflow.
	maxRetryAfterSecs = 7 * 24 * 60 * 60
)

var (
	errConsumerStopped = errors.New("openai: stream consumer stopped")
	// errStreamDone stops SSE scanning once the terminal event was delivered.
	errStreamDone = errors.New("openai: stream done")
)

// WireAPI selects the OpenAI HTTP/SSE endpoint family.
type WireAPI uint8

const (
	// APIResponses uses POST /v1/responses (default).
	APIResponses WireAPI = iota
	// APIChatCompletions uses POST /v1/chat/completions.
	APIChatCompletions
)

// Config configures a Client for OpenAI streaming endpoints.
type Config struct {
	APIKey                string
	BaseURL               string
	Organization          string
	WireAPI               WireAPI
	HTTPClient            *http.Client
	ResponseHeaderTimeout time.Duration
	StreamIdleTimeout     time.Duration
	MaxRetries            int
	BaseBackoff           time.Duration
	MaxEventBytes         int
	PromptCacheKey        string
	ReasoningEffort       string
	StrictTools           bool
}

// Client streams completions from OpenAI Responses or Chat Completions.
type Client struct {
	cfg        Config
	httpClient *http.Client
	maxRetries int
}

// New constructs a Client authenticated with apiKey and optional Config mutators.
func New(apiKey string, opts ...func(*Config)) *Client {
	cfg := Config{APIKey: apiKey}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return NewWithConfig(cfg)
}

// NewWithConfig constructs a Client from cfg, filling unset defaults.
func NewWithConfig(cfg Config) *Client {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	if cfg.ResponseHeaderTimeout <= 0 {
		cfg.ResponseHeaderTimeout = defaultHeaderTimeout
	}
	if cfg.StreamIdleTimeout <= 0 {
		cfg.StreamIdleTimeout = defaultIdleTimeout
	}
	if cfg.BaseBackoff == 0 {
		cfg.BaseBackoff = defaultBaseBackoff
	}

	maxRetries := cfg.MaxRetries
	if maxRetries == 0 {
		maxRetries = defaultMaxRetries
	} else if maxRetries < 0 {
		maxRetries = 0
	}

	hc := cfg.HTTPClient
	if hc == nil {
		tr, ok := http.DefaultTransport.(*http.Transport)
		if ok {
			cloned := tr.Clone()
			cloned.ResponseHeaderTimeout = cfg.ResponseHeaderTimeout
			hc = &http.Client{Transport: cloned}
		} else {
			hc = &http.Client{
				Transport: &http.Transport{
					ResponseHeaderTimeout: cfg.ResponseHeaderTimeout,
				},
			}
		}
	}

	return &Client{
		cfg:        cfg,
		httpClient: hc,
		maxRetries: maxRetries,
	}
}

// Stream opens a streaming OpenAI request lazily inside the returned iter.Seq2
// iterator and closes HTTP response resources on completion or early break.
func (c *Client) Stream(ctx context.Context, req *model.Request) iter.Seq2[model.StreamEvent, error] {
	return func(yield func(model.StreamEvent, error) bool) {
		if req == nil || strings.TrimSpace(req.Model) == "" {
			yield(model.StreamEvent{}, errors.New("openai: request and model must be non-empty"))
			return
		}
		if ctx == nil {
			ctx = context.Background()
		}

		var (
			endpoint string
			payload  []byte
			err      error
		)
		if c.cfg.WireAPI == APIChatCompletions {
			endpoint = c.cfg.BaseURL + "/v1/chat/completions"
			payload, err = c.buildChatPayload(req)
		} else {
			endpoint = c.cfg.BaseURL + "/v1/responses"
			payload, err = c.buildResponsesPayload(req)
		}
		if err != nil {
			yield(model.StreamEvent{}, err)
			return
		}

		resp, err := c.openStreamWithRetry(ctx, endpoint, req, payload)
		if err != nil {
			yield(model.StreamEvent{}, err)
			return
		}

		body := newIdleReadCloser(resp.Body, c.cfg.StreamIdleTimeout)
		stopCancel := context.AfterFunc(ctx, func() {
			_ = body.Close()
		})
		defer stopCancel()
		defer func() { _ = body.Close() }()

		sse := model.NewSSEReader(body, model.SSEConfig{
			MaxEventBytes: c.cfg.MaxEventBytes,
		})
		defer func() { _ = sse.Close() }()

		if c.cfg.WireAPI == APIChatCompletions {
			err = c.consumeChatSSE(ctx, req.Model, sse, body, yield)
		} else {
			err = c.consumeResponsesSSE(ctx, req.Model, sse, body, yield)
		}
		if err != nil && !errors.Is(err, errConsumerStopped) {
			yield(model.StreamEvent{}, err)
		}
	}
}

func (c *Client) openStreamWithRetry(ctx context.Context, endpoint string, req *model.Request, payload []byte) (*http.Response, error) {
	var lastErr error

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}

		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Accept", "text/event-stream")
		if c.cfg.APIKey != "" {
			httpReq.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
		}
		if c.cfg.Organization != "" {
			httpReq.Header.Set("OpenAI-Organization", c.cfg.Organization)
		}
		for k, v := range req.ExtraHeaders {
			httpReq.Header.Set(k, v)
		}

		resp, err := c.httpClient.Do(httpReq)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			lastErr = &model.APIError{
				StatusCode: 503,
				Code:       "transport_error",
				Message:    err.Error(),
				Temporary:  true,
			}
		} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		} else {
			apiErr := parseHTTPError(resp)
			_ = resp.Body.Close()
			if !model.IsRetryable(apiErr) {
				return nil, apiErr
			}
			lastErr = apiErr
			if apiErr.RetryAfter > maxRetryAfter {
				return nil, apiErr
			}
		}

		if attempt >= c.maxRetries {
			break
		}
		delay := retryDelay(lastErr, c.cfg.BaseBackoff, attempt)
		if err := sleepContext(ctx, delay); err != nil {
			return nil, err
		}
	}

	return nil, lastErr
}

func (c *Client) buildResponsesPayload(req *model.Request) ([]byte, error) {
	body := map[string]any{
		"model":  req.Model,
		"stream": true,
	}
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		body["max_output_tokens"] = *req.MaxTokens
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}
	if c.cfg.PromptCacheKey != "" {
		body["prompt_cache_key"] = c.cfg.PromptCacheKey
	}
	if c.cfg.ReasoningEffort != "" {
		body["reasoning"] = map[string]any{"effort": c.cfg.ReasoningEffort}
	}

	var sysParts []string
	for _, sp := range req.System {
		if sp.Text != "" {
			sysParts = append(sysParts, sp.Text)
		}
	}

	items := make([]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		if m.Role == model.RoleSystem {
			for _, p := range m.Parts {
				if p.Kind == model.PartText && p.Text != "" {
					sysParts = append(sysParts, p.Text)
				}
			}
			continue
		}

		role := "user"
		textType := "input_text"
		if m.Role == model.RoleAssistant {
			role = "assistant"
			textType = "output_text"
		}

		var content []map[string]any
		flushContent := func() {
			if len(content) == 0 {
				return
			}
			items = append(items, map[string]any{
				"type":    "message",
				"role":    role,
				"content": content,
			})
			content = nil
		}

		for _, p := range m.Parts {
			switch p.Kind {
			case model.PartText:
				if p.Text != "" {
					content = append(content, map[string]any{
						"type": textType,
						"text": p.Text,
					})
				}
			case model.PartImage:
				content = append(content, map[string]any{
					"type":      "input_image",
					"image_url": imageDataURI(p.MimeType, p.Data),
				})
			case model.PartThinking:
				// Strip stateless thinking items; Responses reasoning requires opaque item IDs.
			case model.PartToolUse:
				flushContent()
				args := strings.TrimSpace(string(p.ToolInput))
				if args == "" {
					args = "{}"
				}
				items = append(items, map[string]any{
					"type":      "function_call",
					"call_id":   p.ToolCallID,
					"name":      p.ToolName,
					"arguments": args,
				})
			case model.PartToolResult:
				flushContent()
				items = append(items, map[string]any{
					"type":    "function_call_output",
					"call_id": p.ToolCallID,
					"output":  p.Text,
				})
			}
		}
		flushContent()
	}

	if len(sysParts) > 0 {
		body["instructions"] = strings.Join(sysParts, "\n\n")
	}
	body["input"] = items

	if len(req.Tools) > 0 {
		tools := make([]map[string]any, len(req.Tools))
		for i, t := range req.Tools {
			schema := nonEmptySchema(t.Parameters)
			fn := map[string]any{
				"type":        "function",
				"name":        t.Name,
				"description": t.Description,
				"parameters":  json.RawMessage(schema),
			}
			if c.cfg.StrictTools {
				fn["strict"] = true
			}
			tools[i] = fn
		}
		body["tools"] = tools
	}

	for k, v := range req.ExtraBody {
		if len(v) > 0 {
			body[k] = json.RawMessage(v)
		}
	}
	return json.Marshal(body)
}

func (c *Client) buildChatPayload(req *model.Request) ([]byte, error) {
	body := map[string]any{
		"model":          req.Model,
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	}
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		body["max_completion_tokens"] = *req.MaxTokens
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}

	msgs := make([]map[string]any, 0, len(req.Messages))
	for _, sp := range req.System {
		if sp.Text != "" {
			msgs = append(msgs, map[string]any{
				"role":    "system",
				"content": sp.Text,
			})
		}
	}

	for _, m := range req.Messages {
		switch m.Role {
		case model.RoleSystem:
			var parts []string
			for _, p := range m.Parts {
				if p.Kind == model.PartText && p.Text != "" {
					parts = append(parts, p.Text)
				}
			}
			if len(parts) > 0 {
				msgs = append(msgs, map[string]any{
					"role":    "system",
					"content": strings.Join(parts, "\n\n"),
				})
			}

		case model.RoleAssistant:
			var textBuf strings.Builder
			var toolCalls []map[string]any
			for _, p := range m.Parts {
				switch p.Kind {
				case model.PartText:
					textBuf.WriteString(p.Text)
				case model.PartToolUse:
					args := strings.TrimSpace(string(p.ToolInput))
					if args == "" {
						args = "{}"
					}
					toolCalls = append(toolCalls, map[string]any{
						"id":   p.ToolCallID,
						"type": "function",
						"function": map[string]any{
							"name":      p.ToolName,
							"arguments": args,
						},
					})
				}
			}
			if textBuf.Len() > 0 || len(toolCalls) > 0 {
				msg := map[string]any{"role": "assistant"}
				if textBuf.Len() > 0 {
					msg["content"] = textBuf.String()
				}
				if len(toolCalls) > 0 {
					msg["tool_calls"] = toolCalls
				}
				msgs = append(msgs, msg)
			}

		default:
			var userContent []map[string]any
			flushUser := func() {
				if len(userContent) == 0 {
					return
				}
				if len(userContent) == 1 && userContent[0]["type"] == "text" {
					msgs = append(msgs, map[string]any{
						"role":    "user",
						"content": userContent[0]["text"],
					})
				} else {
					msgs = append(msgs, map[string]any{
						"role":    "user",
						"content": userContent,
					})
				}
				userContent = nil
			}
			for _, p := range m.Parts {
				switch p.Kind {
				case model.PartText:
					if p.Text != "" {
						userContent = append(userContent, map[string]any{
							"type": "text",
							"text": p.Text,
						})
					}
				case model.PartImage:
					userContent = append(userContent, map[string]any{
						"type": "image_url",
						"image_url": map[string]any{
							"url": imageDataURI(p.MimeType, p.Data),
						},
					})
				case model.PartToolResult:
					flushUser()
					msgs = append(msgs, map[string]any{
						"role":         "tool",
						"tool_call_id": p.ToolCallID,
						"content":      p.Text,
					})
				}
			}
			flushUser()
		}
	}

	body["messages"] = msgs

	if len(req.Tools) > 0 {
		tools := make([]map[string]any, len(req.Tools))
		for i, t := range req.Tools {
			schema := nonEmptySchema(t.Parameters)
			fn := map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  json.RawMessage(schema),
			}
			if c.cfg.StrictTools {
				fn["strict"] = true
			}
			tools[i] = map[string]any{
				"type":     "function",
				"function": fn,
			}
		}
		body["tools"] = tools
	}

	for k, v := range req.ExtraBody {
		if len(v) > 0 {
			body[k] = json.RawMessage(v)
		}
	}
	return json.Marshal(body)
}

func (c *Client) consumeResponsesSSE(
	ctx context.Context,
	reqModel string,
	sse *model.SSEReader,
	body *idleReadCloser,
	yield func(model.StreamEvent, error) bool,
) error {
	var (
		itemToCallID = make(map[string]string)
		callNames    = make(map[string]string)
		sawToolCall  bool
		usage        model.Usage
		stopReason   model.StopReason
	)

	emit := func(ev model.StreamEvent) error {
		if !yield(ev, nil) {
			return errConsumerStopped
		}
		return nil
	}

	err := sse.Scan(func(ev model.SSEEventView) error {
		trimmed := bytes.TrimSpace(ev.Data)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
			return nil
		}

		var frame responsesFrame
		if err := json.Unmarshal(trimmed, &frame); err != nil {
			return fmt.Errorf("openai: decode responses SSE %q: %w", ev.Type, err)
		}

		eventType := frame.Type
		if eventType == "" {
			eventType = ev.Type
		}

		switch eventType {
		case "response.output_text.delta":
			if frame.Delta != "" {
				return emit(model.StreamEvent{Kind: model.EventTextDelta, Text: frame.Delta})
			}

		case "response.reasoning_summary_text.delta":
			if frame.Delta != "" {
				return emit(model.StreamEvent{
					Kind: model.EventThinkingDelta,
					Thinking: &model.ThinkingPart{
						Provider: model.ProviderOpenAI,
						Model:    reqModel,
						Text:     frame.Delta,
					},
				})
			}

		case "response.output_item.added":
			if frame.Item != nil && frame.Item.Type == "function_call" {
				callID := frame.Item.CallID
				if callID == "" {
					callID = frame.Item.ID
				}
				if frame.Item.ID != "" {
					itemToCallID[frame.Item.ID] = callID
				}
				callNames[callID] = frame.Item.Name
				sawToolCall = true
				return emit(model.StreamEvent{
					Kind:       model.EventToolCallStart,
					ToolCallID: callID,
					ToolName:   frame.Item.Name,
				})
			}

		case "response.function_call_arguments.delta":
			callID := frame.CallID
			if callID == "" {
				callID = itemToCallID[frame.ItemID]
			}
			return emit(model.StreamEvent{
				Kind:       model.EventToolCallDelta,
				ToolCallID: callID,
				ToolName:   callNames[callID],
				ArgsDelta:  frame.Delta,
			})

		case "response.function_call_arguments.done":
			callID := frame.CallID
			if callID == "" {
				callID = itemToCallID[frame.ItemID]
			}
			name := frame.Name
			if name == "" {
				name = callNames[callID]
			}
			sawToolCall = true
			evDone := model.StreamEvent{
				Kind:       model.EventToolCallDone,
				ToolCallID: callID,
				ToolName:   name,
			}
			if frame.Arguments != "" {
				evDone.ToolCall = &model.ToolCall{
					ID:    callID,
					Name:  name,
					Input: json.RawMessage(frame.Arguments),
				}
			}
			return emit(evDone)

		case "response.completed", "response.incomplete":
			if frame.Response != nil && frame.Response.Usage != nil {
				u := frame.Response.Usage
				cached := 0
				if u.InputTokensDetails != nil {
					cached = u.InputTokensDetails.CachedTokens
				}
				reasonTok := 0
				if u.OutputTokensDetails != nil {
					reasonTok = u.OutputTokensDetails.ReasoningTokens
				}
				// output_tokens includes reasoning_tokens; keep them disjoint.
				usage = model.Usage{
					InputTokens:     max(0, u.InputTokens-cached),
					CacheReadTokens: cached,
					OutputTokens:    max(0, u.OutputTokens-reasonTok),
					ReasoningTokens: reasonTok,
				}
			}
			if eventType == "response.incomplete" {
				reason := ""
				if frame.Response != nil && frame.Response.IncompleteDetails != nil {
					reason = frame.Response.IncompleteDetails.Reason
				}
				switch reason {
				case "max_output_tokens":
					stopReason = model.StopMaxTokens
				case "content_filter":
					stopReason = model.StopRefusal
				default:
					stopReason = model.StopEndTurn
				}
			} else if sawToolCall {
				stopReason = model.StopToolUse
			} else {
				stopReason = model.StopEndTurn
			}
			u := usage
			if err := emit(model.StreamEvent{
				Kind:       model.EventDone,
				Usage:      &u,
				StopReason: stopReason,
			}); err != nil {
				return err
			}
			return errStreamDone

		case "response.failed":
			if frame.Response != nil && frame.Response.Error != nil {
				return apiErrorFromStream(frame.Response.Error)
			}
			return &model.APIError{StatusCode: 500, Code: "response_failed", Message: "openai response failed", Temporary: true}

		case "error":
			if frame.Error != nil {
				return apiErrorFromStream(frame.Error)
			}
			return &model.APIError{StatusCode: 500, Code: "stream_error", Message: frame.Message, Temporary: true}
		}

		return nil
	})
	if errors.Is(err, errStreamDone) {
		return nil
	}
	if err != nil {
		return mapStreamErr(ctx, body, err)
	}
	return errTruncated("openai responses stream ended before response.completed")
}

func errTruncated(msg string) error {
	return &model.APIError{
		StatusCode: 502,
		Code:       "stream_truncated",
		Message:    msg,
		Temporary:  true,
	}
}

func (c *Client) consumeChatSSE(
	ctx context.Context,
	reqModel string,
	sse *model.SSEReader,
	body *idleReadCloser,
	yield func(model.StreamEvent, error) bool,
) error {
	type chatToolState struct {
		id   string
		name string
		done bool
	}

	var (
		idxTools    = make(map[int]*chatToolState)
		doneEmitted bool
		usage       model.Usage
		stopReason  model.StopReason
	)

	emit := func(ev model.StreamEvent) error {
		if !yield(ev, nil) {
			return errConsumerStopped
		}
		return nil
	}

	flushTools := func() error {
		if len(idxTools) == 0 {
			return nil
		}
		keys := make([]int, 0, len(idxTools))
		for k := range idxTools {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		for _, k := range keys {
			st := idxTools[k]
			if !st.done {
				st.done = true
				if err := emit(model.StreamEvent{
					Kind:       model.EventToolCallDone,
					ToolCallID: st.id,
					ToolName:   st.name,
				}); err != nil {
					return err
				}
			}
		}
		return nil
	}

	err := sse.Scan(func(ev model.SSEEventView) error {
		trimmed := bytes.TrimSpace(ev.Data)
		if len(trimmed) == 0 {
			return nil
		}
		if bytes.Equal(trimmed, []byte("[DONE]")) {
			if err := flushTools(); err != nil {
				return err
			}
			doneEmitted = true
			u := usage
			if err := emit(model.StreamEvent{
				Kind:       model.EventDone,
				Usage:      &u,
				StopReason: stopReason,
			}); err != nil {
				return err
			}
			return errStreamDone
		}

		var chunk chatChunk
		if err := json.Unmarshal(trimmed, &chunk); err != nil {
			return fmt.Errorf("openai: decode chat SSE chunk: %w", err)
		}
		if chunk.Error != nil {
			return apiErrorFromStream(chunk.Error)
		}
		if chunk.Usage != nil {
			cached := 0
			if chunk.Usage.PromptTokensDetails != nil {
				cached = chunk.Usage.PromptTokensDetails.CachedTokens
			}
			reasonTok := 0
			if chunk.Usage.CompletionTokensDetails != nil {
				reasonTok = chunk.Usage.CompletionTokensDetails.ReasoningTokens
			}
			// completion_tokens includes reasoning_tokens; keep them disjoint.
			usage = model.Usage{
				InputTokens:     max(0, chunk.Usage.PromptTokens-cached),
				CacheReadTokens: cached,
				OutputTokens:    max(0, chunk.Usage.CompletionTokens-reasonTok),
				ReasoningTokens: reasonTok,
			}
		}
		if len(chunk.Choices) == 0 {
			return nil
		}

		ch := chunk.Choices[0]
		if ch.Delta.ReasoningContent != "" {
			if err := emit(model.StreamEvent{
				Kind: model.EventThinkingDelta,
				Thinking: &model.ThinkingPart{
					Provider: model.ProviderOpenAI,
					Model:    reqModel,
					Text:     ch.Delta.ReasoningContent,
				},
			}); err != nil {
				return err
			}
		}
		if ch.Delta.Content != "" {
			if err := emit(model.StreamEvent{
				Kind: model.EventTextDelta,
				Text: ch.Delta.Content,
			}); err != nil {
				return err
			}
		}
		for _, tc := range ch.Delta.ToolCalls {
			st, exists := idxTools[tc.Index]
			if !exists {
				st = &chatToolState{
					id:   tc.ID,
					name: tc.Function.Name,
				}
				idxTools[tc.Index] = st
				if err := emit(model.StreamEvent{
					Kind:       model.EventToolCallStart,
					ToolCallID: st.id,
					ToolName:   st.name,
				}); err != nil {
					return err
				}
			} else {
				if tc.ID != "" && st.id == "" {
					st.id = tc.ID
				}
				if tc.Function.Name != "" && st.name == "" {
					st.name = tc.Function.Name
				}
			}
			if tc.Function.Arguments != "" {
				if err := emit(model.StreamEvent{
					Kind:       model.EventToolCallDelta,
					ToolCallID: st.id,
					ToolName:   st.name,
					ArgsDelta:  tc.Function.Arguments,
				}); err != nil {
					return err
				}
			}
		}
		if ch.FinishReason != "" {
			switch ch.FinishReason {
			case "stop":
				stopReason = model.StopEndTurn
			case "tool_calls":
				stopReason = model.StopToolUse
			case "length":
				stopReason = model.StopMaxTokens
			case "content_filter":
				stopReason = model.StopRefusal
			default:
				stopReason = model.StopReason(ch.FinishReason)
			}
		}
		return nil
	})
	if errors.Is(err, errStreamDone) {
		return nil
	}
	if err != nil {
		return mapStreamErr(ctx, body, err)
	}

	if !doneEmitted && stopReason == "" {
		return errTruncated("openai chat stream ended before finish_reason or [DONE]")
	}
	if !doneEmitted {
		if err := flushTools(); err != nil {
			if errors.Is(err, errConsumerStopped) {
				return errConsumerStopped
			}
			return err
		}
		u := usage
		if !yield(model.StreamEvent{
			Kind:       model.EventDone,
			Usage:      &u,
			StopReason: stopReason,
		}, nil) {
			return nil
		}
	}
	return nil
}

func mapStreamErr(ctx context.Context, body *idleReadCloser, err error) error {
	if errors.Is(err, errConsumerStopped) {
		return errConsumerStopped
	}
	if body.timedOut.Load() {
		return &model.APIError{
			StatusCode: 504,
			Code:       "stream_idle_timeout",
			Message:    "openai stream exceeded idle read timeout",
			Temporary:  true,
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

func apiErrorFromStream(info *responsesErrorInfo) *model.APIError {
	if info == nil {
		return &model.APIError{StatusCode: 500, Code: "stream_error", Message: "openai stream error", Temporary: true}
	}
	switch info.Code {
	case "rate_limit_exceeded":
		return &model.APIError{StatusCode: 429, Code: info.Code, Message: info.Message, Temporary: true}
	case "server_error":
		return &model.APIError{StatusCode: 500, Code: info.Code, Message: info.Message, Temporary: true}
	case "overloaded":
		return &model.APIError{StatusCode: 503, Code: info.Code, Message: info.Message, Temporary: true}
	default:
		return &model.APIError{StatusCode: 400, Code: info.Code, Message: info.Message, Temporary: false}
	}
}

func nonEmptySchema(raw json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return raw
}

func imageDataURI(mime string, data []byte) string {
	if mime == "" {
		mime = "image/png"
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}

func parseHTTPError(resp *http.Response) *model.APIError {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))

	var parsed struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &parsed); err == nil && (parsed.Error.Code != "" || parsed.Error.Type != "" || parsed.Error.Message != "") {
		code := parsed.Error.Code
		if code == "" {
			code = parsed.Error.Type
		}
		return &model.APIError{
			StatusCode: resp.StatusCode,
			Code:       code,
			Message:    parsed.Error.Message,
			RetryAfter: retryAfter,
			Temporary:  resp.StatusCode == 429 || resp.StatusCode >= 500,
		}
	}

	msg := strings.TrimSpace(string(raw))
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return &model.APIError{
		StatusCode: resp.StatusCode,
		Message:    msg,
		RetryAfter: retryAfter,
		Temporary:  resp.StatusCode == 429 || resp.StatusCode >= 500,
	}
}

func parseRetryAfter(h string) time.Duration {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0
	}
	if secs, err := strconv.Atoi(h); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(min(secs, maxRetryAfterSecs)) * time.Second
	}
	if t, err := http.ParseTime(h); err == nil {
		d := time.Until(t)
		if d > 0 {
			return d
		}
	}
	return 0
}

func retryDelay(err error, base time.Duration, attempt int) time.Duration {
	var serverDelay time.Duration
	if apiErr, ok := errors.AsType[*model.APIError](err); ok && apiErr.RetryAfter > 0 {
		serverDelay = apiErr.RetryAfter
	}
	if base <= 0 {
		return serverDelay
	}
	d := base << min(attempt, 6)
	if serverDelay > d {
		return serverDelay
	}
	return d
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// idleReadCloser closes rc when a single Read blocks for longer than timeout.
// The watchdog is armed only while a Read is in flight, so time the consumer
// spends between pulling events never counts as network idleness.
type idleReadCloser struct {
	rc       io.ReadCloser
	timeout  time.Duration
	mu       sync.Mutex
	timer    *time.Timer
	closed   bool
	timedOut atomic.Bool
}

func newIdleReadCloser(rc io.ReadCloser, timeout time.Duration) *idleReadCloser {
	irc := &idleReadCloser{
		rc:      rc,
		timeout: timeout,
	}
	if timeout > 0 {
		irc.timer = time.AfterFunc(timeout, irc.onTimeout)
		irc.timer.Stop()
	}
	return irc
}

func (irc *idleReadCloser) onTimeout() {
	irc.mu.Lock()
	if irc.closed {
		irc.mu.Unlock()
		return
	}
	irc.closed = true
	irc.timedOut.Store(true)
	irc.mu.Unlock()
	_ = irc.rc.Close()
}

func (irc *idleReadCloser) Read(p []byte) (int, error) {
	if irc.timer != nil {
		irc.mu.Lock()
		if !irc.closed {
			irc.timer.Reset(irc.timeout)
		}
		irc.mu.Unlock()
		defer func() {
			irc.mu.Lock()
			irc.timer.Stop()
			irc.mu.Unlock()
		}()
	}
	return irc.rc.Read(p)
}

func (irc *idleReadCloser) Close() error {
	irc.mu.Lock()
	if irc.timer != nil {
		irc.timer.Stop()
	}
	if irc.closed {
		irc.mu.Unlock()
		return nil
	}
	irc.closed = true
	irc.mu.Unlock()
	return irc.rc.Close()
}

type responsesFrame struct {
	Type      string              `json:"type"`
	Delta     string              `json:"delta"`
	ItemID    string              `json:"item_id"`
	CallID    string              `json:"call_id"`
	Name      string              `json:"name"`
	Arguments string              `json:"arguments"`
	Message   string              `json:"message"`
	Item      *responsesItem      `json:"item"`
	Response  *responsesEnvelope  `json:"response"`
	Error     *responsesErrorInfo `json:"error"`
}

type responsesItem struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Name   string `json:"name"`
}

type responsesEnvelope struct {
	Status            string              `json:"status"`
	Usage             *responsesUsage     `json:"usage"`
	Error             *responsesErrorInfo `json:"error"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
}

type responsesUsage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	InputTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

type responsesErrorInfo struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type chatChunk struct {
	Choices []chatChoice        `json:"choices"`
	Usage   *chatUsage          `json:"usage"`
	Error   *responsesErrorInfo `json:"error"`
}

type chatChoice struct {
	Delta struct {
		Content          string          `json:"content"`
		ReasoningContent string          `json:"reasoning_content"`
		ToolCalls        []chatToolDelta `json:"tool_calls"`
	} `json:"delta"`
	FinishReason string `json:"finish_reason"`
}

type chatToolDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}
