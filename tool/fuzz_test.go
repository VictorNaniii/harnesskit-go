package tool

import (
	"encoding/json"
	"errors"
	"testing"
)

func FuzzArgHealer(f *testing.F) {
	f.Add([]byte(`{"a":1}`))
	f.Add([]byte("```json\n{\"a\":1,}\n```"))
	f.Add([]byte(`{"a":1,"b":"unclosed`))

	f.Fuzz(func(t *testing.T, data []byte) {
		out, _, err := HealArgs(data, HealMutating)
		if err == nil {
			if !json.Valid(out) {
				t.Fatalf("HealArgs returned nil err on invalid JSON: %q", out)
			}
			return
		}
		if !errors.Is(err, ErrTruncatedMutatingJSON) && !errors.Is(err, ErrInvalidArgs) {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func FuzzSchemaCompiler(f *testing.F) {
	f.Add("desc one", "a|b|c", "min=0;max=10")
	f.Add("desc;with;semi", "x", "format=uuid")

	f.Fuzz(func(t *testing.T, desc, enumSpec, extra string) {
		s := &Schema{
			Type:       "object",
			Properties: []Property{{Name: "field", Schema: &Schema{Type: "string"}}},
			Required:   []string{"field"},
		}
		applySchemaTag(s.Properties[0].Schema, "desc="+desc+";enum="+enumSpec+";"+extra)
		for _, d := range []Dialect{DialectNeutral, DialectAnthropic, DialectOpenAIStrict, DialectGemini} {
			raw, err := s.Lower(d)
			if err != nil {
				t.Fatalf("Lower(%d) error: %v", d, err)
			}
			if !json.Valid(raw) {
				t.Fatalf("Lower(%d) invalid JSON: %s", d, raw)
			}
		}
	})
}

func FuzzCanonicalJSON(f *testing.F) {
	f.Add([]byte(`{"b":1,"a":[3,2,{"z":"x"}]}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`invalid`))

	f.Fuzz(func(t *testing.T, data []byte) {
		out, err := CanonicalJSON(data)
		if err == nil && !json.Valid(out) {
			t.Fatalf("CanonicalJSON emitted invalid JSON: %q", out)
		}
	})
}
