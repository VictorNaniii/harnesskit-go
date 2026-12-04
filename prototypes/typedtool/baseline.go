package typedtool

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"sync"
)

// BaselineRegistry models the common naive pattern: per-turn RWMutex + map sort
// + runtime reflection schema inspection + map[string]any decoding.
type BaselineRegistry struct {
	mu    sync.RWMutex
	tools map[string]baselineTool
}

type baselineTool struct {
	name string
	desc string
	typ  reflect.Type
	fn   func(context.Context, map[string]any) (string, error)
}

// NewBaselineRegistry creates a baseline registry for comparison benchmarks.
func NewBaselineRegistry() *BaselineRegistry {
	return &BaselineRegistry{tools: make(map[string]baselineTool)}
}

// Register adds an untyped handler with runtime type reflection on every call.
func (r *BaselineRegistry) Register(name, desc string, sample any, fn func(context.Context, map[string]any) (string, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[name] = baselineTool{
		name: name,
		desc: desc,
		typ:  reflect.TypeOf(sample),
		fn:   fn,
	}
}

// ToolDefs rebuilds sorted tool definitions with runtime reflection on each turn.
func (r *BaselineRegistry) ToolDefs() []ToolDef {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for k := range r.tools {
		names = append(names, k)
	}
	sort.Strings(names)
	defs := make([]ToolDef, 0, len(names))
	for _, name := range names {
		t := r.tools[name]
		props := make(map[string]map[string]string)
		for i := range t.typ.NumField() {
			f := t.typ.Field(i)
			props[f.Name] = map[string]string{"type": f.Type.String()}
		}
		raw, _ := json.Marshal(map[string]any{
			"type":       "object",
			"properties": props,
		})
		defs = append(defs, ToolDef{Name: t.name, Description: t.desc, Parameters: raw})
	}
	return defs
}

// Dispatch unmarshals args into map[string]any before calling fn.
func (r *BaselineRegistry) Dispatch(ctx context.Context, name string, raw json.RawMessage) (string, error) {
	r.mu.RLock()
	t, ok := r.tools[name]
	r.mu.RUnlock()
	if !ok {
		return "", ErrInvalidArgs
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", err
	}
	return t.fn(ctx, m)
}
