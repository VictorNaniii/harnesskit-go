# HarnessKit guide for AI coding agents

This guide is for AI assistants that write Go code using HarnessKit
(`github.com/VictorNaniii/harnesskit-go`). It covers the mental model, the
core types with their real signatures, copy-paste recipes, and the rules that
are easy to get wrong. Every Go block in this file compiles against v0.2.0
(`go vet` clean); the offline ones were also run.

If you are changing the HarnessKit repository itself, read
[AGENTS.md](../AGENTS.md) instead.

## Facts

- Go 1.26 or newer. The code uses `iter.Seq2`, `errors.AsType`,
  `reflect.Type.Fields()`, `os.OpenRoot` and `sync.WaitGroup.Go`. Optional
  pointer fields such as `Temperature` can be set with `new(0.2)`.
- Root module: `github.com/VictorNaniii/harnesskit-go`, zero external
  dependencies.
- Optional sub-modules, each with its own `go.mod`:
  `github.com/VictorNaniii/harnesskit-go/contrib/otel` (OpenTelemetry) and
  `github.com/VictorNaniii/harnesskit-go/mcp` (MCP go-sdk).
- Pre-1.0: minor releases can break the API. Check
  [CHANGELOG.md](../CHANGELOG.md) when upgrading.
- API reference: https://pkg.go.dev/github.com/VictorNaniii/harnesskit-go

```sh
go get github.com/VictorNaniii/harnesskit-go@v0.2.0
go get github.com/VictorNaniii/harnesskit-go/contrib/otel@v0.2.0   # optional
go get github.com/VictorNaniii/harnesskit-go/mcp@v0.2.0            # optional
```

## Mental model

An agent run is a loop: compile the conversation into a request, stream one
model response, run any tool calls it asked for, append the results, repeat
until the model answers without tool calls.

- A **provider** (`model.Provider`) turns a `*model.Request` into a lazy,
  single-pass stream of `model.StreamEvent`. Anthropic, OpenAI and Gemini
  clients ship in `provider/*`; anything with a `Stream` method works.
- **Tools** (`tool.Entry`) are typed Go functions with a JSON Schema compiled
  once. A `tool.Registry` freezes them into an immutable `tool.Manifest`.
- Each tool declares **effects** (which resource keys it reads or writes). The
  scheduler (`toolexec.Scheduler`) runs non-conflicting calls in parallel and
  serializes conflicting ones. Undeclared tools are barriers.
- The **session** (`session.Tree`) is an append-only, branchable transcript of
  turn groups, optionally persisted as JSONL.
- The **prompt compiler** (`prompt.Compiler`) projects the tree into messages
  while keeping the cached prefix byte-stable: large tool outputs are
  offloaded to an artifact store, old observations are masked in batches.
- The **ledger** (`budget.Ledger`) prices every call and enforces soft and
  hard limits.
- The **runner** (`harness.Runner`) wires all of the above. Every field of
  `harness.Config` except `Model` has a default, so the smallest runner is
  `harness.New(provider, harness.Config{Model: "..."})`.

Each package also works on its own; you do not have to use the runner.

## Packages

| Import path (under `github.com/VictorNaniii/harnesskit-go/`) | Use it for |
|---|---|
| `model` | `Provider` interface, `Request`/`Response`/`Message`/`Part`, `StreamEvent`, `Usage`, `Collect`, `SSEReader`, `APIError`, `IsRetryable` |
| `tool` | `New[In, Out]`, `NewRaw`, `Registry`, `Manifest`, `EffectSpec`, `ReplayPolicy`, `Tier`, `Dialect`, `HealArgs`, `CanonicalJSON`, `CanonicalFileKey`, `Fatal`, artifact recovery tools |
| `toolexec` | `Scheduler` (hazard-aware parallel execution), `EpochCache` (read dedup), `LoopDetector` |
| `budget` | `Ledger` with parent/child rollups, `Envelope` limits, `PriceSchedule` presets, `EstimateCost` |
| `session` | `Tree` (branches, forks, steers, checkpoints), `JSONLStore`, `MemArtifactStore`, `DiskArtifactStore`, `StateKey[T]` |
| `prompt` | `Compiler` (4-stage, cache-preserving), `TokenEstimator`, `CompactionPolicy` |
| `harness` | `Runner` (`Run`, `Stream`), `Config`, `RunInput`, `RunResult`, `Hooks`, `Observer`, `SlogObserver`, `WorkerPool` |
| `harnesstest` | `ScriptedProvider`, `FuncProvider`, `AssertPrefixStable`, `CacheOracle` |
| `cascade` | `Router`: a `model.Provider` that tries a weak model, verifies, and escalates to a strong one while protecting a warm cache |
| `provider/anthropic` | Messages API client (`cache_control`, extended thinking) |
| `provider/openai` | Responses API (default) and Chat Completions client |
| `provider/gemini` | `streamGenerateContent?alt=sse` client |
| `contrib/otel` (sub-module) | `harness.Observer` that emits OpenTelemetry spans and metrics |
| `mcp` (sub-module) | Bridges MCP server tools into a `tool.Registry` |

## Core types

The blocks in this section are excerpts of exported declarations (from
`go doc`), not runnable code.

### model

```text
type Provider interface {
    Stream(ctx context.Context, req *Request) iter.Seq2[StreamEvent, error]
}

func Collect(ctx context.Context, p Provider, req *Request) (*Response, error)

type Request struct {
    Model        string
    System       []SystemPart        // SystemPart{Text string; CacheBreakpoint bool}
    Messages     []Message
    Tools        []ToolSpec          // ToolSpec{Name, Description string; Parameters json.RawMessage}
    Breakpoints  []int               // message indices for cache breakpoints
    Temperature  *float64
    MaxTokens    *int
    TopP         *float64
    ExtraHeaders map[string]string
    ExtraBody    map[string]json.RawMessage
}

type Response struct {
    Message    Message
    ToolCalls  []ToolCall            // ToolCall{ID, Name string; Input json.RawMessage}
    Usage      Usage
    StopReason StopReason            // StopEndTurn, StopToolUse, StopMaxTokens, StopRefusal, StopError
}

type Message struct {
    Role  Role                       // RoleSystem, RoleUser, RoleAssistant
    Parts []Part
}

type Part struct {
    Kind       PartKind              // PartText, PartThinking, PartToolUse, PartToolResult, PartImage
    Text       string
    Thinking   *ThinkingPart         // ThinkingPart{Provider ProviderID; Model, Text, Signature string}
    ToolCallID string
    ToolName   string
    ToolInput  json.RawMessage
    IsError    bool
    MimeType   string
    Data       []byte
    ArtifactID string
    Protected  bool
}

type StreamEvent struct {
    Kind       EventKind             // EventTextDelta, EventThinkingDelta, EventToolCallStart,
                                     // EventToolCallDelta, EventToolCallDone, EventUsage, EventDone
    Text       string
    Thinking   *ThinkingPart
    ToolCallID string
    ToolName   string
    ArgsDelta  string
    ToolCall   *ToolCall
    Usage      *Usage
    StopReason StopReason
}

type Usage struct {
    InputTokens        int           // uncached input only
    OutputTokens       int           // visible output only, excludes ReasoningTokens
    CacheWrite5mTokens int
    CacheWrite1hTokens int
    CacheReadTokens    int
    ReasoningTokens    int
}
func (u *Usage) Add(u2 Usage)
func (u Usage) TotalInputTokens() int  // Input + CacheWrite5m + CacheWrite1h + CacheRead

type ProviderID string                 // ProviderAnthropic, ProviderOpenAI, ProviderGemini
type APIError struct { StatusCode int; Code, Message string; RetryAfter time.Duration; Temporary bool }
func IsRetryable(err error) bool
```

A provider, a raw stream loop, `model.Collect`, and `Runner.Stream` in one
runnable program:

```go
package main

import (
	"context"
	"fmt"
	"iter"
	"log"

	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/model"
)

// echoProvider is a complete model.Provider. Real providers do their network
// I/O inside the returned closure, never before it.
type echoProvider struct{}

func (echoProvider) Stream(ctx context.Context, req *model.Request) iter.Seq2[model.StreamEvent, error] {
	return func(yield func(model.StreamEvent, error) bool) {
		last := req.Messages[len(req.Messages)-1]
		if !yield(model.StreamEvent{Kind: model.EventTextDelta, Text: "echo: " + last.Parts[0].Text}, nil) {
			return // consumer stopped; release resources and return
		}
		yield(model.StreamEvent{
			Kind:       model.EventDone,
			StopReason: model.StopEndTurn,
			Usage:      &model.Usage{InputTokens: 10, OutputTokens: 3},
		}, nil)
	}
}

func main() {
	ctx := context.Background()
	req := &model.Request{
		Model: "demo",
		Messages: []model.Message{
			{Role: model.RoleUser, Parts: []model.Part{{Kind: model.PartText, Text: "hi"}}},
		},
	}

	// Option 1: iterate the raw stream (single pass; call Stream again to retry).
	for ev, err := range (echoProvider{}).Stream(ctx, req) {
		if err != nil {
			log.Fatal(err)
		}
		if ev.Kind == model.EventTextDelta {
			fmt.Print(ev.Text)
		}
	}
	fmt.Println()

	// Option 2: collect into a model.Response.
	resp, err := model.Collect(ctx, echoProvider{}, req)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(resp.Message.Parts[0].Text, resp.StopReason, resp.Usage.OutputTokens)

	// Option 3: stream harness events from a full agent run.
	r := harness.New(echoProvider{}, harness.Config{Model: "demo"})
	for ev, err := range r.Stream(ctx, harness.RunInput{Prompt: "ping"}) {
		if err != nil {
			log.Fatal(err)
		}
		switch ev.Kind {
		case harness.EventModelEvent:
			if ev.Model.Kind == model.EventTextDelta {
				fmt.Print(ev.Model.Text)
			}
		case harness.EventToolStart:
			fmt.Println("\ntool:", ev.ToolCall.Name)
		case harness.EventDone:
			fmt.Printf("\ndone in %d turn(s)\n", ev.Result.Turns)
		}
	}
}
```

### tool

```text
func New[In, Out any](name, desc string, fn func(context.Context, In) (Out, error), opts ...Option) (*Entry, error)
func NewRaw(name, desc string, rawSchema json.RawMessage,
    fn func(context.Context, json.RawMessage) (Result, error), opts ...Option) (*Entry, error)

type Result struct {
    Text    string
    Parts   []model.Part
    IsError bool
    Meta    map[string]string
}

type EffectSpec struct {
    Kind   EffectKind                          // EffectBarrier (zero value, default), EffectRead, EffectWrite
    Reads  func(raw json.RawMessage) []string  // resource keys read for these arguments
    Writes func(raw json.RawMessage) []string  // resource keys written
}

func WithEffects(spec EffectSpec) Option
func WithReplay(p ReplayPolicy) Option         // ReplayNever (default), ReplaySafe
func WithTier(t Tier) Option                   // TierCore (default), TierDeferred
func WithOnHeal(fn func(toolName string, actions []HealAction)) Option

func NewRegistry() *Registry
func (r *Registry) Register(e *Entry)          // same name replaces the earlier entry
func (r *Registry) Compile() *Manifest         // sorted by name, SHA-256 in Manifest.Hash
func (m *Manifest) Specs(d Dialect) []model.ToolSpec
func (m *Manifest) Get(name string) (*Entry, bool)
func (e *Entry) Execute(ctx context.Context, raw json.RawMessage) (Result, error)

type Dialect uint8   // DialectNeutral, DialectAnthropic, DialectOpenAIStrict, DialectGemini

func Fatal(err error) error                    // abort the run instead of reporting to the model
func CanonicalFileKey(workspaceRoot, rawPath string) string
func RegisterArtifactTools(reg *Registry, store ArtifactReader) error  // artifact_slice, artifact_grep
```

Notes on `tool.New`:

- The input schema is reflected from `In` once. Field names come from `json`
  tags. Fields tagged `omitempty`/`omitzero` and pointer fields are
  optional; all others are required.
  Add details with a `schema` tag: `schema:"desc=...;enum=a|b|c;min=0;max=10;format=uri"`.
  A type can supply its own schema by implementing `tool.SchemaProvider`.
- Arguments are decoded with `DisallowUnknownFields`.
- `Out` is encoded as: `tool.Result` as is, `string` and `[]byte` as text,
  anything else as JSON.
- A returned error becomes an error result sent back to the model
  (`Result.IsError`), and the run continues. Wrap it with `tool.Fatal` to stop
  the run with that error instead. Panics are recovered by the scheduler.

Effects and resource keys:

- `EffectRead` calls run in parallel with each other. A write conflicts with
  any read or write of an overlapping key. `"*"` overlaps everything; a key
  ending in `/` overlaps every key under it.
- `EffectRead` with nil `Reads` reads `"*"`. `EffectWrite` with nil `Writes`
  writes `"*"` (a barrier).
- For files, build keys with `tool.CanonicalFileKey(workspace, path)` so
  symlinks and relative paths map to the same key.
- Results come back in the model's call order, whatever order they ran in.

`ReplayPolicy` is metadata for your own crash-recovery code (read it with
`Entry.Replay()`); the runner does not re-execute tools on its own. Mark a tool
`ReplaySafe` only when running it twice is harmless.

`TierDeferred` tools are left out of `Manifest.Specs` (the model does not see
them in the tool list) but are still found by `Manifest.Get` and executed if
called.

A tool with a hand-written schema (`NewRaw`):

```go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"

	"github.com/VictorNaniii/harnesskit-go/tool"
)

func main() {
	schema := json.RawMessage(`{
		"type": "object",
		"properties": {"query": {"type": "string", "description": "Search text"}},
		"required": ["query"]
	}`)
	search, err := tool.NewRaw("search", "Search the index", schema,
		func(_ context.Context, raw json.RawMessage) (tool.Result, error) {
			var in struct {
				Query string `json:"query"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return tool.Result{}, err
			}
			return tool.Result{Text: "results for " + in.Query}, nil
		},
		tool.WithEffects(tool.EffectSpec{
			Kind:  tool.EffectRead,
			Reads: func(json.RawMessage) []string { return []string{"index:main"} },
		}),
	)
	if err != nil {
		log.Fatal(err)
	}

	reg := tool.NewRegistry()
	reg.Register(search)
	m := reg.Compile() // immutable, sorted, hashed (m.Hash)

	specs := m.Specs(tool.DialectAnthropic) // []model.ToolSpec, what the provider sees
	fmt.Println(len(specs), specs[0].Name)

	e, _ := m.Get("search")
	res, err := e.Execute(context.Background(), json.RawMessage(`{"query":"go iterators"}`))
	fmt.Println(res.Text, res.IsError, err)
}
```

### harness

```text
func New(p model.Provider, cfg Config) *Runner
func (r *Runner) Run(ctx context.Context, in RunInput) (*RunResult, error)
func (r *Runner) Stream(ctx context.Context, in RunInput) iter.Seq2[Event, error]

type Config struct {
    Model        string
    Dialect      tool.Dialect             // zero value is DialectNeutral: set it to match the provider
    Manifest     *tool.Manifest
    System       []model.SystemPart
    StaticPrefix []model.Message          // stable messages placed before the history
    Tree         *session.Tree            // default: session.NewTree("main", "")
    Artifacts    session.ArtifactStore    // default: session.NewMemArtifactStore()
    Compiler     *prompt.Compiler         // default: PolicyIngestOffloadWatermarkMasking, TargetProvider anthropic
    Scheduler    *toolexec.Scheduler      // default: &toolexec.Scheduler{MaxConcurrency: 4}
    Ledger       *budget.Ledger           // default: no limits
    Pricing      budget.PriceSchedule     // zero value prices everything at $0
    LoopDetector *toolexec.LoopDetector   // nil disables loop detection
    Hooks        Hooks
    Observer     Observer
    MaxTurns     int                      // default 16
    Branch       string                   // default "main"
    ScopeID      string                   // cache scope for EpochCache
    IsSubagent   bool                     // sub-agents do not reset the shared EpochCache per prompt
    Temperature  *float64
    MaxTokens    *int
    AllowRepeat  map[string]bool          // tool name -> exempt from repeat detection
    CachePolicy  map[string]toolexec.CachePolicy
    Freshness    map[string]toolexec.FreshnessFn
}

type RunInput struct {
    Prompt       string                   // appended to the branch as a user turn (may be empty)
    Branch       string                   // default Config.Branch
    VolatileTail []model.Message          // per-call messages after the history; never cached
}

type RunResult struct {
    FinalText    string
    Turns        int
    LLMCalls     int
    Usage        model.Usage
    CostUSD      float64
    BudgetStatus budget.Status
    LoopBroken   bool
    PrefixHashes [4][32]byte
    StopReason   model.StopReason
}

type Hooks struct {
    BeforeModel     func(ctx context.Context, req *model.Request, compiled *prompt.CompiledRequest) error
    AfterModel      func(ctx context.Context, resp *model.Response)
    BeforeTool      func(ctx context.Context, call model.ToolCall, resp *model.Response) (blockReason string)
    AfterTool       func(ctx context.Context, call model.ToolCall, res toolexec.Result, resp *model.Response)
    PostMutateCheck func(ctx context.Context, call model.ToolCall, res toolexec.Result) (extraObservation string)
}

type Observer interface { OnEvent(ctx context.Context, ev Event) }
func SlogObserver(logger *slog.Logger) Observer

// Event.Kind: EventTurnStart, EventModelEvent, EventToolStart, EventToolResult,
// EventBudgetSoftLimit, EventLoopNudge, EventLoopBreak, EventTurnEnd, EventDone
```

Runner behavior worth knowing:

- `Run` drains `Stream` and returns the `RunResult` from `EventDone`. On error
  it returns a nil `*RunResult`, so check `err` first.
- Reaching `MaxTurns` is not an error: `Run` returns a result whose
  `StopReason` is usually `model.StopToolUse` and whose `FinalText` is empty.
- `BeforeModel` returning an error aborts the run. `BeforeTool` returning a
  non-empty string blocks that call; the string goes to the model as an error
  result. `PostMutateCheck` output is appended to a successful tool result.
- Calls to unknown tool names produce an error result, not a Go error.
- Breaking out of a `Stream` loop stops the provider stream and releases its
  resources.

### budget

```text
func NewLedger(env Envelope) *Ledger
func (l *Ledger) Record(u model.Usage, s PriceSchedule) (Status, error)  // *BudgetError at a hard limit
func (l *Ledger) Check() Status                                           // StatusOK, StatusSoftLimit, StatusHardLimit
func (l *Ledger) Snapshot() Snapshot
func (l *Ledger) Child(name string) *Ledger
func IsExceeded(err error) bool
func EstimateCost(u model.Usage, s PriceSchedule) CostBreakdown

type Envelope struct {                 // zero fields mean "no limit"
    SoftLimitUSD    float64
    HardLimitUSD    float64
    MaxInputTokens  int                // compared with Usage.TotalInputTokens()
    MaxOutputTokens int                // compared with OutputTokens + ReasoningTokens
    MaxCalls        int
}

type PriceSchedule struct {
    Name                   string
    InputPerMTok           float64
    OutputPerMTok          float64
    CacheWrite5mMult       float64     // multiplier on InputPerMTok
    CacheWrite1hMult       float64
    CacheReadMult          float64
    ReasoningOutputPerMTok float64     // 0 means OutputPerMTok
}
// Presets: AnthropicSonnet, AnthropicHaiku, OpenAIGPT5, GeminiPro, GeminiFlash, FreeLocal.
// They are reference values; override them when prices change.
```

### session

```text
func NewTree(mainBranch, initialPhase string, opts ...TreeOption) *Tree   // WithStore(s), WithClock(fn)
func LoadTree(ctx context.Context, store Store, opts ...TreeOption) (*Tree, error)
func OpenJSONLStore(path string) (*JSONLStore, error)
func (t *Tree) AppendGroup(ctx context.Context, branch string, g TurnGroup) (string, error)
func (t *Tree) Fork(ctx context.Context, newBranch, ancestorID, phase string) error
func (t *Tree) Groups(branch string) []TurnGroup
func (t *Tree) Head(branch string) string
func (t *Tree) EnqueueSteer(ctx context.Context, branch, text string) (Steer, error)
func (t *Tree) SetPhase(ctx context.Context, branch, phase string) error
func (t *Tree) CommitCheckpoint(ctx context.Context, branch, summary string) error

type TurnGroup struct { ID string; Messages []model.Message }  // never split during compaction

type ArtifactStore interface {
    Put(ctx context.Context, data []byte) (ArtifactMeta, error)
    Get(ctx context.Context, id string) ([]byte, error)
    Stat(ctx context.Context, id string) (ArtifactMeta, error)
}
func NewMemArtifactStore() *MemArtifactStore
func OpenDiskArtifactStore(dir string) (*DiskArtifactStore, error)   // confined with os.OpenRoot

func NewStateKey[T any](name string) StateKey[T]
func SetState[T any](t *Tree, branch string, key StateKey[T], val T)  // in memory only
func GetState[T any](t *Tree, branch string, key StateKey[T]) (T, bool)
```

`EnqueueSteer` queues a message that the runner injects into the next model
call on that branch (as `[steer] ...`) and acknowledges once it is delivered.
`harness.WorkerPool.Submit` uses this to report background job results.

### prompt

```text
func NewCompiler(cfg Config, store session.ArtifactStore, est *TokenEstimator) *Compiler
func (c *Compiler) CompileBranch(ctx context.Context, tree *session.Tree, branch string,
    staticPrefix, volatileTail []model.Message) (*CompiledRequest, error)

type Config struct {
    Policy                 CompactionPolicy  // PolicyUnmanaged, PolicyNaiveSlidingWindow,
                                             // PolicyWatermarkMasking, PolicyIngestOffloadWatermarkMasking
    TargetProvider         model.ProviderID  // default anthropic; thinking parts from other providers are dropped
    TargetModel            string
    OffloadThresholdBytes  int               // default 16 KiB
    WindowTokens           int               // default 32000
    HighWaterRatio         float64           // default 0.75
    LowWaterRatio          float64           // default 0.35
    HardCeilingRatio       float64           // default 0.90
    KeepRecentGroups       int               // default 4
    CacheWriteMult         float64           // default 1.25
    CacheReadMult          float64           // default 0.10
    ExpectedRemainingTurns int               // default 8
}
```

`CompiledRequest.PrefixHashes` holds SHA-256 hashes of four nested prefix
tiers: `[0]` static prefix, `[1]` plus checkpoint, `[2]` plus active tail,
`[3]` full request.

### harnesstest

```text
func NewScriptedProvider(steps ...ScriptedStep) *ScriptedProvider
func (p *ScriptedProvider) Seen() []*model.Request   // every request received
func (p *ScriptedProvider) ClosedCount() int

type ScriptedStep struct {
    Thinking       *model.ThinkingPart
    Text           string
    ToolCalls      []model.ToolCall
    Usage          *model.Usage
    StopReason     model.StopReason
    Err            error
    ErrAfterEvents int   // with Err: yield this many events, then fail
    ChunkSize      int   // split text and tool arguments into deltas of this size
}

type FuncProvider func(ctx context.Context, req *model.Request) iter.Seq2[model.StreamEvent, error]
func AssertPrefixStable(t testing.TB, before, after *prompt.CompiledRequest, tier int)
```

After the scripted steps run out, `ScriptedProvider` answers `"done"` with
`StopEndTurn`.

### cascade

```text
func New(cfg Config) *Router          // *Router implements model.Provider
type Config struct {
    Weak, Strong               model.Provider
    WeakModel, StrongModel     string
    WeakPricing, StrongPricing budget.PriceSchedule
    Verifier                   Verifier   // func(ctx, req, resp) (ok bool, reason string)
    Estimator                  *prompt.TokenEstimator
    WarmPrefixThreshold        int
    ExpectedOutputTokens       int
    MonotonicSticky            bool
    EscalateOnError            bool
    OnDecision                 func(Decision)
}
func (r *Router) Stats() Stats
```

The router keeps a long thread on the strong model once its cache is warm,
because moving a warm prefix to a cheaper model pays a full cache write. See
`cascade.ShouldStayWarm` and `cascade.MidThreadSwitchCost` for the math.

### Providers

All three share the same shape:

```text
func New(apiKey string, opts ...func(*Config)) *Client
func NewWithConfig(cfg Config) *Client
func (c *Client) Stream(ctx context.Context, req *model.Request) iter.Seq2[model.StreamEvent, error]
```

Common `Config` fields: `APIKey`, `BaseURL`, `HTTPClient`,
`ResponseHeaderTimeout` (default 30s), `StreamIdleTimeout` (default 60s),
`MaxRetries` (0 means the default of 2, negative disables), `BaseBackoff`
(default 250ms), `MaxEventBytes`. Provider-specific fields:

- `anthropic.Config`: `APIVersion`, `CacheTTL` (`""`, `"5m"`, `"1h"`),
  `ThinkingBudgetTokens`. `DefaultMaxTokens` (4096) applies when
  `Request.MaxTokens` is unset.
- `openai.Config`: `Organization`, `WireAPI` (`openai.APIResponses` default,
  `openai.APIChatCompletions`), `PromptCacheKey`, `ReasoningEffort`,
  `StrictTools`.
- `gemini.Config`: `CachedContent`, `ThinkingBudget`. The API key is sent in
  the `x-goog-api-key` header.

Point `BaseURL` at an `httptest.Server` or any compatible endpoint (for
example a local OpenAI-compatible server with `budget.FreeLocal` pricing).

## Recipes

### 1. Minimal agent with a tool

```go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/VictorNaniii/harnesskit-go/budget"
	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/provider/anthropic"
	"github.com/VictorNaniii/harnesskit-go/tool"
)

type clockArgs struct {
	Zone string `json:"zone" schema:"desc=IANA time zone, for example Europe/Berlin"`
}

func main() {
	ctx := context.Background()

	clock, err := tool.New("current_time", "Return the current time in a time zone",
		func(_ context.Context, in clockArgs) (string, error) {
			loc, err := time.LoadLocation(in.Zone)
			if err != nil {
				return "", err // non-fatal: sent back to the model as an error result
			}
			return time.Now().In(loc).Format(time.RFC3339), nil
		},
		tool.WithEffects(tool.EffectSpec{
			Kind:  tool.EffectRead,
			Reads: func(json.RawMessage) []string { return []string{"clock"} },
		}),
		tool.WithReplay(tool.ReplaySafe),
	)
	if err != nil {
		log.Fatal(err)
	}

	reg := tool.NewRegistry()
	reg.Register(clock)

	runner := harness.New(anthropic.New(os.Getenv("ANTHROPIC_API_KEY")), harness.Config{
		Model:    "claude-sonnet-4-5",
		Dialect:  tool.DialectAnthropic,
		Manifest: reg.Compile(),
		System:   []model.SystemPart{{Text: "You are a concise assistant.", CacheBreakpoint: true}},
		Pricing:  budget.AnthropicSonnet,
	})

	res, err := runner.Run(ctx, harness.RunInput{Prompt: "What time is it in Tokyo?"})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s\n(turns=%d calls=%d cost=$%.4f)\n", res.FinalText, res.Turns, res.LLMCalls, res.CostUSD)
}
```

### 2. Offline tests with ScriptedProvider

No network, no API key. `Seen()` returns every request the runner sent, so
you can assert on what the model would have received.

```go
package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/harnesstest"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/tool"
)

type addArgs struct {
	A int `json:"a"`
	B int `json:"b"`
}

func TestAgentUsesTool(t *testing.T) {
	add, err := tool.New("add", "Add two integers",
		func(_ context.Context, in addArgs) (int, error) { return in.A + in.B, nil },
		tool.WithEffects(tool.EffectSpec{Kind: tool.EffectRead}),
	)
	if err != nil {
		t.Fatal(err)
	}
	reg := tool.NewRegistry()
	reg.Register(add)

	// Turn 1: the "model" calls the tool. Turn 2: it answers.
	p := harnesstest.NewScriptedProvider(
		harnesstest.ScriptedStep{
			ToolCalls: []model.ToolCall{{ID: "call_1", Name: "add", Input: json.RawMessage(`{"a":2,"b":40}`)}},
			Usage:     &model.Usage{InputTokens: 200, OutputTokens: 20},
		},
		harnesstest.ScriptedStep{Text: "The sum is 42.", ChunkSize: 4},
	)

	r := harness.New(p, harness.Config{
		Model:    "test-model",
		Dialect:  tool.DialectAnthropic,
		Manifest: reg.Compile(),
	})
	res, err := r.Run(context.Background(), harness.RunInput{Prompt: "Add 2 and 40"})
	if err != nil {
		t.Fatal(err)
	}
	if res.FinalText != "The sum is 42." || res.LLMCalls != 2 {
		t.Fatalf("got %q after %d calls", res.FinalText, res.LLMCalls)
	}

	// The second request must carry the tool result back to the model.
	seen := p.Seen()
	var found bool
	for _, m := range seen[1].Messages {
		for _, part := range m.Parts {
			if part.Kind == model.PartToolResult && part.ToolCallID == "call_1" {
				found = strings.TrimSpace(part.Text) == "42"
			}
		}
	}
	if !found {
		t.Fatal("tool result not sent to the model")
	}
}
```

Guarding the prompt-cache prefix in a test:

```go
package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/harnesstest"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/prompt"
	"github.com/VictorNaniii/harnesskit-go/tool"
)

func TestPrefixStaysCacheable(t *testing.T) {
	echo, err := tool.New("echo", "Echo text",
		func(_ context.Context, in struct {
			Text string `json:"text"`
		}) (string, error) {
			return in.Text, nil
		},
		tool.WithEffects(tool.EffectSpec{Kind: tool.EffectRead}),
	)
	if err != nil {
		t.Fatal(err)
	}
	reg := tool.NewRegistry()
	reg.Register(echo)

	var compiled []*prompt.CompiledRequest
	p := harnesstest.NewScriptedProvider(
		harnesstest.ScriptedStep{ToolCalls: []model.ToolCall{{ID: "c1", Name: "echo", Input: json.RawMessage(`{"text":"x"}`)}}},
		harnesstest.ScriptedStep{Text: "done"},
	)
	r := harness.New(p, harness.Config{
		Model:    "test-model",
		Dialect:  tool.DialectAnthropic,
		Manifest: reg.Compile(),
		StaticPrefix: []model.Message{
			{Role: model.RoleUser, Parts: []model.Part{{Kind: model.PartText, Text: "Project rules: ..."}}},
		},
		Hooks: harness.Hooks{
			BeforeModel: func(_ context.Context, _ *model.Request, c *prompt.CompiledRequest) error {
				compiled = append(compiled, c)
				return nil
			},
		},
	})
	if _, err := r.Run(context.Background(), harness.RunInput{Prompt: "go"}); err != nil {
		t.Fatal(err)
	}
	// Tier 0 is the static prefix; it must be byte-identical across turns.
	harnesstest.AssertPrefixStable(t, compiled[0], compiled[1], 0)
}
```

### 3. Budget limits

```go
package main

import (
	"context"
	"fmt"

	"github.com/VictorNaniii/harnesskit-go/budget"
	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/harnesstest"
	"github.com/VictorNaniii/harnesskit-go/model"
)

func main() {
	ctx := context.Background()
	ledger := budget.NewLedger(budget.Envelope{
		SoftLimitUSD: 0.50, // from here on the runner asks the model to finish concisely
		HardLimitUSD: 1.00, // at or above this, Run returns a *budget.BudgetError
		MaxCalls:     20,
	})

	// Offline stand-in for a real provider: one expensive turn.
	p := harnesstest.NewScriptedProvider(harnesstest.ScriptedStep{
		Text:  "partial answer",
		Usage: &model.Usage{InputTokens: 400_000, OutputTokens: 10_000},
	})

	r := harness.New(p, harness.Config{
		Model:   "claude-sonnet-4-5",
		Ledger:  ledger,
		Pricing: budget.AnthropicSonnet, // must match the model you call
	})
	res, err := r.Run(ctx, harness.RunInput{Prompt: "Summarize the repo"})
	switch {
	case budget.IsExceeded(err):
		fmt.Println("hard limit:", err, "result is nil:", res == nil)
	case err != nil:
		fmt.Println("error:", err)
	default:
		fmt.Printf("ok: %s cost=$%.2f\n", res.FinalText, res.CostUSD)
	}

	snap := ledger.Snapshot()
	fmt.Printf("calls=%d status=%s total=$%.2f input=$%.2f output=$%.2f\n",
		snap.Calls, snap.Status, snap.Cost.TotalUSD, snap.Cost.InputUSD, snap.Cost.OutputUSD)
}

// newSubagent gives a sub-agent its own child ledger. Child spend rolls up into
// the parent, and the parent's envelope still applies (Check consults it).
func newSubagent(p model.Provider, parent *budget.Ledger, name string) *harness.Runner {
	return harness.New(p, harness.Config{
		Model:      "claude-haiku-4-5",
		Ledger:     parent.Child(name),
		Pricing:    budget.AnthropicHaiku,
		IsSubagent: true,
	})
}
```

The runner also checks `Ledger.Check()` before each turn: at the soft limit it
emits `EventBudgetSoftLimit` once and adds a "finish concisely" note to the
volatile tail; at the hard limit it stops with a `*budget.BudgetError`.

### 4. Switching providers

```go
package main

import (
	"fmt"
	"os"

	"github.com/VictorNaniii/harnesskit-go/budget"
	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/prompt"
	"github.com/VictorNaniii/harnesskit-go/provider/anthropic"
	"github.com/VictorNaniii/harnesskit-go/provider/gemini"
	"github.com/VictorNaniii/harnesskit-go/provider/openai"
	"github.com/VictorNaniii/harnesskit-go/session"
	"github.com/VictorNaniii/harnesskit-go/tool"
)

// newRunner builds a Runner for one provider. The four provider-specific
// settings are: the client, Config.Dialect (tool schema flavor), Config.Pricing
// (budget math), and the prompt Compiler's TargetProvider (which thinking
// blocks are kept when history is replayed).
func newRunner(name string, reg *tool.Registry) (*harness.Runner, error) {
	var (
		p       model.Provider
		modelID string
		dialect tool.Dialect
		pricing budget.PriceSchedule
		target  model.ProviderID
	)
	switch name {
	case "anthropic":
		p = anthropic.New(os.Getenv("ANTHROPIC_API_KEY"), func(c *anthropic.Config) {
			c.CacheTTL = "5m"
		})
		modelID, dialect, pricing, target = "claude-sonnet-4-5", tool.DialectAnthropic, budget.AnthropicSonnet, model.ProviderAnthropic
	case "openai":
		p = openai.New(os.Getenv("OPENAI_API_KEY"), func(c *openai.Config) {
			c.WireAPI = openai.APIResponses // or openai.APIChatCompletions
			c.StrictTools = true            // pair with tool.DialectOpenAIStrict
		})
		modelID, dialect, pricing, target = "gpt-5", tool.DialectOpenAIStrict, budget.OpenAIGPT5, model.ProviderOpenAI
	case "gemini":
		p = gemini.New(os.Getenv("GEMINI_API_KEY"))
		modelID, dialect, pricing, target = "gemini-2.5-flash", tool.DialectGemini, budget.GeminiFlash, model.ProviderGemini
	default:
		return nil, fmt.Errorf("unknown provider %q", name)
	}

	// Offloaded tool outputs go to this store; the artifact tools let the
	// model read them back. Use the same store for Compiler and Artifacts.
	artifacts := session.NewMemArtifactStore()
	if err := tool.RegisterArtifactTools(reg, artifacts); err != nil {
		return nil, err
	}
	return harness.New(p, harness.Config{
		Model:     modelID,
		Dialect:   dialect,
		Manifest:  reg.Compile(),
		Pricing:   pricing,
		Artifacts: artifacts,
		Compiler: prompt.NewCompiler(prompt.Config{
			Policy:         prompt.PolicyIngestOffloadWatermarkMasking,
			TargetProvider: target,
			TargetModel:    modelID,
		}, artifacts, prompt.NewTokenEstimator()),
	}), nil
}

func main() {
	for _, n := range []string{"anthropic", "openai", "gemini"} {
		if _, err := newRunner(n, tool.NewRegistry()); err != nil {
			panic(err)
		}
	}
	fmt.Println("constructed")
}
```

The tool code itself does not change between providers; the `Manifest`
pre-compiles every dialect.

### 5. MCP tools bridge (sub-module `mcp`)

Requires `go get github.com/VictorNaniii/harnesskit-go/mcp`. `Register`
accepts any `hkmcp.Session`; `*sdkmcp.ClientSession` satisfies it. Use
`hkmcp.DiscoverEntries` instead to inspect or filter the wrapped tools before
registering them.

```go
package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"os/exec"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/VictorNaniii/harnesskit-go/harness"
	hkmcp "github.com/VictorNaniii/harnesskit-go/mcp"
	"github.com/VictorNaniii/harnesskit-go/provider/anthropic"
	"github.com/VictorNaniii/harnesskit-go/tool"
)

func main() {
	ctx := context.Background()

	// Start an MCP server over stdio and connect a client session.
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "my-agent", Version: "1.0.0"}, nil)
	transport := &sdkmcp.CommandTransport{
		Command: exec.Command("npx", "-y", "@modelcontextprotocol/server-filesystem", "."),
	}
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = session.Close() }()

	// Bridge every remote tool into a registry. Remote tools default to
	// EffectBarrier + ReplayNever; opt trusted read-only tools into parallelism.
	reg := tool.NewRegistry()
	n, err := hkmcp.Register(ctx, reg, session, hkmcp.BridgeOptions{
		NamePrefix: "fs_",
		ToolOptions: func(entryName string, remote *sdkmcp.Tool) []tool.Option {
			if remote.Annotations != nil && remote.Annotations.ReadOnlyHint {
				return []tool.Option{tool.WithEffects(tool.EffectSpec{
					Kind:  tool.EffectRead,
					Reads: func(json.RawMessage) []string { return []string{"mcp:" + entryName} },
				})}
			}
			return nil // keep the fail-closed barrier default
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("registered %d MCP tools", n)

	r := harness.New(anthropic.New(os.Getenv("ANTHROPIC_API_KEY")), harness.Config{
		Model:    "claude-sonnet-4-5",
		Dialect:  tool.DialectAnthropic,
		Manifest: reg.Compile(),
	})
	res, err := r.Run(ctx, harness.RunInput{Prompt: "List the Go files here."})
	if err != nil {
		log.Fatal(err)
	}
	log.Println(res.FinalText)
}
```

### 6. OpenTelemetry observer (sub-module `contrib/otel`)

Requires `go get github.com/VictorNaniii/harnesskit-go/contrib/otel`. Each
model turn becomes a `harness.turn` span and each tool call a `harness.tool`
child span. Counters: `harness.turns`, `harness.tool.calls`,
`harness.tokens`, `harness.cost.usd`, `harness.loop.breaks`,
`harness.budget.soft_limits`.

```go
package main

import (
	"context"
	"fmt"
	"log"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	hkotel "github.com/VictorNaniii/harnesskit-go/contrib/otel"
	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/harnesstest"
	"github.com/VictorNaniii/harnesskit-go/model"
)

// runTraced wires OpenTelemetry into a runner. In production, build tp with
// your exporter (for example OTLP); nil providers fall back to the global
// otel.GetTracerProvider() / otel.GetMeterProvider().
func runTraced(ctx context.Context, p model.Provider, tp *sdktrace.TracerProvider, prompt string) (string, error) {
	obs, err := hkotel.New(hkotel.Config{TracerProvider: tp})
	if err != nil {
		return "", err
	}
	defer obs.Close() // ends spans left open by an error or an abandoned stream

	r := harness.New(p, harness.Config{Model: "claude-sonnet-4-5", Observer: obs})
	res, err := r.Run(ctx, harness.RunInput{Prompt: prompt})
	if err != nil {
		return "", err
	}
	return res.FinalText, nil
}

func main() {
	ctx := context.Background()
	tp := sdktrace.NewTracerProvider()
	defer func() { _ = tp.Shutdown(ctx) }()

	out, err := runTraced(ctx, harnesstest.NewScriptedProvider(harnesstest.ScriptedStep{Text: "hello"}), tp, "say hello")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(out)
}
```

### 7. Durable sessions, hooks, caching and loop detection

```go
package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/harnesstest"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/prompt"
	"github.com/VictorNaniii/harnesskit-go/session"
	"github.com/VictorNaniii/harnesskit-go/toolexec"
)

func main() {
	ctx := context.Background()
	dir, _ := os.MkdirTemp("", "hk-session-*")
	defer os.RemoveAll(dir)

	// Durable transcript: append-only JSONL, reloadable after a restart.
	store, err := session.OpenJSONLStore(filepath.Join(dir, "session.jsonl"))
	if err != nil {
		log.Fatal(err)
	}
	defer store.Close()
	tree, err := session.LoadTree(ctx, store) // empty file -> fresh tree
	if err != nil {
		log.Fatal(err)
	}

	// Large tool outputs are offloaded here and replaced by a stub.
	artifacts, err := session.OpenDiskArtifactStore(filepath.Join(dir, "artifacts"))
	if err != nil {
		log.Fatal(err)
	}
	defer artifacts.Close()

	r := harness.New(harnesstest.NewScriptedProvider(harnesstest.ScriptedStep{Text: "ok"}), harness.Config{
		Model:        "claude-sonnet-4-5",
		Tree:         tree,
		Artifacts:    artifacts,
		Scheduler:    &toolexec.Scheduler{MaxConcurrency: 8, Cache: toolexec.NewEpochCache()},
		LoopDetector: toolexec.NewLoopDetector(toolexec.LoopConfig{}),
		Observer:     harness.SlogObserver(slog.Default()),
		MaxTurns:     24,
		Hooks: harness.Hooks{
			BeforeModel: func(_ context.Context, _ *model.Request, c *prompt.CompiledRequest) error {
				fmt.Println("prompt tokens (est):", c.TotalTokens)
				return nil // a non-nil error aborts the run
			},
			BeforeTool: func(_ context.Context, call model.ToolCall, _ *model.Response) string {
				if call.Name == "delete_everything" {
					return "blocked by policy" // returned to the model as an error result
				}
				return ""
			},
		},
	})
	if _, err := r.Run(ctx, harness.RunInput{Prompt: "hello"}); err != nil {
		log.Fatal(err)
	}

	// Typed, branch-scoped state (in memory, not persisted).
	attempts := session.NewStateKey[int]("attempts")
	session.SetState(tree, "main", attempts, 1)
	n, _ := session.GetState(tree, "main", attempts)
	fmt.Println("groups:", len(tree.Groups("main")), "attempts:", n)
}
```

To resume after a restart, reopen the same JSONL file and call
`session.LoadTree`; the persisted mask manifests make the rebuilt prompt
byte-identical to the one before the restart.

## Pitfalls and invariants

1. **Undeclared effects are barriers.** `tool.New` and `tool.NewRaw` default
   to `EffectBarrier`: the call conflicts with every other call and runs
   alone. This is safe but serial. Declare `EffectRead`/`EffectWrite` with
   precise keys to get parallelism. Do not mark a tool `EffectRead` if it has
   side effects.
2. **Truncated JSON is refused for non-read tools.** Argument healing only
   performs lossless fixes (markdown fences, trailing commas, odd unicode
   spaces). For anything other than `EffectRead`, truncated JSON returns
   `tool.ErrTruncatedMutatingJSON` as an error result instead of guessing.
3. **Keep the cached prefix stable.** Providers cache the request prefix
   (tools, system, then messages) left to right; any byte change invalidates
   everything after it. Do not put timestamps, request IDs, random ordering or
   per-call data in `Config.System`, `Config.StaticPrefix` or tool
   descriptions. Put per-call context in `RunInput.VolatileTail`. Do not
   rebuild the `Manifest` with different tools mid-session. Do not edit
   `session.Tree` history in place; fork instead. Check with
   `harnesstest.AssertPrefixStable` or by comparing `RunResult.PrefixHashes`.
4. **Usage token fields are disjoint.** `InputTokens` excludes cache reads and
   writes; `OutputTokens` excludes `ReasoningTokens`. Never add reasoning
   tokens to output again, and never subtract cache tokens from input. Use
   `TotalInputTokens()` for the full input count. Custom providers must
   follow the same rule (OpenAI reports `output_tokens` including reasoning;
   the bundled client subtracts it).
5. **Streams are single-pass.** An `iter.Seq2` from `Provider.Stream` may be
   ranged over once. To retry, call `Stream` again. When writing a provider,
   start network I/O inside the returned closure, stop when `yield` returns
   false, and close bodies with `defer`.
6. **Retries happen only before the stream starts.** The bundled clients
   retry transport errors and retryable HTTP statuses (429, 5xx) with
   backoff. A `Retry-After` longer than 60s is not waited out: the
   `*model.APIError` is returned with `RetryAfter` set so you can reschedule.
   Once the response stream has started,
   an error is returned as is; never replay a partly consumed stream. Use
   `model.IsRetryable(err)` and `*model.APIError` (`errors.As`) if you add
   your own retry around a whole turn.
7. **Set `Config.Dialect` and `Config.Pricing`.** Their zero values are
   `DialectNeutral` and a $0 price schedule. Match the dialect to the
   provider (Recipe 4) and the pricing to the model, otherwise hard USD limits
   never trigger.
8. **Share one artifact store.** If you pass your own `Compiler`, give it the
   same `ArtifactStore` as `Config.Artifacts`, and register
   `tool.RegisterArtifactTools` on that store so the model can read offloaded
   outputs back.
9. **Tune the window.** The default compiler assumes a 32000-token window
   (`prompt.Config.WindowTokens`) and starts masking old observations at 75%
   of it. Set it to suit your model.
10. **Check `err` before `res`.** `Runner.Run` returns a nil result on error,
    including budget errors.
11. **Tool errors versus fatal errors.** A plain error from a tool goes back
    to the model. Use `tool.Fatal(err)` only for conditions where the run must
    stop (lost credentials, policy violation). Context cancellation is
    treated as fatal too.
12. **Never add dependencies to the root module.** If your change to
    HarnessKit needs a third-party package, it belongs in a sub-module (see
    `contrib/otel`, `mcp`). In your own application this does not apply.

## FAQ

**Can I use only one package?** Yes. For example, `provider/anthropic` plus
`model.Collect` is a complete streaming client, and `tool` works without the
runner (`Entry.Execute`).

**How do I call a local or OpenAI-compatible server?** Use `openai.New` with
`BaseURL` set to the server and `WireAPI: openai.APIChatCompletions` if it
only supports Chat Completions. Use `budget.FreeLocal` for pricing.

**How do I stream text to a UI?** Range over `Runner.Stream` and handle
`harness.EventModelEvent` where `ev.Model.Kind == model.EventTextDelta`
(see the `model` section example).

**How do I run sub-agents?** Create one `Runner` per sub-agent with its own
branch (`Tree.Fork`) or tree, a child ledger (`Ledger.Child`), and
`IsSubagent: true`. Share a `toolexec.EpochCache` across them to deduplicate
reads; give each a `ScopeID` to keep caches separate where needed.

**How do I stop runaway tool loops?** Set `Config.LoopDetector` to
`toolexec.NewLoopDetector(toolexec.LoopConfig{})` (defaults: 3 identical
calls, oscillation window 6). Exempt tools that are expected to repeat with
`Config.AllowRepeat`.

**Where is the JSON Schema for a tool?** `entry.DialectSchema(tool.DialectAnthropic)`
or `manifest.Specs(dialect)`.

**Does the library log?** Only through an `Observer`. Use
`harness.SlogObserver(logger)` or the `contrib/otel` observer.

**Where are complete programs?** In
[examples](https://github.com/VictorNaniii/harnesskit-go/tree/main/examples):
`tutor`, `research` and `coding`, all offline (`go run ./examples/coding`).
