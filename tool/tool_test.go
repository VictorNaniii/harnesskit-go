package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VictorNaniii/harnesskit-go/model"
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
		t.Fatalf("json.RawMessage did not compile as empty schema: %s", ns)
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
	if !strings.Contains(ss, `"additionalProperties":false`) ||
		!strings.Contains(ss, `"type":["string","null"]`) ||
		!strings.Contains(ss, `"required":["trace_id","payload","ts","raw","mode","count","tree"]`) {
		t.Fatalf("OpenAI strict lowering mismatch: %s", ss)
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

func TestHealerSafetyOnHealHookAndMultimodal(t *testing.T) {
	if _, _, err := HealArgs([]byte(`{"path":"a.go","body":"hi`), HealMutating); !errors.Is(err, ErrTruncatedMutatingJSON) {
		t.Fatalf("expected ErrTruncatedMutatingJSON, got %v", err)
	}

	var observedActions []HealAction
	type imgArgs struct {
		Name string `json:"name"`
	}
	entry, err := New("snapshot", "Capture screen", func(ctx context.Context, in imgArgs) (Result, error) {
		ReportProgress(ctx, "capturing "+in.Name)
		if in.Name == "fatal" {
			return Result{}, Fatal(errors.New("driver crashed"))
		}
		if in.Name == "missing" {
			return Result{}, errors.New("not found")
		}
		return Result{
			Text: "captured " + in.Name,
			Parts: []model.Part{{
				Kind:     model.PartImage,
				MimeType: "image/png",
				Data:     []byte{137, 80, 78, 71},
			}},
		}, nil
	}, WithEffects(EffectSpec{Kind: EffectRead}), WithOnHeal(func(name string, actions []HealAction) {
		observedActions = append(observedActions, actions...)
	}))
	if err != nil {
		t.Fatal(err)
	}

	var prog string
	ctx := WithProgress(context.Background(), func(s string) { prog = s })
	res, err := entry.Execute(ctx, []byte("```json\n{\u00a0\"name\": \"home\", }\n```"))
	if err != nil {
		t.Fatalf("unexpected execute err: %v", err)
	}
	if res.Text != "captured home" || len(res.Parts) != 1 || res.Parts[0].Kind != model.PartImage || prog != "capturing home" {
		t.Fatalf("unexpected multimodal result: %+v prog=%q", res, prog)
	}
	if len(observedActions) < 2 {
		t.Fatalf("expected OnHeal actions, got %v", observedActions)
	}

	// Recoverable error vs fatal error.
	errRes, err := entry.Execute(ctx, []byte(`{"name":"missing"}`))
	if err != nil || !errRes.IsError {
		t.Fatalf("expected recoverable IsError result, got res=%+v err=%v", errRes, err)
	}
	if _, err := entry.Execute(ctx, []byte(`{"name":"fatal"}`)); !IsFatal(err) {
		t.Fatalf("expected IsFatal(err), got %v", err)
	}
}

func TestCanonicalJSONAndFileKey(t *testing.T) {
	a := []byte(`{"b": 9007199254740993, "a": {"y": 2, "x": 1}}`)
	b := []byte(`{ "a" : { "x":1, "y":2 }, "b": 9007199254740993 }`)
	ca, err := CanonicalJSON(a)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := CanonicalJSON(b)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ca, cb) || string(ca) != `{"a":{"x":1,"y":2},"b":9007199254740993}` {
		t.Fatalf("canonical mismatch: %s vs %s", ca, cb)
	}

	root := t.TempDir()
	target := filepath.Join(root, "real.go")
	if err := os.WriteFile(target, []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sym := filepath.Join(root, "alias.go")
	if err := os.Symlink(target, sym); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if k1, k2 := CanonicalFileKey(root, "./real.go"), CanonicalFileKey(root, "alias.go"); k1 != k2 {
		t.Fatalf("symlink canonical key mismatch: %q vs %q", k1, k2)
	}
}

func TestManifestOrderHashAndDeferredTier(t *testing.T) {
	type arg struct {
		Q string `json:"q"`
	}
	coreA, _ := New("zeta", "z", func(context.Context, arg) (string, error) { return "z", nil })
	coreB, _ := New("alpha", "a", func(context.Context, arg) (string, error) { return "a", nil })
	deferred, _ := New("beta_extra", "b", func(context.Context, arg) (string, error) { return "b", nil }, WithTier(TierDeferred))
	rawTool, _ := NewRaw("mcp_echo", "raw", json.RawMessage(`{"type":"object"}`), func(_ context.Context, raw json.RawMessage) (Result, error) {
		return Result{Text: string(raw)}, nil
	})

	reg1 := NewRegistry()
	reg1.Register(coreA)
	reg1.Register(deferred)
	reg1.Register(rawTool)
	reg1.Register(coreB)
	m1 := reg1.Compile()

	reg2 := NewRegistry()
	reg2.Register(coreB)
	reg2.Register(rawTool)
	reg2.Register(coreA)
	reg2.Register(deferred)
	m2 := reg2.Compile()

	if m1.Hash != m2.Hash {
		t.Fatalf("manifest hash depended on insertion order")
	}
	specs := m1.Specs(DialectAnthropic)
	if len(specs) != 3 {
		t.Fatalf("expected 3 non-deferred specs, got %d", len(specs))
	}
	if specs[0].Name != "alpha" || specs[1].Name != "mcp_echo" || specs[2].Name != "zeta" {
		t.Fatalf("unexpected spec sort order: %+v", specs)
	}
}
