package prompt

import (
	"encoding/json"
	"testing"

	"github.com/VictorNaniii/harnesskit-go/model"
)

// Malformed tool input (for example a truncated streamed tool call) must still
// contribute to the tier prefix hashes; otherwise distinct prefixes collide.
func TestTierPrefixHashesDistinguishMalformedToolInput(t *testing.T) {
	mk := func(input string) []model.Message {
		return []model.Message{{
			Role: model.RoleAssistant,
			Parts: []model.Part{{
				Kind:       model.PartToolUse,
				ToolCallID: "c1",
				ToolName:   "t",
				ToolInput:  json.RawMessage(input),
			}},
		}}
	}
	bounds := [4]int{1, 1, 1, 1}
	a := computeTierPrefixHashes(mk(`{"path":"a`), bounds)
	b := computeTierPrefixHashes(mk(`{"path":"b`), bounds)
	if a[0] == b[0] {
		t.Fatalf("malformed tool inputs produced identical prefix hashes")
	}
	if again := computeTierPrefixHashes(mk(`{"path":"a`), bounds); a != again {
		t.Fatalf("prefix hashes are not deterministic for malformed tool input")
	}
	if valid := computeTierPrefixHashes(mk(`{"path":"a"}`), bounds); valid == a {
		t.Fatalf("valid and malformed tool inputs produced identical prefix hashes")
	}
}
