package tool

import (
	"context"
	"encoding/json"
	"testing"
)

type benchToolArgs struct {
	Path    string `json:"path" schema:"desc=Relative path"`
	Pattern string `json:"pattern" schema:"desc=Regex pattern"`
	Limit   int    `json:"limit" schema:"min=1;max=500"`
}

func BenchmarkManifestSpecs(b *testing.B) {
	reg := NewRegistry()
	for i := range 20 {
		name := string(rune('a'+i)) + "_tool"
		e, err := New(name, "bench tool", func(_ context.Context, a benchToolArgs) (string, error) {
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
		specs := manifest.Specs(DialectOpenAIStrict)
		if len(specs) != 20 {
			b.Fatal("unexpected specs count")
		}
	}
}

func BenchmarkCanonicalJSON(b *testing.B) {
	raw := json.RawMessage(` { "limit" : 50 , "path" : "src/main.go" , "nested" : { "z" : 1 , "a" : [ true , false ] } } `)

	b.ReportAllocs()
	for b.Loop() {
		out, err := CanonicalJSON(raw)
		if err != nil || len(out) == 0 {
			b.Fatal(err)
		}
	}
}
