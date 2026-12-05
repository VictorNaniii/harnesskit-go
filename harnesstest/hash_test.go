package harnesstest

import (
	"encoding/json"
	"testing"

	"github.com/VictorNaniii/harnesskit-go/model"
)

func TestHashableJSONDistinguishesMalformedRawMessages(t *testing.T) {
	msg := func(input string) model.Message {
		return model.Message{Role: model.RoleAssistant, Parts: []model.Part{{
			Kind:       model.PartToolUse,
			ToolCallID: "c1",
			ToolName:   "t",
			ToolInput:  json.RawMessage(input),
		}}}
	}
	a := string(hashableMessageJSON(msg(`{"x":"a`)))
	b := string(hashableMessageJSON(msg(`{"x":"b`)))
	if a == "" || a == b {
		t.Fatalf("malformed tool inputs not distinguished: %q vs %q", a, b)
	}
	if a != string(hashableMessageJSON(msg(`{"x":"a`))) {
		t.Fatalf("message hashing is not deterministic")
	}
	valid, err := json.Marshal(msg(`{"x":"a"}`))
	if err != nil || string(hashableMessageJSON(msg(`{"x":"a"}`))) != string(valid) {
		t.Fatalf("valid message encoding changed: err=%v", err)
	}

	tool := func(params string) model.ToolSpec {
		return model.ToolSpec{Name: "t", Parameters: json.RawMessage(params)}
	}
	ta := string(hashableToolJSON(tool(`{"type":`)))
	tb := string(hashableToolJSON(tool(`{"type":"`)))
	if ta == "" || ta == tb {
		t.Fatalf("malformed tool parameters not distinguished: %q vs %q", ta, tb)
	}
}
