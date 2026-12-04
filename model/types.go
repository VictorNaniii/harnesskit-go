package model

import "encoding/json"

// ProviderID identifies an upstream LLM wire protocol family.
type ProviderID string

const (
	ProviderAnthropic ProviderID = "anthropic"
	ProviderOpenAI    ProviderID = "openai"
	ProviderGemini    ProviderID = "gemini"
)

// Role identifies the speaker role of a message.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// PartKind identifies the content kind of a Part.
type PartKind string

const (
	PartText       PartKind = "text"
	PartThinking   PartKind = "thinking"
	PartToolUse    PartKind = "tool_use"
	PartToolResult PartKind = "tool_result"
	PartImage      PartKind = "image"
)

// ThinkingPart holds reasoning text and an optional opaque provider signature.
// Signatures carry Provider and Model tags so cross-provider projections never
// forward incompatible tokens upstream.
type ThinkingPart struct {
	Provider  ProviderID `json:"provider,omitempty"`
	Model     string     `json:"model,omitempty"`
	Text      string     `json:"text,omitempty"`
	Signature string     `json:"signature,omitempty"`
}

// Part is an immutable unit of message or tool content.
type Part struct {
	Kind       PartKind        `json:"kind"`
	Text       string          `json:"text,omitempty"`
	Thinking   *ThinkingPart   `json:"thinking,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolName   string          `json:"tool_name,omitempty"`
	ToolInput  json.RawMessage `json:"tool_input,omitempty"`
	IsError    bool            `json:"is_error,omitempty"`
	MimeType   string          `json:"mime_type,omitempty"`
	Data       []byte          `json:"data,omitempty"`
	ArtifactID string          `json:"artifact_id,omitempty"`
	Protected  bool            `json:"protected,omitempty"`
}

// Message is a conversation turn entry in provider-neutral form.
type Message struct {
	Role  Role   `json:"role"`
	Parts []Part `json:"parts"`
}

// SystemPart is one segment of a system prompt, optionally pinned with a
// provider prompt-cache breakpoint.
type SystemPart struct {
	Text            string `json:"text"`
	CacheBreakpoint bool   `json:"cache_breakpoint,omitempty"`
}

// ToolSpec describes a pre-compiled tool declaration sent to a Provider.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ToolCall represents a completed model tool invocation.
type ToolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// Usage splits input, cache-write, cache-read, output, and reasoning tokens
// cleanly so downstream budget accounting never conflates pricing tiers.
type Usage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	CacheWrite5mTokens int `json:"cache_write_5m_tokens,omitempty"`
	CacheWrite1hTokens int `json:"cache_write_1h_tokens,omitempty"`
	CacheReadTokens    int `json:"cache_read_tokens,omitempty"`
	ReasoningTokens    int `json:"reasoning_tokens,omitempty"`
}

// Add accumulates u2 into u.
func (u *Usage) Add(u2 Usage) {
	u.InputTokens += u2.InputTokens
	u.OutputTokens += u2.OutputTokens
	u.CacheWrite5mTokens += u2.CacheWrite5mTokens
	u.CacheWrite1hTokens += u2.CacheWrite1hTokens
	u.CacheReadTokens += u2.CacheReadTokens
	u.ReasoningTokens += u2.ReasoningTokens
}

// TotalInputTokens returns all non-output input tokens sent or read from cache.
func (u Usage) TotalInputTokens() int {
	return u.InputTokens + u.CacheWrite5mTokens + u.CacheWrite1hTokens + u.CacheReadTokens
}

// StopReason identifies why a model generation terminated.
type StopReason string

const (
	StopEndTurn   StopReason = "end_turn"
	StopToolUse   StopReason = "tool_use"
	StopMaxTokens StopReason = "max_tokens"
	StopRefusal   StopReason = "refusal"
	StopError     StopReason = "error"
)

// Request is a single provider-agnostic model generation request.
type Request struct {
	Model        string                     `json:"model"`
	System       []SystemPart               `json:"system,omitempty"`
	Messages     []Message                  `json:"messages"`
	Tools        []ToolSpec                 `json:"tools,omitempty"`
	Breakpoints  []int                      `json:"breakpoints,omitempty"`
	Temperature  *float64                   `json:"temperature,omitempty"`
	MaxTokens    *int                       `json:"max_tokens,omitempty"`
	TopP         *float64                   `json:"top_p,omitempty"`
	ExtraHeaders map[string]string          `json:"-"`
	ExtraBody    map[string]json.RawMessage `json:"-"`
}

// EventKind tags incremental StreamEvent frames yielded by Provider.Stream.
type EventKind uint8

const (
	EventTextDelta EventKind = iota
	EventThinkingDelta
	EventToolCallStart
	EventToolCallDelta
	EventToolCallDone
	EventUsage
	EventDone
)

// StreamEvent is one incremental frame yielded by a Provider stream.
type StreamEvent struct {
	Kind       EventKind
	Text       string
	Thinking   *ThinkingPart
	ToolCallID string
	ToolName   string
	ArgsDelta  string
	ToolCall   *ToolCall
	Usage      *Usage
	StopReason StopReason
}

// Response is the fully assembled assistant turn collected from a stream.
type Response struct {
	Message    Message
	ToolCalls  []ToolCall
	Usage      Usage
	StopReason StopReason
}
