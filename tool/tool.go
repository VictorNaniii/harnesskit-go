package tool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/VictorNaniii/harnesskit-go/model"
)

// EffectKind describes whether a tool only reads declared resources, mutates
// declared resources, or acts as a global barrier.
type EffectKind uint8

const (
	EffectBarrier EffectKind = iota // Fail-closed default for unclassified tools
	EffectRead
	EffectWrite
)

// ReplayPolicy governs durable crash recovery when a tool outcome is unknown.
type ReplayPolicy uint8

const (
	ReplayNever ReplayPolicy = iota
	ReplaySafe
)

// Tier distinguishes core tools included in the static prompt from deferred
// tools loaded on demand.
type Tier uint8

const (
	TierCore Tier = iota
	TierDeferred
)

// Result holds model-facing text, multimodal parts, error flag, and metadata.
type Result struct {
	Text    string
	Parts   []model.Part
	IsError bool
	Meta    map[string]string
}

// FatalError wraps non-recoverable infrastructure or policy failures that must
// abort the harness loop rather than being handed back to the model.
type FatalError struct {
	Err error
}

func (e *FatalError) Error() string {
	if e == nil || e.Err == nil {
		return "tool: fatal error"
	}
	return e.Err.Error()
}

func (e *FatalError) Unwrap() error { return e.Err }

// Fatal wraps err as a FatalError so IsFatal aborts the harness loop.
func Fatal(err error) error {
	if err == nil {
		return nil
	}
	return &FatalError{Err: err}
}

// IsFatal reports whether err is a context cancellation or a FatalError.
func IsFatal(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	_, ok := errors.AsType[*FatalError](err)
	return ok
}

type progressKey struct{}

// WithProgress attaches a progress callback to ctx for long-running tools.
func WithProgress(ctx context.Context, fn func(string)) context.Context {
	return context.WithValue(ctx, progressKey{}, fn)
}

// ReportProgress emits an intermediate status update when a progress listener
// is attached to ctx.
func ReportProgress(ctx context.Context, msg string) {
	if fn, ok := ctx.Value(progressKey{}).(func(string)); ok && fn != nil {
		fn(msg)
	}
}

// EffectSpec declares hierarchical read/write resource keys for hazard scheduling.
type EffectSpec struct {
	Kind   EffectKind
	Reads  func(raw json.RawMessage) []string
	Writes func(raw json.RawMessage) []string
}

// Option configures an Entry at registration time.
type Option func(*Entry)

// WithEffects declares hierarchical read/write resource keys for the tool.
func WithEffects(spec EffectSpec) Option {
	return func(e *Entry) {
		e.effect = spec
	}
}

// WithReplay configures crash-recovery replay policy.
func WithReplay(p ReplayPolicy) Option {
	return func(e *Entry) {
		e.replay = p
	}
}

// WithTier marks a tool as TierCore or TierDeferred.
func WithTier(t Tier) Option {
	return func(e *Entry) {
		e.tier = t
	}
}

// WithOnHeal attaches an observability callback invoked whenever HealArgs applies
// lossless repairs to raw tool input.
func WithOnHeal(fn func(toolName string, actions []HealAction)) Option {
	return func(e *Entry) {
		e.onHeal = fn
	}
}

// Entry is an immutable compiled tool descriptor erased from In/Out types.
type Entry struct {
	name     string
	desc     string
	schema   *Schema
	dialects [4]json.RawMessage
	effect   EffectSpec
	replay   ReplayPolicy
	tier     Tier
	onHeal   func(toolName string, actions []HealAction)
	execFn   func(ctx context.Context, raw json.RawMessage) (Result, error)
}

// Name returns the tool name.
func (e *Entry) Name() string { return e.name }

// Description returns the tool description.
func (e *Entry) Description() string { return e.desc }

// Tier returns TierCore or TierDeferred.
func (e *Entry) Tier() Tier { return e.tier }

// Replay returns the tool's ReplayPolicy.
func (e *Entry) Replay() ReplayPolicy { return e.replay }

// EffectKind returns the declared EffectKind (default EffectBarrier).
func (e *Entry) EffectKind() EffectKind { return e.effect.Kind }

// DialectSchema returns pre-compiled canonical JSON Schema bytes for d.
func (e *Entry) DialectSchema(d Dialect) json.RawMessage {
	if int(d) < len(e.dialects) {
		return e.dialects[d]
	}
	return e.dialects[DialectNeutral]
}

// Keys returns the read and write resource keys for raw.
// Unclassified tools fail closed to write-barrier "*".
func (e *Entry) Keys(raw json.RawMessage) (reads []string, writes []string) {
	switch e.effect.Kind {
	case EffectRead:
		if e.effect.Reads != nil {
			return e.effect.Reads(raw), nil
		}
		return []string{"*"}, nil
	case EffectWrite:
		var r, w []string
		if e.effect.Reads != nil {
			r = e.effect.Reads(raw)
		}
		if e.effect.Writes != nil {
			w = e.effect.Writes(raw)
		} else {
			w = []string{"*"}
		}
		return r, w
	default:
		return nil, []string{"*"}
	}
}

// Execute heals lossless JSON quirks (refusing truncated mutating payloads) and
// runs the underlying typed or raw handler.
func (e *Entry) Execute(ctx context.Context, raw json.RawMessage) (Result, error) {
	mode := HealReadOnly
	if e.effect.Kind != EffectRead {
		mode = HealMutating
	}
	healed, actions, err := HealArgs(raw, mode)
	if len(actions) > 0 && e.onHeal != nil {
		e.onHeal(e.name, actions)
	}
	if err != nil {
		return Result{Text: err.Error(), IsError: true}, err
	}
	res, err := e.execFn(ctx, healed)
	if err != nil {
		if IsFatal(err) {
			return res, err
		}
		if res.Text == "" {
			res.Text = err.Error()
		}
		res.IsError = true
		return res, nil
	}
	return res, nil
}

// New compiles a strongly-typed tool once at construction time.
func New[In, Out any](name, desc string, fn func(context.Context, In) (Out, error), opts ...Option) (*Entry, error) {
	schema, err := CompileSchema[In]()
	if err != nil {
		return nil, err
	}
	e := &Entry{
		name:   name,
		desc:   desc,
		schema: schema,
		effect: EffectSpec{Kind: EffectBarrier},
		replay: ReplayNever,
		tier:   TierCore,
		execFn: func(ctx context.Context, raw json.RawMessage) (Result, error) {
			var in In
			if len(bytes.TrimSpace(raw)) > 0 {
				dec := json.NewDecoder(bytes.NewReader(raw))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&in); err != nil {
					return Result{}, fmt.Errorf("invalid arguments for %s: %w", name, err)
				}
			}
			out, err := fn(ctx, in)
			if err != nil {
				return Result{}, err
			}
			return encodeOut(out)
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	if err := e.precompileDialects(); err != nil {
		return nil, err
	}
	return e, nil
}

// NewRaw constructs a tool with an explicit raw JSON Schema (such as dynamic MCP tools).
func NewRaw(name, desc string, rawSchema json.RawMessage, fn func(context.Context, json.RawMessage) (Result, error), opts ...Option) (*Entry, error) {
	e := &Entry{
		name:   name,
		desc:   desc,
		schema: &Schema{Raw: bytes.Clone(rawSchema)},
		effect: EffectSpec{Kind: EffectBarrier},
		replay: ReplayNever,
		tier:   TierCore,
		execFn: fn,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	if err := e.precompileDialects(); err != nil {
		return nil, err
	}
	return e, nil
}

func (e *Entry) precompileDialects() error {
	for _, d := range []Dialect{DialectNeutral, DialectAnthropic, DialectOpenAIStrict, DialectGemini} {
		b, err := e.schema.Lower(d)
		if err != nil {
			return err
		}
		e.dialects[d] = b
	}
	return nil
}

func encodeOut[Out any](out Out) (Result, error) {
	switch v := any(out).(type) {
	case Result:
		return v, nil
	case string:
		return Result{Text: v}, nil
	case []byte:
		return Result{Text: string(v)}, nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return Result{}, err
		}
		return Result{Text: string(b)}, nil
	}
}

// Manifest is an immutable, pre-sorted, content-hashed snapshot of compiled tools.
type Manifest struct {
	Hash    [32]byte
	entries []*Entry
	byName  map[string]*Entry
	specs   [4][]model.ToolSpec
}

// Get looks up a compiled tool in O(1) without locking.
func (m *Manifest) Get(name string) (*Entry, bool) {
	if m == nil {
		return nil, false
	}
	e, ok := m.byName[name]
	return e, ok
}

// Entries returns a copy of the sorted compiled entries slice.
func (m *Manifest) Entries() []*Entry {
	if m == nil {
		return nil
	}
	return append([]*Entry(nil), m.entries...)
}

// Specs returns the pre-sorted, pre-serialized model.ToolSpec slice for d with
// zero allocations on the hot path.
func (m *Manifest) Specs(d Dialect) []model.ToolSpec {
	if m == nil || int(d) >= len(m.specs) {
		return nil
	}
	return m.specs[d]
}

// Registry collects tools during setup and compiles them into an immutable Manifest.
type Registry struct {
	mu      sync.Mutex
	entries map[string]*Entry
}

// NewRegistry creates an empty tool Registry.
func NewRegistry() *Registry {
	return &Registry{entries: make(map[string]*Entry)}
}

// Register adds e to the Registry.
func (r *Registry) Register(e *Entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[e.name] = e
}

// Compile freezes all registered tools into a sorted, SHA-256 hashed Manifest.
func (r *Registry) Compile() *Manifest {
	r.mu.Lock()
	names := make([]string, 0, len(r.entries))
	for name := range r.entries {
		names = append(names, name)
	}
	sort.Strings(names)
	ordered := make([]*Entry, len(names))
	byName := make(map[string]*Entry, len(names))
	for i, name := range names {
		e := r.entries[name]
		ordered[i] = e
		byName[name] = e
	}
	r.mu.Unlock()

	m := &Manifest{
		entries: ordered,
		byName:  byName,
	}

	for _, d := range []Dialect{DialectNeutral, DialectAnthropic, DialectOpenAIStrict, DialectGemini} {
		specs := make([]model.ToolSpec, 0, len(ordered))
		for _, e := range ordered {
			if e.tier == TierDeferred {
				continue
			}
			specs = append(specs, model.ToolSpec{
				Name:        e.name,
				Description: e.desc,
				Parameters:  e.DialectSchema(d),
			})
		}
		m.specs[d] = specs
	}

	h := sha256.New()
	for _, e := range ordered {
		h.Write([]byte(e.name))
		h.Write([]byte{0})
		h.Write([]byte(e.desc))
		h.Write([]byte{0})
		h.Write(e.DialectSchema(DialectNeutral))
		h.Write([]byte{0})
	}
	copy(m.Hash[:], h.Sum(nil))
	return m
}
