package gemini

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
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VictorNaniii/harnesskit-go/model"
)

// DefaultBaseURL is the production Gemini Generative Language API endpoint.
const DefaultBaseURL = "https://generativelanguage.googleapis.com"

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

var errConsumerStopped = errors.New("gemini: stream consumer stopped")

// Config configures a Client for Gemini HTTP/SSE streaming endpoints.
type Config struct {
	APIKey                string
	BaseURL               string
	HTTPClient            *http.Client
	ResponseHeaderTimeout time.Duration
	StreamIdleTimeout     time.Duration
	MaxRetries            int
	BaseBackoff           time.Duration
	MaxEventBytes         int
	CachedContent         string
	ThinkingBudget        int
}

// Client streams completions from the Gemini streamGenerateContent SSE API.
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

// Stream opens a streaming Gemini API request lazily inside the returned
// iter.Seq2 iterator and closes response resources on return or early break.
func (c *Client) Stream(ctx context.Context, req *model.Request) iter.Seq2[model.StreamEvent, error] {
	return func(yield func(model.StreamEvent, error) bool) {
		if req == nil || strings.TrimSpace(req.Model) == "" {
			yield(model.StreamEvent{}, errors.New("gemini: request and model must be non-empty"))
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

		modelName := strings.TrimPrefix(strings.TrimSpace(req.Model), "models/")
		endpoint := c.cfg.BaseURL + "/v1beta/models/" + url.PathEscape(modelName) + ":streamGenerateContent?alt=sse"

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

		if err := c.consumeSSE(ctx, modelName, sse, body, yield); err != nil {
			if errors.Is(err, errConsumerStopped) {
				return
			}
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
			httpReq.Header.Set("x-goog-api-key", c.cfg.APIKey)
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

func (c *Client) buildPayload(req *model.Request) ([]byte, error) {
	body := make(map[string]any)

	var sysParts []map[string]any
	for _, sp := range req.System {
		if sp.Text != "" {
			sysParts = append(sysParts, map[string]any{"text": sp.Text})
		}
	}

	contents := make([]map[string]any, 0, len(req.Messages))
	callIDToName := make(map[string]string)

	for _, m := range req.Messages {
		if m.Role == model.RoleSystem {
			for _, p := range m.Parts {
				if p.Kind == model.PartText && p.Text != "" {
					sysParts = append(sysParts, map[string]any{"text": p.Text})
				}
			}
			continue
		}

		role := "user"
		if m.Role == model.RoleAssistant {
			role = "model"
		}

		var parts []map[string]any
		var pendingSig string
		attachSig := func(part map[string]any) {
			if pendingSig != "" {
				part["thoughtSignature"] = pendingSig
				pendingSig = ""
			}
		}

		for _, p := range m.Parts {
			switch p.Kind {
			case model.PartText:
				if p.Text != "" {
					tp := map[string]any{"text": p.Text}
					attachSig(tp)
					parts = append(parts, tp)
				}

			case model.PartThinking:
				if p.Thinking != nil && p.Thinking.Provider == model.ProviderGemini && (p.Thinking.Text != "" || p.Thinking.Signature != "") {
					if p.Thinking.Text == "" {
						pendingSig = p.Thinking.Signature
						continue
					}
					tp := map[string]any{"thought": true, "text": p.Thinking.Text}
					if p.Thinking.Signature != "" {
						tp["thoughtSignature"] = p.Thinking.Signature
					}
					parts = append(parts, tp)
				}

			case model.PartToolUse:
				if p.ToolCallID != "" && p.ToolName != "" {
					callIDToName[p.ToolCallID] = p.ToolName
				}
				var argsObj any = map[string]any{}
				if len(bytes.TrimSpace(p.ToolInput)) > 0 {
					var parsed any
					if err := json.Unmarshal(p.ToolInput, &parsed); err == nil && parsed != nil {
						argsObj = parsed
					}
				}
				fc := map[string]any{
					"name": p.ToolName,
					"args": argsObj,
				}
				if p.ToolCallID != "" {
					fc["id"] = p.ToolCallID
				}
				part := map[string]any{"functionCall": fc}
				attachSig(part)
				parts = append(parts, part)

			case model.PartToolResult:
				name := p.ToolName
				if name == "" {
					name = callIDToName[p.ToolCallID]
				}
				respObj := map[string]any{"result": p.Text}
				if p.IsError {
					respObj = map[string]any{"error": p.Text}
				}
				fr := map[string]any{
					"name":     name,
					"response": respObj,
				}
				if p.ToolCallID != "" {
					fr["id"] = p.ToolCallID
				}
				parts = append(parts, map[string]any{"functionResponse": fr})

			case model.PartImage:
				mime := p.MimeType
				if mime == "" {
					mime = "image/png"
				}
				parts = append(parts, map[string]any{
					"inlineData": map[string]any{
						"mimeType": mime,
						"data":     base64.StdEncoding.EncodeToString(p.Data),
					},
				})
			}
		}

		if len(parts) > 0 {
			contents = append(contents, map[string]any{
				"role":  role,
				"parts": parts,
			})
		}
	}

	if len(sysParts) > 0 {
		body["systemInstruction"] = map[string]any{"parts": sysParts}
	}
	body["contents"] = contents

	if len(req.Tools) > 0 {
		decls := make([]map[string]any, len(req.Tools))
		for i, t := range req.Tools {
			schema := t.Parameters
			if len(bytes.TrimSpace(schema)) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			decls[i] = map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  json.RawMessage(schema),
			}
		}
		body["tools"] = []map[string]any{
			{"functionDeclarations": decls},
		}
	}

	genCfg := make(map[string]any)
	if req.Temperature != nil {
		genCfg["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		genCfg["topP"] = *req.TopP
	}
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		genCfg["maxOutputTokens"] = *req.MaxTokens
	}
	if c.cfg.ThinkingBudget > 0 {
		genCfg["thinkingConfig"] = map[string]any{
			"thinkingBudget":  c.cfg.ThinkingBudget,
			"includeThoughts": true,
		}
	}
	if len(genCfg) > 0 {
		body["generationConfig"] = genCfg
	}

	if c.cfg.CachedContent != "" {
		body["cachedContent"] = c.cfg.CachedContent
	}

	for k, v := range req.ExtraBody {
		if len(v) > 0 {
			body[k] = json.RawMessage(v)
		}
	}

	return json.Marshal(body)
}

func (c *Client) consumeSSE(
	ctx context.Context,
	reqModel string,
	sse *model.SSEReader,
	body *idleReadCloser,
	yield func(model.StreamEvent, error) bool,
) error {
	var (
		usage           model.Usage
		rawFinishReason string
		sawToolCall     bool
		callSeq         int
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

		var chunk streamChunk
		if err := json.Unmarshal(trimmed, &chunk); err != nil {
			return fmt.Errorf("gemini: decode SSE chunk: %w", err)
		}
		if chunk.Error != nil {
			return apiErrorFromGemini(chunk.Error.Code, chunk.Error.Status, chunk.Error.Message)
		}

		if chunk.UsageMetadata != nil {
			um := chunk.UsageMetadata
			cached := um.CachedContentTokenCount
			usage = model.Usage{
				InputTokens:     max(0, um.PromptTokenCount-cached),
				CacheReadTokens: cached,
				OutputTokens:    um.CandidatesTokenCount,
				ReasoningTokens: um.ThoughtsTokenCount,
			}
		}

		if len(chunk.Candidates) == 0 {
			return nil
		}

		cand := chunk.Candidates[0]
		if cand.Content != nil {
			for _, p := range cand.Content.Parts {
				if p.Thought {
					if err := emit(model.StreamEvent{
						Kind: model.EventThinkingDelta,
						Thinking: &model.ThinkingPart{
							Provider:  model.ProviderGemini,
							Model:     reqModel,
							Text:      p.Text,
							Signature: p.ThoughtSignature,
						},
					}); err != nil {
						return err
					}
					continue
				}
				if p.ThoughtSignature != "" {
					if err := emit(model.StreamEvent{
						Kind: model.EventThinkingDelta,
						Thinking: &model.ThinkingPart{
							Provider:  model.ProviderGemini,
							Model:     reqModel,
							Signature: p.ThoughtSignature,
						},
					}); err != nil {
						return err
					}
				}
				if p.Text != "" {
					if err := emit(model.StreamEvent{
						Kind: model.EventTextDelta,
						Text: p.Text,
					}); err != nil {
						return err
					}
				}
				if p.FunctionCall != nil {
					callSeq++
					callID := p.FunctionCall.ID
					if callID == "" {
						callID = fmt.Sprintf("call_%d", callSeq)
					}
					rawArgs := bytes.TrimSpace(p.FunctionCall.Args)
					if len(rawArgs) == 0 || bytes.Equal(rawArgs, []byte("null")) {
						rawArgs = []byte(`{}`)
					}
					sawToolCall = true
					if err := emit(model.StreamEvent{
						Kind:       model.EventToolCallStart,
						ToolCallID: callID,
						ToolName:   p.FunctionCall.Name,
					}); err != nil {
						return err
					}
					if err := emit(model.StreamEvent{
						Kind: model.EventToolCallDone,
						ToolCall: &model.ToolCall{
							ID:    callID,
							Name:  p.FunctionCall.Name,
							Input: json.RawMessage(bytes.Clone(rawArgs)),
						},
					}); err != nil {
						return err
					}
				}
			}
		}

		if cand.FinishReason != "" {
			rawFinishReason = cand.FinishReason
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errConsumerStopped) {
			return errConsumerStopped
		}
		if body.timedOut.Load() {
			return &model.APIError{
				StatusCode: 504,
				Code:       "stream_idle_timeout",
				Message:    "gemini stream exceeded idle read timeout",
				Temporary:  true,
			}
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}

	if rawFinishReason == "" {
		return &model.APIError{
			StatusCode: 502,
			Code:       "stream_truncated",
			Message:    "gemini stream ended before a finishReason was received",
			Temporary:  true,
		}
	}

	stopReason := mapFinishReason(rawFinishReason, sawToolCall)
	u := usage
	if !yield(model.StreamEvent{
		Kind:       model.EventDone,
		Usage:      &u,
		StopReason: stopReason,
	}, nil) {
		return nil
	}
	return nil
}

func mapFinishReason(raw string, sawToolCall bool) model.StopReason {
	switch raw {
	case "", "STOP":
		if sawToolCall {
			return model.StopToolUse
		}
		return model.StopEndTurn
	case "MAX_TOKENS":
		return model.StopMaxTokens
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII":
		return model.StopRefusal
	case "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL":
		return model.StopError
	default:
		if sawToolCall {
			return model.StopToolUse
		}
		return model.StopReason(raw)
	}
}

func parseHTTPError(resp *http.Response) *model.APIError {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))

	var parsed struct {
		Error *googleError `json:"error"`
	}
	if err := json.Unmarshal(raw, &parsed); err == nil && parsed.Error != nil && (parsed.Error.Status != "" || parsed.Error.Message != "") {
		apiErr := apiErrorFromGemini(resp.StatusCode, parsed.Error.Status, parsed.Error.Message)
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

func apiErrorFromGemini(httpCode int, status, msg string) *model.APIError {
	code := httpCode
	if code == 0 {
		switch status {
		case "RESOURCE_EXHAUSTED":
			code = http.StatusTooManyRequests
		case "UNAVAILABLE":
			code = http.StatusServiceUnavailable
		case "INTERNAL":
			code = http.StatusInternalServerError
		case "DEADLINE_EXCEEDED":
			code = http.StatusGatewayTimeout
		default:
			code = http.StatusBadRequest
		}
	}
	temp := code == http.StatusTooManyRequests || code >= http.StatusInternalServerError ||
		status == "RESOURCE_EXHAUSTED" || status == "UNAVAILABLE" || status == "INTERNAL" || status == "DEADLINE_EXCEEDED"
	return &model.APIError{
		StatusCode: code,
		Code:       status,
		Message:    msg,
		Temporary:  temp,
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

type googleError struct {
	Code    int    `json:"code"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

type streamChunk struct {
	Candidates    []chunkCandidate `json:"candidates"`
	UsageMetadata *usageMetadata   `json:"usageMetadata"`
	Error         *googleError     `json:"error"`
}

type chunkCandidate struct {
	Content      *chunkContent `json:"content"`
	FinishReason string        `json:"finishReason"`
}

type chunkContent struct {
	Parts []chunkPart `json:"parts"`
}

type chunkPart struct {
	Text             string         `json:"text"`
	Thought          bool           `json:"thought"`
	ThoughtSignature string         `json:"thoughtSignature"`
	FunctionCall     *chunkFuncCall `json:"functionCall"`
}

type chunkFuncCall struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type usageMetadata struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	CachedContentTokenCount int `json:"cachedContentTokenCount"`
	CandidatesTokenCount    int `json:"candidatesTokenCount"`
	ThoughtsTokenCount      int `json:"thoughtsTokenCount"`
}
