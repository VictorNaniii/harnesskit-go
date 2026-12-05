package anthropic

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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VictorNaniii/harnesskit-go/model"
)

const (
	// DefaultBaseURL is the production Anthropic API endpoint.
	DefaultBaseURL = "https://api.anthropic.com"
	// DefaultAPIVersion is sent via the anthropic-version header.
	DefaultAPIVersion = "2023-06-01"
	// DefaultMaxTokens is used when Request.MaxTokens is unset or non-positive.
	DefaultMaxTokens = 4096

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
	errConsumerStopped = errors.New("anthropic: stream consumer stopped")
	// errStreamDone stops SSE scanning once the terminal event was delivered.
	errStreamDone = errors.New("anthropic: stream done")
)

// Config configures a Client for the Anthropic Messages API.
type Config struct {
	APIKey                string
	BaseURL               string
	APIVersion            string
	HTTPClient            *http.Client
	ResponseHeaderTimeout time.Duration
	StreamIdleTimeout     time.Duration
	MaxRetries            int
	BaseBackoff           time.Duration
	MaxEventBytes         int
	CacheTTL              string // "", "5m", or "1h"
	ThinkingBudgetTokens  int
}

// Client streams completions from the Anthropic Messages API.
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
	if strings.TrimSpace(cfg.APIVersion) == "" {
		cfg.APIVersion = DefaultAPIVersion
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

// Stream opens a streaming Anthropic Messages API request lazily inside the
// returned iter.Seq2 iterator and closes response resources on return or break.
func (c *Client) Stream(ctx context.Context, req *model.Request) iter.Seq2[model.StreamEvent, error] {
	return func(yield func(model.StreamEvent, error) bool) {
		if req == nil || strings.TrimSpace(req.Model) == "" {
			yield(model.StreamEvent{}, errors.New("anthropic: request and model must be non-empty"))
			return
		}
		if ctx == nil {
			ctx = context.Background()
		}

		payload, err := c.buildPayload(req)
		if err != nil {
			yield(model.StreamEvent{}, err)
			return
		}

		resp, err := c.openStreamWithRetry(ctx, req, payload)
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

		if err := c.consumeSSE(ctx, req.Model, sse, body, yield); err != nil {
			if errors.Is(err, errConsumerStopped) {
				return
			}
			yield(model.StreamEvent{}, err)
		}
	}
}

func (c *Client) openStreamWithRetry(ctx context.Context, req *model.Request, payload []byte) (*http.Response, error) {
	endpoint := c.cfg.BaseURL + "/v1/messages"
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
		httpReq.Header.Set("anthropic-version", c.cfg.APIVersion)
		if c.cfg.APIKey != "" {
			httpReq.Header.Set("x-api-key", c.cfg.APIKey)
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

func (c *Client) consumeSSE(
	ctx context.Context,
	reqModel string,
	sse *model.SSEReader,
	body *idleReadCloser,
	yield func(model.StreamEvent, error) bool,
) error {
	var (
		usage         model.Usage
		stopReason    model.StopReason
		doneEmitted   bool
		blockToolID   = make(map[int]string)
		blockToolName = make(map[int]string)
	)

	emit := func(ev model.StreamEvent) error {
		if !yield(ev, nil) {
			return errConsumerStopped
		}
		return nil
	}

	err := sse.Scan(func(ev model.SSEEventView) error {
		if len(bytes.TrimSpace(ev.Data)) == 0 {
			return nil
		}

		var frame sseFrame
		if err := json.Unmarshal(ev.Data, &frame); err != nil {
			return fmt.Errorf("anthropic: decode SSE event %q: %w", ev.Type, err)
		}

		eventType := frame.Type
		if eventType == "" {
			eventType = ev.Type
		}

		switch eventType {
		case "ping":
			return nil

		case "message_start":
			if frame.Message != nil && frame.Message.Usage != nil {
				u := frame.Message.Usage
				usage.InputTokens += u.InputTokens
				usage.CacheReadTokens += u.CacheReadInputTokens
				if u.CacheCreation != nil && (u.CacheCreation.Ephemeral5mInputTokens > 0 || u.CacheCreation.Ephemeral1hInputTokens > 0) {
					usage.CacheWrite5mTokens += u.CacheCreation.Ephemeral5mInputTokens
					usage.CacheWrite1hTokens += u.CacheCreation.Ephemeral1hInputTokens
				} else if u.CacheCreationInputTokens > 0 {
					if c.cfg.CacheTTL == "1h" {
						usage.CacheWrite1hTokens += u.CacheCreationInputTokens
					} else {
						usage.CacheWrite5mTokens += u.CacheCreationInputTokens
					}
				}
				if u.OutputTokens > usage.OutputTokens {
					usage.OutputTokens = u.OutputTokens
				}
			}

		case "content_block_start":
			if frame.ContentBlock == nil {
				return nil
			}
			cb := frame.ContentBlock
			switch cb.Type {
			case "text":
				if cb.Text != "" {
					return emit(model.StreamEvent{Kind: model.EventTextDelta, Text: cb.Text})
				}
			case "thinking":
				if cb.Thinking != "" || cb.Signature != "" {
					return emit(model.StreamEvent{
						Kind: model.EventThinkingDelta,
						Thinking: &model.ThinkingPart{
							Provider:  model.ProviderAnthropic,
							Model:     reqModel,
							Text:      cb.Thinking,
							Signature: cb.Signature,
						},
					})
				}
			case "tool_use":
				blockToolID[frame.Index] = cb.ID
				blockToolName[frame.Index] = cb.Name
				return emit(model.StreamEvent{
					Kind:       model.EventToolCallStart,
					ToolCallID: cb.ID,
					ToolName:   cb.Name,
				})
			}

		case "content_block_delta":
			if frame.Delta == nil {
				return nil
			}
			d := frame.Delta
			switch d.Type {
			case "text_delta":
				if d.Text != "" {
					return emit(model.StreamEvent{Kind: model.EventTextDelta, Text: d.Text})
				}
			case "thinking_delta":
				return emit(model.StreamEvent{
					Kind: model.EventThinkingDelta,
					Thinking: &model.ThinkingPart{
						Provider: model.ProviderAnthropic,
						Model:    reqModel,
						Text:     d.Thinking,
					},
				})
			case "signature_delta":
				return emit(model.StreamEvent{
					Kind: model.EventThinkingDelta,
					Thinking: &model.ThinkingPart{
						Provider:  model.ProviderAnthropic,
						Model:     reqModel,
						Signature: d.Signature,
					},
				})
			case "input_json_delta":
				return emit(model.StreamEvent{
					Kind:       model.EventToolCallDelta,
					ToolCallID: blockToolID[frame.Index],
					ToolName:   blockToolName[frame.Index],
					ArgsDelta:  d.PartialJSON,
				})
			}

		case "content_block_stop":
			if id, ok := blockToolID[frame.Index]; ok {
				name := blockToolName[frame.Index]
				delete(blockToolID, frame.Index)
				delete(blockToolName, frame.Index)
				return emit(model.StreamEvent{
					Kind:       model.EventToolCallDone,
					ToolCallID: id,
					ToolName:   name,
				})
			}

		case "message_delta":
			if frame.Delta != nil && frame.Delta.StopReason != "" {
				stopReason = mapStopReason(frame.Delta.StopReason)
			}
			if frame.Usage != nil && frame.Usage.OutputTokens > usage.OutputTokens {
				usage.OutputTokens = frame.Usage.OutputTokens
			}

		case "message_stop":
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

		case "error":
			if frame.Error != nil {
				return apiErrorFromAnthropic(0, frame.Error.Type, frame.Error.Message)
			}
			return &model.APIError{StatusCode: 500, Code: "stream_error", Message: "anthropic stream error", Temporary: true}
		}

		return nil
	})
	if errors.Is(err, errStreamDone) {
		return nil
	}
	if err != nil {
		if errors.Is(err, errConsumerStopped) {
			return errConsumerStopped
		}
		if body.timedOut.Load() {
			return &model.APIError{
				StatusCode: 504,
				Code:       "stream_idle_timeout",
				Message:    "anthropic stream exceeded idle read timeout",
				Temporary:  true,
			}
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}

	if !doneEmitted && stopReason == "" {
		return &model.APIError{
			StatusCode: 502,
			Code:       "stream_truncated",
			Message:    "anthropic stream ended before message_stop",
			Temporary:  true,
		}
	}
	if !doneEmitted {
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

func (c *Client) cacheControl() map[string]any {
	if c.cfg.CacheTTL == "1h" {
		return map[string]any{"type": "ephemeral", "ttl": "1h"}
	}
	return map[string]any{"type": "ephemeral"}
}

func (c *Client) buildPayload(req *model.Request) ([]byte, error) {
	maxTokens := DefaultMaxTokens
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		maxTokens = *req.MaxTokens
	}

	body := map[string]any{
		"model":      req.Model,
		"max_tokens": maxTokens,
		"stream":     true,
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}
	if c.cfg.ThinkingBudgetTokens > 0 {
		body["thinking"] = map[string]any{
			"type":          "enabled",
			"budget_tokens": c.cfg.ThinkingBudgetTokens,
		}
	}

	cc := c.cacheControl()
	var systemBlocks []map[string]any
	for _, sp := range req.System {
		if sp.Text == "" {
			continue
		}
		blk := map[string]any{
			"type": "text",
			"text": sp.Text,
		}
		if sp.CacheBreakpoint {
			blk["cache_control"] = cc
		}
		systemBlocks = append(systemBlocks, blk)
	}

	bpSet := make(map[int]bool, len(req.Breakpoints))
	for _, bp := range req.Breakpoints {
		if bp >= 0 {
			bpSet[bp] = true
		}
	}

	msgs := make([]map[string]any, 0, len(req.Messages))
	for i, m := range req.Messages {
		if m.Role == model.RoleSystem {
			spStart := len(systemBlocks)
			for _, p := range m.Parts {
				if p.Kind != model.PartText || p.Text == "" {
					continue
				}
				systemBlocks = append(systemBlocks, map[string]any{
					"type": "text",
					"text": p.Text,
				})
			}
			if bpSet[i] && len(systemBlocks) > spStart {
				systemBlocks[len(systemBlocks)-1]["cache_control"] = cc
			}
			continue
		}

		blocks := convertParts(m.Parts)
		if len(blocks) == 0 {
			continue
		}
		if bpSet[i] {
			blocks[len(blocks)-1]["cache_control"] = cc
		}

		role := "user"
		if m.Role == model.RoleAssistant {
			role = "assistant"
		}
		msgs = append(msgs, map[string]any{
			"role":    role,
			"content": blocks,
		})
	}

	if len(systemBlocks) > 0 {
		body["system"] = systemBlocks
	}
	body["messages"] = msgs

	if len(req.Tools) > 0 {
		tools := make([]map[string]any, len(req.Tools))
		for i, t := range req.Tools {
			schema := t.Parameters
			if len(bytes.TrimSpace(schema)) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools[i] = map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": json.RawMessage(schema),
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

func convertParts(parts []model.Part) []map[string]any {
	blocks := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		switch p.Kind {
		case model.PartText:
			if p.Text != "" {
				blocks = append(blocks, map[string]any{
					"type": "text",
					"text": p.Text,
				})
			}

		case model.PartThinking:
			if p.Thinking != nil && p.Thinking.Provider == model.ProviderAnthropic && p.Thinking.Signature != "" {
				blocks = append(blocks, map[string]any{
					"type":      "thinking",
					"thinking":  p.Thinking.Text,
					"signature": p.Thinking.Signature,
				})
			}

		case model.PartToolUse:
			raw := bytes.TrimSpace(p.ToolInput)
			if len(raw) == 0 {
				raw = []byte(`{}`)
			}
			blocks = append(blocks, map[string]any{
				"type":  "tool_use",
				"id":    p.ToolCallID,
				"name":  p.ToolName,
				"input": json.RawMessage(raw),
			})

		case model.PartToolResult:
			blk := map[string]any{
				"type":        "tool_result",
				"tool_use_id": p.ToolCallID,
			}
			if p.Text != "" {
				blk["content"] = p.Text
			}
			if p.IsError {
				blk["is_error"] = true
			}
			blocks = append(blocks, blk)

		case model.PartImage:
			mime := p.MimeType
			if mime == "" {
				mime = "image/png"
			}
			blocks = append(blocks, map[string]any{
				"type": "image",
				"source": map[string]any{
					"type":       "base64",
					"media_type": mime,
					"data":       base64.StdEncoding.EncodeToString(p.Data),
				},
			})
		}
	}
	return blocks
}

func mapStopReason(raw string) model.StopReason {
	switch raw {
	case "end_turn", "stop_sequence":
		return model.StopEndTurn
	case "tool_use":
		return model.StopToolUse
	case "max_tokens":
		return model.StopMaxTokens
	case "refusal":
		return model.StopRefusal
	default:
		return model.StopReason(raw)
	}
}

func parseHTTPError(resp *http.Response) *model.APIError {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))

	var parsed struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &parsed); err == nil && (parsed.Error.Type != "" || parsed.Error.Message != "") {
		apiErr := apiErrorFromAnthropic(resp.StatusCode, parsed.Error.Type, parsed.Error.Message)
		apiErr.RetryAfter = retryAfter
		return apiErr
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

func apiErrorFromAnthropic(statusCode int, errType, msg string) *model.APIError {
	temporary := statusCode == 429 || statusCode >= 500
	if statusCode == 0 {
		switch errType {
		case "overloaded_error":
			statusCode = 529
			temporary = true
		case "rate_limit_error":
			statusCode = 429
			temporary = true
		case "api_error":
			statusCode = 500
			temporary = true
		default:
			statusCode = 400
		}
	}
	return &model.APIError{
		StatusCode: statusCode,
		Code:       errType,
		Message:    msg,
		Temporary:  temporary,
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

type sseFrame struct {
	Type         string `json:"type"`
	Index        int    `json:"index"`
	Message      *sseMessage
	ContentBlock *sseContentBlock `json:"content_block"`
	Delta        *sseDelta        `json:"delta"`
	Usage        *sseUsage        `json:"usage"`
	Error        *sseError        `json:"error"`
}

type sseMessage struct {
	Usage *sseUsage `json:"usage"`
}

type sseContentBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature"`
	ID        string `json:"id"`
	Name      string `json:"name"`
}

type sseDelta struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Thinking    string `json:"thinking"`
	Signature   string `json:"signature"`
	PartialJSON string `json:"partial_json"`
	StopReason  string `json:"stop_reason"`
}

type sseUsage struct {
	InputTokens              int               `json:"input_tokens"`
	OutputTokens             int               `json:"output_tokens"`
	CacheReadInputTokens     int               `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int               `json:"cache_creation_input_tokens"`
	CacheCreation            *sseCacheCreation `json:"cache_creation"`
}

type sseCacheCreation struct {
	Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens"`
	Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
}

type sseError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}
