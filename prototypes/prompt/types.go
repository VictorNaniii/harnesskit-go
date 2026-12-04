package prompt

import "encoding/json"

// ProviderID identifies an upstream LLM wire protocol family.
type ProviderID string

const (
	ProviderAnthropic ProviderID = "anthropic"
	ProviderOpenAI    ProviderID = "openai"
	ProviderGemini    ProviderID = "gemini"
)

// Tier orders prompt segments from most stable to most volatile.
type Tier uint8

const (
	TierStaticPrefix Tier = iota
	TierCheckpoint
	TierActiveTail
	TierVolatileTail
)

// PartKind classifies a message part inside a TurnGroup.
type PartKind string

const (
	PartText       PartKind = "text"
	PartThinking   PartKind = "thinking"
	PartToolUse    PartKind = "tool_use"
	PartToolResult PartKind = "tool_result"
)

// Part is an immutable unit of model or tool content.
type Part struct {
	Kind              PartKind        `json:"kind"`
	Text              string          `json:"text,omitempty"`
	ThinkingProvider  ProviderID      `json:"thinking_provider,omitempty"`
	ThinkingModel     string          `json:"thinking_model,omitempty"`
	ThinkingSignature string          `json:"thinking_signature,omitempty"`
	ToolCallID        string          `json:"tool_call_id,omitempty"`
	ToolName          string          `json:"tool_name,omitempty"`
	ToolInput         json.RawMessage `json:"tool_input,omitempty"`
	IsError           bool            `json:"is_error,omitempty"`
	ArtifactID        string          `json:"artifact_id,omitempty"`
	Protected         bool            `json:"protected,omitempty"`
}

// Message is a projected provider-facing message with canonical parts.
type Message struct {
	Role  string `json:"role"` // "system", "user", "assistant"
	Parts []Part `json:"parts"`
}

// TurnGroup is an atomic conversation unit (e.g., assistant tool calls paired
// with their tool results) that must never be split by compaction or windowing.
type TurnGroup struct {
	ID       string    `json:"id"`
	Messages []Message `json:"messages"`
}

// MaskEntry records a deterministic recoverable observation replacement.
type MaskEntry struct {
	GroupID    string `json:"group_id"`
	MsgIndex   int    `json:"msg_index"`
	PartIndex  int    `json:"part_index"`
	ArtifactID string `json:"artifact_id"`
	Tombstone  string `json:"tombstone"`
}

// MaskManifest is an immutable record of masked observations persisted with a
// session so restarts and forks reproduce identical prefix hashes.
type MaskManifest struct {
	Epoch          int         `json:"epoch"`
	MaskedUpToID   string      `json:"masked_up_to_id,omitempty"`
	Entries        []MaskEntry `json:"entries,omitempty"`
	OffloadedCount int         `json:"offloaded_count"`
}

func (m MaskManifest) lookup(groupID string, msgIdx, partIdx int) (MaskEntry, bool) {
	for _, e := range m.Entries {
		if e.GroupID == groupID && e.MsgIndex == msgIdx && e.PartIndex == partIdx {
			return e, true
		}
	}
	return MaskEntry{}, false
}
