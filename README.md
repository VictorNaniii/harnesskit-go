# HarnessKit (`harnesskit-go`)

[![ci](https://github.com/VictorNaniii/harnesskit-go/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/VictorNaniii/harnesskit-go/actions/workflows/ci.yml) [![Go Reference](https://pkg.go.dev/badge/github.com/VictorNaniii/harnesskit-go.svg)](https://pkg.go.dev/github.com/VictorNaniii/harnesskit-go) [![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

A modular, zero-dependency Go 1.26 toolkit ecosystem for building specialized AI agent harnesses.

HarnessKit provides composable, independently usable Go packages for LLM streaming, typed schemas, crash-safe session trees, cache-preserving prompt compilation, hazard-aware tool scheduling, bounded agent loops, offline cache simulation, and direct HTTP/SSE providers with zero external dependencies in the core `go.mod`.

> **Repository status:** Released [`v0.2.0`](CHANGELOG.md). All 12 zero-dependency root packages ([`model`](model), [`tool`](tool), [`budget`](budget), [`session`](session), [`prompt`](prompt), [`toolexec`](toolexec), [`harness`](harness), [`harnesstest`](harnesstest), [`cascade`](cascade), [`provider/anthropic`](provider/anthropic), [`provider/openai`](provider/openai), [`provider/gemini`](provider/gemini)) and 3 runnable [`examples`](examples) keep zero external dependencies in root `go.mod`, while optional heavy-dependency bridges live in independent sub-modules ([`contrib/otel`](contrib/otel), [`mcp`](mcp)).

---

## Installation

Requires Go 1.26+.

```sh
go get github.com/VictorNaniii/harnesskit-go@v0.2.0

# Optional sub-modules (pull in third-party dependencies):
go get github.com/VictorNaniii/harnesskit-go/contrib/otel@v0.2.0
go get github.com/VictorNaniii/harnesskit-go/mcp@v0.2.0
```

The API is pre-1.0: minor releases may contain breaking changes, which are always listed in [CHANGELOG.md](CHANGELOG.md). See [CONTRIBUTING.md](CONTRIBUTING.md) and [SECURITY.md](SECURITY.md).

---

## Design Principles

- **Zero-dependency core module:** `go list -m all` contains only `github.com/VictorNaniii/harnesskit-go`. Heavy provider SDKs, MCP bridges, and OpenTelemetry exporters belong in separate optional v0.2+ modules, never in the root `go.mod`.
- **Independent package adoption:** Use the SSE reader, typed schema compiler, context compiler, resource-key DAG scheduler, or direct HTTP providers individually without adopting a monolithic runner.
- **Optimize cost per completed task, not raw tokens alone:** Protect prompt-cache prefixes first; combine ingest-time artifact offloading with watermark-batched recoverable masking rather than cache-busting sliding windows.
- **Fail-closed safety by default:** Unclassified tools default to global barrier execution (`*`); truncated JSON on mutating tools is rejected rather than auto-closed; file tools use Go 1.24+ `os.OpenRoot`.
- **Deterministic offline verification:** Concurrency, timeouts, hazard serialization, idle stream watchdogs, and KV-cache prefix invariants are verified under `go test -race`, `net/http/httptest`, and Go 1.25+ `testing/synctest` without live API keys.

---

## Architecture & Packages

```text
                        +-----------------------------+
                        |           harness           |  Turn loop, hooks, phases,
                        |                             |  bounded worker admission
                        +------+------+--------+------+
                               |      |        |
              +----------------+      |        +----------------+
              v                       v                         v
      +---------------+       +---------------+         +---------------+
      |    prompt     |       |   toolexec    |         |    budget     |
      | 4-stage IR    |       | Hazard DAG    |         | Multi-tier    |
      | Offload/Mask  |       | CSE / LoopDet |         | cost ledger   |
      +-------+-------+       +-------+-------+         +-------+-------+
              |                       |                         |
              +-----------+   +-------+                         |
                          v   v                                 |
                     +------------+                             |
                     |  session   |                             |
                     | JSONL Tree |                             |
                     | Artifact   |                             |
                     +-----+------+                             |
                           |                                    |
              +------------+------------------+                 |
              v                               v                 v
      +---------------+               +---------------+         |
      |     tool      |               |     model     |<--------+
      | Typed[In,Out] |-------------->| Provider, SSE |
      | ArtifactTools |               | Wire types    |
      +---------------+               +-------+-------+
                                              ^
                 +----------------------------+----------------------------+
                 |                            |                            |
       +-------------------+        +-------------------+        +-------------------+
       |provider/anthropic |        |  provider/openai  |        |  provider/gemini  |
       +-------------------+        +-------------------+        +-------------------+

  Model middleware & optional extension sub-modules:
      +---------------+    +-------------------+    +-------------------+
      |    cascade    |    | contrib/otel (mod)|    |     mcp (mod)     |
      | Warm-KV route |    | OTel Observer     |    | go-sdk ToolBridge |
      +---------------+    +-------------------+    +-------------------+
```

| Package | Role | Key Features |
|---|---|---|
| [`model`](model) | Wire & SSE contract | Lazy `iter.Seq2` `Provider` interface, `ThinkingPart`, split `Usage`, `Collect`, pooled `SSEReader` |
| [`tool`](tool) | Typed tool & schemas | `New[In, Out]`, `NewRaw`, neutral `*Schema` AST, dialect lowering, `CanonicalJSON`, `CanonicalFileKey`, `HealArgs`, `artifact_slice`/`artifact_grep` |
| [`budget`](budget) | Cost & limit ledger | Concurrent parent/child `Ledger`, cache-tier `PriceSchedule` (`Anthropic*`, `OpenAIGPT5`, `GeminiPro`/`GeminiFlash`), `Envelope` caps |
| [`session`](session) | Persistent transcript | Append-only JSONL branchable `Tree`, durable steers, `MaskManifest`, `StateKey[T]`, `MemArtifactStore` & `os.OpenRoot` `DiskArtifactStore` |
| [`prompt`](prompt) | Context pipeline | 4-stage cache-preserving `Compiler`, EWMA `TokenEstimator`, byte-scanning offload, watermark masking |
| [`toolexec`](toolexec) | Hazard scheduler | Hierarchical prefix RAW/WAR/WAW DAG via `sync.WaitGroup.Go`, freshness-validated `EpochCache`, `LoopDetector` |
| [`harness`](harness) | Agent loop | Streaming `Runner`, `Hooks`, bounded `WorkerPool`, `SlogObserver`, `runtime/trace.FlightRecorder` helper |
| [`harnesstest`](harnesstest) | Offline verification | `ScriptedProvider` with mid-stream fault injection, `FuncProvider`, `CacheOracle` (`Record` / `RecordRequest`), `AssertPrefixStable` |
| [`cascade`](cascade) | Cost-aware routing | KV-cache locality guard (`PrefixInputCrossoverRatio`, `MidThreadSwitchCost`), verifier-gated escalation, sticky warm protection |
| [`provider/anthropic`](provider/anthropic) | Anthropic HTTP/SSE | Zero-dep `/v1/messages` client, 5m/1h `cache_control`, extended thinking signatures, retries & idle watchdog |
| [`provider/openai`](provider/openai) | OpenAI HTTP/SSE | Zero-dep `/v1/responses` & `/v1/chat/completions` client, reasoning & tool deltas, non-double-counted cached tokens |
| [`provider/gemini`](provider/gemini) | Gemini HTTP/SSE | Zero-dep `streamGenerateContent?alt=sse` client, `x-goog-api-key`, `thoughtSignature`, `cachedContent`, `usageMetadata` |
| [`examples`](examples) | Reference harnesses | Runnable offline apps: [`examples/tutor`](examples/tutor), [`examples/research`](examples/research), [`examples/coding`](examples/coding) |
| [`contrib/otel`](contrib/otel) | OTel sub-module | Separate `go.mod`: `harness.Observer` bridging turn/tool spans and token/cost metrics via OpenTelemetry |
| [`mcp`](mcp) | MCP sub-module | Separate `go.mod`: `DiscoverEntries`/`Register` bridging `modelcontextprotocol/go-sdk` servers into `tool.Registry` |

---

## Quick Example (`provider/anthropic` + `harness`)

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

---

## Running Tests, Examples, Fuzzers & Benchmarks

Requires **Go 1.26+**.

```bash
# Confirm zero external dependencies (outputs 1 line)
go list -m all

# Static checks, build, and full race-detector test suite
go vet ./...
go build ./...
go test -race -count=1 -v ./...

# Verify optional extension sub-modules separately
(cd contrib/otel && go vet ./... && go test -race -count=1 ./...)
(cd mcp && go vet ./... && go test -race -count=1 ./...)

# Run reference harness applications offline
go run ./examples/tutor
go run ./examples/research
go run ./examples/coding

# Run graduated package benchmarks
go test -run=^$ -bench=. -benchmem -count=1 ./model ./tool ./prompt ./toolexec

# Run native Go fuzzers
go test -run=^$ -fuzz=FuzzSSEReader -fuzztime=3s ./model
go test -run=^$ -fuzz=FuzzArgHealer -fuzztime=3s ./tool
go test -run=^$ -fuzz=FuzzCanonicalJSON -fuzztime=3s ./tool

# Optional live API smoke verification (skipped by default)
HARNESSKIT_LIVE_TEST=1 ANTHROPIC_API_KEY=... go test -v -run TestLiveAnthropicSmoke ./provider/anthropic
HARNESSKIT_LIVE_TEST=1 OPENAI_API_KEY=... go test -v -run TestLiveOpenAISmoke ./provider/openai
HARNESSKIT_LIVE_TEST=1 GEMINI_API_KEY=... go test -v -run TestLiveGeminiSmoke ./provider/gemini
```

---

## Measured Results (`go1.26.5 darwin/arm64`, Apple M4 Max)

### Package Microbenchmarks (`go test -run=^$ -bench=. -benchmem -benchtime=100ms ./model ./tool ./prompt ./toolexec`)

- **`BenchmarkSSEReaderScan` (100-frame stream):** `5,678 ns/op` (`80 B/op`, `10 allocs/op`).
- **`BenchmarkManifestSpecs` (20 pre-compiled tools):** `2.160 ns/op` (`0 B/op`, `0 allocs/op`).
- **`BenchmarkCanonicalJSON`:** `1,479 ns/op` (`2,153 B/op`, `40 allocs/op`).
- **`BenchmarkExtractGoTestSummary`:** `13,309 ns/op` (`112 B/op`, `3 allocs/op`).
- **`BenchmarkFormatOffloadStub`:** `11,283 ns/op` (`1,634 B/op`, `8 allocs/op`).
- **`BenchmarkSchedulerMixedDAG` (8-call RAW/WAR/WAW batch):** `9,376 ns/op` (`4,801 B/op`, `39 allocs/op`).

### Reference Applications (`examples/`)

- **Educational Tutor ([`examples/tutor`](examples/tutor)):** `phase=teacher`, `calls=5`, `blocked_quiz=1`, `cache_hit=78.5%`, `prefix_busts=0`; enforces `NarrationGuard` before `send_to_user`, byte-identical main prefix across `Tree.Fork()`, and bounded `WorkerPool(2)`.
- **Parallel Research ([`examples/research`](examples/research)):** `fetches=6/12`, `blackboard_hits=6`, `cache_hit=81.0%`, `cost=$0.01296`, `children=4`; shares static prefix + `EpochCache` blackboard across 4 concurrent subagent runners with parent ledger rollup.
- **Coding Harness ([`examples/coding`](examples/coding)):** `sandbox_blocked=true`, `auto_checks=2`, `raw_read_ok=true`, `loop_broken=true`; `os.OpenRoot` blocks `../secret.txt`, `PostMutateCheck` verifies writes, dependent `read_file` observes written `a.go`, and `LoopDetector` breaks stagnant repeats.

*Validation boundary:* Offline suites verify concurrency safety, zero dependencies, HTTP/SSE wire codecs against `httptest.Server`, prefix invariants, and deterministic billing math; live LLM behavior requires running with real provider keys via `HARNESSKIT_LIVE_TEST=1`.

---

## Prior Art & Non-Goals

HarnessKit builds on verified open-source harness patterns and context-engineering research:

- **Harnesses & SDKs:** `earendil-works/pi` (acyclic layering, transcript-to-wire projection, branchable JSONL tree, replay semantics), `amosblomqvist/learnharness` (stateless per-turn reconstruction, narration guards, phase transitions, reasoning-aware compaction accounting), `sausheong/harness` (sorted tool definitions, disk spill artifacts, compaction circuit breakers), `charmbracelet/crush` & `fantasy` (`iter.Seq` streaming, loop detection), `cloudwego/eino`, and `google/adk-go`.
- **Research:** JetBrains Research & TUM (*The Complexity Trap*, observation masking), Manus AI (KV-cache prefix stability), Anthropic (*Effective Context Engineering*, *Advanced Tool Use*, multi-agent scaling), LLMCompiler / ReWOO, and FrugalGPT / RouteLLM.

**Non-goals for core:** custom `$ref` planner syntax, built-in TUI/browser automation, or bundling cloud SDKs/vector databases into the root module.

---

## Roadmap & Git Flow

1. **Git workflow:** `main` tracks tagged releases; `develop` is the active integration branch; feature PRs (`feature/*`) target `develop`.
2. **Phase 1 (`model`, `tool`, `budget`):** Merged to `develop` via PR #1.
3. **Phase 2 (`session`, `prompt`):** Merged to `develop` via PR #2.
4. **Phase 3 (`toolexec`, `harness`, `harnesstest`):** Merged to `develop` via PR #3.
5. **Phase 4 (`v0.1.0`):** Zero-dep HTTP providers (`provider/anthropic`, `provider/openai`), `examples/`, and `prototypes/` retirement merged via PR #4 and released via PR #5 (`v0.1.0`).
6. **Phase 5 (`v0.2.0`):** Built-in `artifact_slice`/`artifact_grep` tools and `cascade/` locality-aware routing (PR #6), zero-dep `provider/gemini` + Gemini pricing (PR #7), independent optional sub-modules `contrib/otel` and `mcp` (PR #8), and `v0.2.0` release via `release/v0.2.0`.

---

## License

HarnessKit is licensed under the [Apache License, Version 2.0](LICENSE). The optional `contrib/otel` and `mcp` sub-modules are covered by the same license.
