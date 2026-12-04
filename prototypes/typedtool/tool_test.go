package typedtool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

type embeddedMeta struct {
	TraceID string `json:"trace_id" schema:"desc=Trace identifier"`
}

type recursiveNode struct {
	Label    string           `json:"label"`
	Children []*recursiveNode `json:"children,omitempty"`
}

type edgeInput struct {
	embeddedMeta
	Payload   []byte          `json:"payload" schema:"desc=Binary blob"`
	Timestamp time.Time       `json:"ts"`
	Raw       json.RawMessage `json:"raw,omitempty"`
	Mode      *string         `json:"mode,omitempty" schema:"enum=fast|accurate"`
	Count     int             `json:"count" schema:"min=1;max=100"`
	Tree      *recursiveNode  `json:"tree,omitempty"`
}

func TestSchemaEdgeCasesAndDialects(t *testing.T) {
	s, err := CompileSchema[edgeInput]()
	if err != nil {
		t.Fatalf("CompileSchema error: %v", err)
	}

	neutralBytes, err := s.Lower(DialectNeutral)
	if err != nil {
		t.Fatalf("Lower neutral error: %v", err)
	}
	ns := string(neutralBytes)
	if !strings.Contains(ns, `"payload":{"type":"string","format":"byte","description":"Binary blob"}`) {
		t.Fatalf("[]byte did not compile as base64 string: %s", ns)
	}
	if !strings.Contains(ns, `"ts":{"type":"string","format":"date-time"}`) {
		t.Fatalf("time.Time did not compile as date-time string: %s", ns)
	}
	if !strings.Contains(ns, `"raw":{}`) {
		t.Fatalf("json.RawMessage did not compile as empty unconstrained schema: %s", ns)
	}
	if !strings.Contains(ns, `"$defs":{"recursiveNode"`) {
		t.Fatalf("recursive struct did not emit $defs: %s", ns)
	}
	if !strings.Contains(ns, `"trace_id"`) {
		t.Fatalf("embedded struct field missing: %s", ns)
	}

	strictBytes, err := s.Lower(DialectOpenAIStrict)
	if err != nil {
		t.Fatalf("Lower OpenAIStrict error: %v", err)
	}
	ss := string(strictBytes)
	if !strings.Contains(ss, `"additionalProperties":false`) {
		t.Fatalf("OpenAI strict missing additionalProperties:false: %s", ss)
	}
	if !strings.Contains(ss, `"type":["string","null"]`) {
		t.Fatalf("OpenAI strict nullable pointer field missing null union: %s", ss)
	}
	if !strings.Contains(ss, `"required":["trace_id","payload","ts","raw","mode","count","tree"]`) {
		t.Fatalf("OpenAI strict must list all fields in required: %s", ss)
	}

	geminiBytes, err := s.Lower(DialectGemini)
	if err != nil {
		t.Fatalf("Lower Gemini error: %v", err)
	}
	gs := string(geminiBytes)
	if strings.Contains(gs, `"$defs"`) || strings.Contains(gs, `"$schema"`) || strings.Contains(gs, `"additionalProperties"`) {
		t.Fatalf("Gemini lowering leaked unsupported keywords: %s", gs)
	}
}

func TestSafeArgHealerAndFatalSemantics(t *testing.T) {
	// Mutating tool must REFUSE truncated JSON rather than auto-closing it.
	trunc := []byte(`{"path":"main.go","content":"package main`)
	_, _, err := HealArgs(trunc, HealMutating)
	if !errors.Is(err, ErrTruncatedMutatingJSON) {
		t.Fatalf("expected ErrTruncatedMutatingJSON, got %v", err)
	}

	// Lossless normalization: code fence + trailing comma + NBSP outside string.
	dirty := []byte("```json\n{\u00a0\"path\": \"a.go\", }\n```")
	healed, actions, err := HealArgs(dirty, HealMutating)
	if err != nil {
		t.Fatalf("HealArgs failed on recoverable input: %v", err)
	}
	if string(healed) != `{ "path": "a.go" }` {
		t.Fatalf("unexpected healed JSON: %s", healed)
	}
	if len(actions) < 2 {
		t.Fatalf("expected multiple heal actions recorded, got %v", actions)
	}

	type readArgs struct {
		Path string `json:"path"`
	}
	toolEntry, err := New("read_file", "Read a file", func(ctx context.Context, in readArgs) (Result, error) {
		ReportProgress(ctx, "reading "+in.Path)
		if in.Path == "missing.txt" {
			return Result{}, errors.New("file not found")
		}
		if in.Path == "crash" {
			return Result{}, Fatal(errors.New("sandbox died"))
		}
		return Result{Text: "hello world"}, nil
	}, WithEffects(EffectSpec{
		Kind:  EffectRead,
		Reads: func(raw json.RawMessage) []string { return []string{"fs:/repo/a.go"} },
	}), WithReplay(ReplaySafe))
	if err != nil {
		t.Fatalf("New tool error: %v", err)
	}

	var prog string
	ctx := WithProgress(context.Background(), func(s string) { prog = s })

	// Recoverable domain error surfaces as Result.IsError with nil Go error.
	res, err := toolEntry.Execute(ctx, []byte(`{"path":"missing.txt"}`))
	if err != nil {
		t.Fatalf("domain error should not be fatal: %v", err)
	}
	if !res.IsError || res.Text != "file not found" || prog != "reading missing.txt" {
		t.Fatalf("unexpected domain error result: %+v prog=%q", res, prog)
	}

	// Fatal error propagates to loop caller.
	_, err = toolEntry.Execute(ctx, []byte(`{"path":"crash"}`))
	if !IsFatal(err) {
		t.Fatalf("expected fatal error, got %v", err)
	}
}

func TestManifestDeterministicSortAndHash(t *testing.T) {
	type arg struct {
		Q string `json:"q"`
	}
	mk := func(names []string) [32]byte {
		reg := NewRegistry()
		for _, n := range names {
			e, err := New(n, "desc "+n, func(ctx context.Context, a arg) (string, error) {
				return a.Q, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			reg.Register(e)
		}
		m := reg.Compile()
		defs := m.Definitions(DialectAnthropic)
		if len(defs) != len(names) {
			t.Fatalf("defs count mismatch")
		}
		for i := 1; i < len(defs); i++ {
			if defs[i-1].Name > defs[i].Name {
				t.Fatalf("definitions not sorted: %s > %s", defs[i-1].Name, defs[i].Name)
			}
		}
		return m.Hash
	}

	h1 := mk([]string{"zeta", "alpha", "mid"})
	h2 := mk([]string{"mid", "zeta", "alpha"})
	if h1 != h2 {
		t.Fatalf("manifest hash depended on registration order")
	}
}
