# HarnessKit (`harnesskit-go`)

[![ci](https://github.com/VictorNaniii/harnesskit-go/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/VictorNaniii/harnesskit-go/actions/workflows/ci.yml) [![Go Reference](https://pkg.go.dev/badge/github.com/VictorNaniii/harnesskit-go.svg)](https://pkg.go.dev/github.com/VictorNaniii/harnesskit-go) [![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

Go packages for building LLM agent harnesses: streaming provider clients,
typed tool schemas, a persistent session tree, cache-preserving prompt
compilation, a hazard-aware tool scheduler, and a bounded agent loop.

The packages can be used independently. The root module has no external
dependencies; integrations that need third-party code (OpenTelemetry, MCP)
live in separate sub-modules.

## Installation

Requires Go 1.26 or newer.

```sh
go get github.com/VictorNaniii/harnesskit-go

# Optional sub-modules (these pull in third-party dependencies):
go get github.com/VictorNaniii/harnesskit-go/contrib/otel
go get github.com/VictorNaniii/harnesskit-go/mcp
```

The API is pre-1.0: minor releases may contain breaking changes. They are
listed in [CHANGELOG.md](CHANGELOG.md).

## Quick example

An Anthropic-backed runner with one read-only tool:

```go
type readArgs struct {
	Path string `json:"path" schema:"desc=Relative file path"`
}

readFile, err := tool.New("read_file", "Read a file",
	func(ctx context.Context, in readArgs) (string, error) {
		b, err := rootFS.ReadFile(in.Path)
		return string(b), err
	},
	tool.WithEffects(tool.EffectSpec{
		Kind: tool.EffectRead,
		Reads: func(raw json.RawMessage) []string {
			var a readArgs
			_ = json.Unmarshal(raw, &a)
			return []string{tool.CanonicalFileKey(workspace, a.Path)}
		},
	}),
	tool.WithReplay(tool.ReplaySafe),
)

reg := tool.NewRegistry()
reg.Register(readFile)

runner := harness.New(
	anthropic.New(os.Getenv("ANTHROPIC_API_KEY")),
	harness.Config{
		Model:       "claude-sonnet-4-5",
		Dialect:     tool.DialectAnthropic,
		Manifest:    reg.Compile(),
		System:      []model.SystemPart{{Text: "Be concise.", CacheBreakpoint: true}},
		Ledger:      budget.NewLedger(budget.Envelope{SoftLimitUSD: 1.00, HardLimitUSD: 5.00}),
		Pricing:     budget.AnthropicSonnet,
		Temperature: new(0.2),
	},
)
res, err := runner.Run(ctx, harness.RunInput{Prompt: "Inspect go.mod"})
```

Complete, runnable programs are in [`examples`](examples).

## Packages

| Package | Purpose | Main API |
|---|---|---|
| [`model`](model) | Provider contract and wire types | `Provider` (`iter.Seq2` streaming), `ThinkingPart`, `Usage`, `Collect`, `SSEReader` |
| [`tool`](tool) | Typed tools and JSON schemas | `New[In, Out]`, `NewRaw`, `Registry`, `Schema` with per-provider dialects, `CanonicalJSON`, `CanonicalFileKey`, `HealArgs`, `RegisterArtifactTools` |
| [`budget`](budget) | Cost accounting and limits | `Ledger` (parent/child), `PriceSchedule` presets (Anthropic, `OpenAIGPT5`, `GeminiPro`, `GeminiFlash`), `Envelope` |
| [`session`](session) | Persistent transcript | Append-only JSONL `Tree` with `Fork`, `MaskManifest`, `StateKey[T]`, `MemArtifactStore`, `DiskArtifactStore` (`os.OpenRoot`) |
| [`prompt`](prompt) | Context compilation | 4-stage `Compiler` that keeps cached prefixes stable, `TokenEstimator`, artifact offload, observation masking |
| [`toolexec`](toolexec) | Tool scheduling | Read/write hazard DAG over resource keys, `EpochCache`, `LoopDetector` |
| [`harness`](harness) | Agent loop | `Runner`, `Hooks`, `WorkerPool`, `SlogObserver`, flight recorder helper |
| [`harnesstest`](harnesstest) | Offline testing | `ScriptedProvider` (with fault injection), `FuncProvider`, `CacheOracle`, `AssertPrefixStable` |
| [`cascade`](cascade) | Model routing | `Router` that escalates between tiers while accounting for KV-cache locality (`PrefixInputCrossoverRatio`, `MidThreadSwitchCost`) |
| [`provider/anthropic`](provider/anthropic) | Anthropic client | `/v1/messages` over HTTP/SSE, `cache_control`, extended thinking, retries, idle-stream watchdog |
| [`provider/openai`](provider/openai) | OpenAI client | `/v1/responses` and `/v1/chat/completions` over HTTP/SSE |
| [`provider/gemini`](provider/gemini) | Gemini client | `streamGenerateContent?alt=sse`, `thoughtSignature`, `cachedContent` |
| [`contrib/otel`](contrib/otel) | Sub-module | `harness.Observer` that emits OpenTelemetry spans and metrics |
| [`mcp`](mcp) | Sub-module | `DiscoverEntries` / `Register` to expose MCP server tools through `tool.Registry` |

Dependency direction: `harness` builds on `prompt`, `toolexec` and `budget`;
those build on `session`, `tool` and `model`. Providers and `cascade`
implement `model.Provider`.

## Design principles

- **No dependencies in the root module.** `go list -m all` prints only this
  module. Anything that needs third-party code goes in a sub-module.
- **Use what you need.** Each package works without the others; there is no
  required runner or framework.
- **Optimize cost per completed task.** Keep prompt-cache prefixes stable;
  offload large tool outputs to artifacts and mask old observations in
  batches instead of using a sliding window that invalidates the cache.
- **Fail closed.** Tools without declared effects run as global barriers;
  truncated JSON arguments to mutating tools are rejected, not repaired;
  file access goes through `os.OpenRoot`.
- **Testable offline.** Concurrency, timeouts, scheduling and cache-prefix
  behavior are covered by tests that use `httptest`, `testing/synctest` and
  scripted providers, with no API keys.

## Running tests and examples

```sh
go test -race ./...

# Sub-modules have their own go.mod:
(cd contrib/otel && go test -race ./...)
(cd mcp && go test -race ./...)

# Offline example harnesses (no API keys needed):
go run ./examples/tutor      # phased tutor with forked sessions and a worker pool
go run ./examples/research   # parallel sub-agents sharing a prefix and an EpochCache
go run ./examples/coding     # sandboxed file tools, post-write checks, loop detection

# Benchmarks and fuzzing:
go test -run='^$' -bench=. -benchmem ./model ./tool ./prompt ./toolexec
go test -run='^$' -fuzz='^FuzzSSEReader$' -fuzztime=10s ./model

# Live provider smoke tests (skipped unless enabled):
HARNESSKIT_LIVE_TEST=1 ANTHROPIC_API_KEY=... go test -run TestLiveAnthropicSmoke ./provider/anthropic
HARNESSKIT_LIVE_TEST=1 OPENAI_API_KEY=... go test -run TestLiveOpenAISmoke ./provider/openai
HARNESSKIT_LIVE_TEST=1 GEMINI_API_KEY=... go test -run TestLiveGeminiSmoke ./provider/gemini
```

The full set of checks run in CI is described in
[CONTRIBUTING.md](CONTRIBUTING.md).

### Example benchmark results

Measured with `go1.26.5 darwin/arm64` on an Apple M4 Max; your numbers will
differ.

| Benchmark | ns/op | B/op | allocs/op |
|---|---:|---:|---:|
| `BenchmarkSSEReaderScan` (100 frames) | 5,678 | 80 | 10 |
| `BenchmarkManifestSpecs` (20 tools) | 2.16 | 0 | 0 |
| `BenchmarkCanonicalJSON` | 1,479 | 2,153 | 40 |
| `BenchmarkExtractGoTestSummary` | 13,309 | 112 | 3 |
| `BenchmarkFormatOffloadStub` | 11,283 | 1,634 | 8 |
| `BenchmarkSchedulerMixedDAG` (8 calls) | 9,376 | 4,801 | 39 |

## Prior art

HarnessKit borrows ideas from `earendil-works/pi`,
`amosblomqvist/learnharness`, `sausheong/harness`, `charmbracelet/crush` and
`fantasy`, `cloudwego/eino` and `google/adk-go`, and from published work on
context engineering: observation masking (JetBrains Research and TUM, *The
Complexity Trap*), KV-cache prefix stability (Manus), Anthropic's context
engineering and tool use guides, LLMCompiler / ReWOO, and FrugalGPT /
RouteLLM.

Out of scope for the root module: a TUI, browser automation, vendor SDKs and
vector databases.

## Contributing and security

See [CONTRIBUTING.md](CONTRIBUTING.md). Report vulnerabilities privately as
described in [SECURITY.md](SECURITY.md).

## License

[Apache License 2.0](LICENSE). The `contrib/otel` and `mcp` sub-modules use
the same license.
