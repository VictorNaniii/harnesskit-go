package typedtool

import (
	"context"
	"encoding/json"
	"testing"
)

type benchArgs struct {
	Path    string `json:"path" schema:"desc=Relative path"`
	Pattern string `json:"pattern" schema:"desc=Regex pattern"`
	Limit   int    `json:"limit" schema:"min=1;max=500"`
}

func BenchmarkManifest_Compiled_20Tools(b *testing.B) {
	reg := NewRegistry()
	for i := range 20 {
		name := string(rune('a'+i)) + "_tool"
		e, err := New(name, "bench tool", func(ctx context.Context, a benchArgs) (string, error) {
			return a.Path, nil
		})
		if err != nil {
			b.Fatal(err)
		}
		reg.Register(e)
	}
	manifest := reg.Compile()

	b.ReportAllocs()
	for b.Loop() {
		defs := manifest.Definitions(DialectOpenAIStrict)
		if len(defs) != 20 {
			b.Fatal("unexpected len")
		}
	}
}

func BenchmarkManifest_BaselinePerTurnSort_20Tools(b *testing.B) {
	reg := NewBaselineRegistry()
	for i := range 20 {
		name := string(rune('a'+i)) + "_tool"
		reg.Register(name, "bench tool", benchArgs{}, func(ctx context.Context, m map[string]any) (string, error) {
			return m["path"].(string), nil
		})
	}

	b.ReportAllocs()
	for b.Loop() {
		defs := reg.ToolDefs()
		if len(defs) != 20 {
			b.Fatal("unexpected len")
		}
	}
}

func BenchmarkDispatch_TypedCompiled(b *testing.B) {
	e, err := New("grep", "search", func(ctx context.Context, a benchArgs) (string, error) {
		return a.Path, nil
	}, WithEffects(EffectSpec{Kind: EffectRead}))
	if err != nil {
		b.Fatal(err)
	}
	raw := json.RawMessage(`{"path":"src/main.go","pattern":"func main","limit":50}`)
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		res, err := e.Execute(ctx, raw)
		if err != nil || res.Text != "src/main.go" {
			b.Fatal(err)
		}
	}
}

func BenchmarkDispatch_UntypedBaseline(b *testing.B) {
	reg := NewBaselineRegistry()
	reg.Register("grep", "search", benchArgs{}, func(ctx context.Context, m map[string]any) (string, error) {
		p, _ := m["Path"].(string)
		if p == "" {
			p, _ = m["path"].(string)
		}
		return p, nil
	})
	raw := json.RawMessage(`{"path":"src/main.go","pattern":"func main","limit":50}`)
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		out, err := reg.Dispatch(ctx, "grep", raw)
		if err != nil || out != "src/main.go" {
			b.Fatal(err)
		}
	}
}
