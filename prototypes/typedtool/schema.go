package typedtool

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Dialect selects a provider-specific JSON Schema dialect during lowering.
type Dialect uint8

const (
	DialectNeutral Dialect = iota
	DialectAnthropic
	DialectOpenAIStrict
	DialectGemini
)

// SchemaProvider lets a custom input type supply its own neutral Schema AST
// without reflection.
type SchemaProvider interface {
	ToolSchema() *Schema
}

// Property represents a single ordered object property in a Schema AST.
type Property struct {
	Name   string
	Schema *Schema
}

// Schema is an immutable provider-neutral JSON Schema AST compiled once at
// tool registration time.
type Schema struct {
	Type                 string
	Format               string
	Description          string
	Enum                 []string
	Minimum              *float64
	Maximum              *float64
	Items                *Schema
	Properties           []Property
	Required             []string
	Nullable             bool
	AdditionalProperties *bool
	Defs                 map[string]*Schema
	Ref                  string
	Any                  bool
	Raw                  json.RawMessage
}

var (
	timeType       = reflect.TypeFor[time.Time]()
	rawMessageType = reflect.TypeFor[json.RawMessage]()
	bytesType      = reflect.TypeFor[[]byte]()
	providerIface  = reflect.TypeFor[SchemaProvider]()
)

// CompileSchema compiles a neutral Schema AST from T once using reflect.TypeFor
// and Go 1.26 Type.Fields().
func CompileSchema[T any]() (*Schema, error) {
	t := reflect.TypeFor[T]()
	defs := make(map[string]*Schema)
	visiting := make(map[reflect.Type]string)
	s, err := compileType(t, defs, visiting, 0)
	if err != nil {
		return nil, err
	}
	if len(defs) > 0 {
		s.Defs = defs
	}
	return s, nil
}

func compileType(t reflect.Type, defs map[string]*Schema, visiting map[reflect.Type]string, depth int) (*Schema, error) {
	if depth > 64 {
		return nil, fmt.Errorf("typedtool: schema nesting exceeded max depth for %s", t)
	}
	if t.Implements(providerIface) {
		v := reflect.Zero(t).Interface().(SchemaProvider)
		if t.Kind() == reflect.Pointer {
			v = reflect.New(t.Elem()).Interface().(SchemaProvider)
		}
		if s := v.ToolSchema(); s != nil {
			return s, nil
		}
	}
	if reflect.PointerTo(t).Implements(providerIface) {
		v := reflect.New(t).Interface().(SchemaProvider)
		if s := v.ToolSchema(); s != nil {
			return s, nil
		}
	}

	if t == rawMessageType {
		return &Schema{Any: true}, nil
	}
	if t == timeType {
		return &Schema{Type: "string", Format: "date-time"}, nil
	}
	if t == bytesType {
		return &Schema{Type: "string", Format: "byte"}, nil
	}

	if t.Kind() == reflect.Pointer {
		elem, err := compileType(t.Elem(), defs, visiting, depth+1)
		if err != nil {
			return nil, err
		}
		cloned := *elem
		cloned.Nullable = true
		return &cloned, nil
	}

	switch t.Kind() {
	case reflect.Bool:
		return &Schema{Type: "boolean"}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return &Schema{Type: "integer"}, nil
	case reflect.Float32, reflect.Float64:
		return &Schema{Type: "number"}, nil
	case reflect.String:
		return &Schema{Type: "string"}, nil
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return &Schema{Type: "string", Format: "byte"}, nil
		}
		itemSchema, err := compileType(t.Elem(), defs, visiting, depth+1)
		if err != nil {
			return nil, err
		}
		return &Schema{Type: "array", Items: itemSchema}, nil
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return nil, fmt.Errorf("typedtool: map keys must be strings, got %s", t.Key())
		}
		return &Schema{Type: "object"}, nil
	case reflect.Struct:
		return compileStruct(t, defs, visiting, depth)
	case reflect.Interface:
		return &Schema{Any: true}, nil
	default:
		return nil, fmt.Errorf("typedtool: unsupported type %s (%s)", t, t.Kind())
	}
}

func compileStruct(t reflect.Type, defs map[string]*Schema, visiting map[reflect.Type]string, depth int) (*Schema, error) {
	if defName, ok := visiting[t]; ok {
		return &Schema{Ref: "#/$defs/" + defName}, nil
	}

	defName := sanitizeDefName(t)
	visiting[t] = defName
	defer delete(visiting, t)

	var props []Property
	var req []string
	seen := make(map[string]int)

	if err := collectStructFields(t, defs, visiting, depth, &props, &req, seen); err != nil {
		return nil, err
	}

	out := &Schema{
		Type:       "object",
		Properties: props,
		Required:   req,
	}

	// If recursive references to this struct were emitted during traversal, store
	// the concrete definition in $defs so self-references resolve cleanly.
	if hasRefTo(out, "#/$defs/"+defName) {
		defs[defName] = out
		return &Schema{Ref: "#/$defs/" + defName}, nil
	}
	return out, nil
}

func collectStructFields(
	t reflect.Type,
	defs map[string]*Schema,
	visiting map[reflect.Type]string,
	depth int,
	props *[]Property,
	req *[]string,
	seen map[string]int,
) error {
	for sf := range t.Fields() {
		jsonName, omitempty, skip := parseJSONTag(sf)
		if skip {
			continue
		}
		if sf.Anonymous && sf.Tag.Get("json") == "" {
			ft := sf.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct && ft != timeType {
				if err := collectStructFields(ft, defs, visiting, depth+1, props, req, seen); err != nil {
					return err
				}
				continue
			}
		}
		if !sf.IsExported() {
			continue
		}

		fs, err := compileType(sf.Type, defs, visiting, depth+1)
		if err != nil {
			return fmt.Errorf("field %s: %w", sf.Name, err)
		}
		fieldSchema := *fs
		applySchemaTag(&fieldSchema, sf.Tag.Get("schema"))

		if idx, exists := seen[jsonName]; exists {
			(*props)[idx].Schema = &fieldSchema
		} else {
			seen[jsonName] = len(*props)
			*props = append(*props, Property{Name: jsonName, Schema: &fieldSchema})
		}
		if !omitempty && sf.Type.Kind() != reflect.Pointer && !slices.Contains(*req, jsonName) {
			*req = append(*req, jsonName)
		}
	}
	return nil
}

func hasRefTo(s *Schema, target string) bool {
	if s == nil {
		return false
	}
	if s.Ref == target {
		return true
	}
	if hasRefTo(s.Items, target) {
		return true
	}
	for _, p := range s.Properties {
		if hasRefTo(p.Schema, target) {
			return true
		}
	}
	return false
}

func sanitizeDefName(t reflect.Type) string {
	name := t.Name()
	if name == "" {
		return "AnonymousObject"
	}
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			return r
		}
		return '_'
	}, name)
}

func parseJSONTag(sf reflect.StructField) (name string, omitempty bool, skip bool) {
	tag := sf.Tag.Get("json")
	if tag == "-" {
		return "", false, true
	}
	if tag == "" {
		return sf.Name, false, false
	}
	parts := strings.Split(tag, ",")
	name = parts[0]
	if name == "" {
		name = sf.Name
	}
	for _, opt := range parts[1:] {
		if opt == "omitempty" || opt == "omitzero" {
			omitempty = true
		}
	}
	return name, omitempty, false
}

func applySchemaTag(s *Schema, tag string) {
	if tag == "" {
		return
	}
	// Semicolon separates directives so descriptions can contain commas.
	for part := range strings.SplitSeq(tag, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "desc", "description":
			s.Description = v
		case "enum":
			if v != "" {
				s.Enum = strings.Split(v, "|")
			}
		case "min":
			if n, err := strconv.ParseFloat(v, 64); err == nil {
				s.Minimum = &n
			}
		case "max":
			if n, err := strconv.ParseFloat(v, 64); err == nil {
				s.Maximum = &n
			}
		case "format":
			s.Format = v
		}
	}
}

// Lower renders this neutral Schema into canonical deterministic JSON for the
// target provider dialect.
func (s *Schema) Lower(d Dialect) (json.RawMessage, error) {
	if s == nil {
		return json.RawMessage(`{"type":"object"}`), nil
	}
	if len(s.Raw) > 0 {
		var buf bytes.Buffer
		if err := json.Compact(&buf, s.Raw); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}

	var buf bytes.Buffer
	if err := writeSchemaNode(&buf, s, d, s.Defs, 0); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeSchemaNode(buf *bytes.Buffer, s *Schema, d Dialect, rootDefs map[string]*Schema, depth int) error {
	if depth > 64 {
		return fmt.Errorf("typedtool: schema lowering depth exceeded")
	}
	if s.Any {
		buf.WriteString("{}")
		return nil
	}

	// Gemini's OpenAPI subset strips $defs/$ref; inline non-cyclic refs and keep
	// simple fallback on cycles.
	if s.Ref != "" {
		if d == DialectGemini {
			name, ok := strings.CutPrefix(s.Ref, "#/$defs/")
			if ok && rootDefs[name] != nil && depth < 4 {
				return writeSchemaNode(buf, rootDefs[name], d, rootDefs, depth+1)
			}
			buf.WriteString(`{"type":"object"}`)
			return nil
		}
		if d == DialectOpenAIStrict && s.Nullable {
			buf.WriteString(`{"anyOf":[{"$ref":`)
			writeJSONString(buf, s.Ref)
			buf.WriteString(`},{"type":"null"}]}`)
			return nil
		}
		buf.WriteString(`{"$ref":`)
		writeJSONString(buf, s.Ref)
		buf.WriteByte('}')
		return nil
	}

	buf.WriteByte('{')
	first := true
	writeField := func(key string) {
		if !first {
			buf.WriteByte(',')
		}
		first = false
		writeJSONString(buf, key)
		buf.WriteByte(':')
	}

	if s.Type != "" {
		writeField("type")
		if d == DialectOpenAIStrict && s.Nullable {
			buf.WriteByte('[')
			writeJSONString(buf, s.Type)
			buf.WriteString(`,"null"]`)
		} else {
			writeJSONString(buf, s.Type)
		}
	}
	if s.Format != "" && d != DialectGemini {
		writeField("format")
		writeJSONString(buf, s.Format)
	}
	if s.Description != "" {
		writeField("description")
		writeJSONString(buf, s.Description)
	}
	if len(s.Enum) > 0 {
		writeField("enum")
		buf.WriteByte('[')
		for i, ev := range s.Enum {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeJSONString(buf, ev)
		}
		buf.WriteByte(']')
	}
	if s.Minimum != nil {
		writeField("minimum")
		buf.WriteString(strconv.FormatFloat(*s.Minimum, 'g', -1, 64))
	}
	if s.Maximum != nil {
		writeField("maximum")
		buf.WriteString(strconv.FormatFloat(*s.Maximum, 'g', -1, 64))
	}
	if s.Items != nil {
		writeField("items")
		if err := writeSchemaNode(buf, s.Items, d, rootDefs, depth+1); err != nil {
			return err
		}
	}
	if s.Type == "object" {
		writeField("properties")
		buf.WriteByte('{')
		for i, p := range s.Properties {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeJSONString(buf, p.Name)
			buf.WriteByte(':')
			if err := writeSchemaNode(buf, p.Schema, d, rootDefs, depth+1); err != nil {
				return err
			}
		}
		buf.WriteByte('}')

		req := s.Required
		if d == DialectOpenAIStrict {
			// OpenAI strict mode requires every property in `required` and
			// `additionalProperties: false`.
			req = make([]string, len(s.Properties))
			for i, p := range s.Properties {
				req[i] = p.Name
			}
			writeField("additionalProperties")
			buf.WriteString("false")
		} else if s.AdditionalProperties != nil && d != DialectGemini {
			writeField("additionalProperties")
			if *s.AdditionalProperties {
				buf.WriteString("true")
			} else {
				buf.WriteString("false")
			}
		}

		if len(req) > 0 {
			writeField("required")
			buf.WriteByte('[')
			for i, r := range req {
				if i > 0 {
					buf.WriteByte(',')
				}
				writeJSONString(buf, r)
			}
			buf.WriteByte(']')
		}
	}

	if depth == 0 && len(s.Defs) > 0 && d != DialectGemini {
		names := make([]string, 0, len(s.Defs))
		for k := range s.Defs {
			names = append(names, k)
		}
		sort.Strings(names)
		writeField("$defs")
		buf.WriteByte('{')
		for i, k := range names {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeJSONString(buf, k)
			buf.WriteByte(':')
			if err := writeSchemaNode(buf, s.Defs[k], d, rootDefs, depth+1); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	}

	buf.WriteByte('}')
	return nil
}

func writeJSONString(buf *bytes.Buffer, s string) {
	b, _ := json.Marshal(s)
	buf.Write(b)
}
