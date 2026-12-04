# HarnessKit (`harnesskit-go`)

A modular, zero-dependency Go 1.26 toolkit ecosystem for building specialized AI agent harnesses.

HarnessKit distills verified production patterns from real coding, research, and educational harnesses into composable, independently usable Go packages with deterministic offline verification and zero external dependencies in the core `go.mod`.

> **Repository status:** Iteration 3 (`v0.1.0-alpha` in progress). All 8 core packages ([`model`](model), [`tool`](tool), [`budget`](budget), [`session`](session), [`prompt`](prompt), [`toolexec`](toolexec), [`harness`](harness), [`harnesstest`](harnesstest)) are implemented at the repository root with zero external dependencies; Phase 4 adds direct HTTP providers (`provider/anthropic`, `provider/openai`) and `examples/`.

---

## Design Principles

- **Zero-dependency core module:** `go list -m all` contains only `github.com/VictorNaniii/harnesskit-go`. Heavy provider SDKs, MCP bridges, and OpenTelemetry exporters belong in separate optional v0.2+ modules, never in the root `go.mod`.
- **Independent package adoption:** Use the SSE reader, typed schema compiler, context compiler, or resource-key DAG scheduler individually without adopting a monolithic runner.
- **Optimize cost per completed task, not raw tokens alone:** Protect prompt-cache prefixes first; combine ingest-time artifact offloading with watermark-batched recoverable masking rather than cache-busting sliding windows.
- **Fail-closed safety by default:** Unclassified tools default to global barrier execution (`*`); truncated JSON on mutating tools is rejected rather than auto-closed; file tools use Go 1.24+ `os.OpenRoot`.
- **Deterministic offline verification:** Concurrency, timeouts, hazard serialization, and KV-cache prefix invariants are verified under `go test -race` and Go 1.25+ `testing/synctest` without live API calls.

---

## Target v0.1 Architecture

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
      | Schema AST    |               | Wire types    |
      +---------------+               +-------+-------+
                                              ^
                         +--------------------+--------------------+
                         |                                         |
               +-------------------+                     +-------------------+
               |provider/anthropic |                     |  provider/openai  |
               +-------------------+                     +-------------------+
```

### Core Packages & Remaining Prototypes

| Package | Status | Focus |
|---|---|---|
| [`model`](model) | Phase 1 | Lazy `iter.Seq2` `Provider` interface, wire types, `ThinkingPart`, `Collect`, pooled `SSEReader` |
| [`tool`](tool) | Phase 1 | `New[In, Out]` + `NewRaw`, reflect-once neutral `*Schema` AST + multi-dialect lowering, `CanonicalJSON`, `CanonicalFileKey`, safe `HealArgs` |
| [`budget`](budget) | Phase 1 | Concurrent parent/child `Ledger`, cache-tier `PriceSchedule` breakdowns, soft/hard `Envelope` limits |
| [`session`](session) | Phase 2 | Append-only JSONL branchable `Tree`, durable steers, persisted `MaskManifest`, `StateKey[T]`, `MemArtifactStore` / `os.OpenRoot` `DiskArtifactStore` |
| [`prompt`](prompt) | Phase 2 | 4-stage cache-preserving `Compiler`, EWMA `TokenEstimator`, byte-scanning offload (`ExtractGoTestSummary`, `FormatOffloadStub`), watermark masking |
| [`toolexec`](toolexec) | Phase 3 | Hierarchical prefix RAW/WAR/WAW DAG via `sync.WaitGroup.Go`, opt-in freshness-validated `EpochCache`, `LoopDetector` |
| [`harness`](harness) | Phase 3 | Streaming `Runner`, `Hooks`, bounded `WorkerPool`, `SlogObserver`, `runtime/trace.FlightRecorder` export |
| [`harnesstest`](harnesstest) | Phase 3 | `ScriptedProvider` with mid-stream fault injection, `FuncProvider`, `CacheOracle`, `AssertPrefixStable` |
| [`prototypes/apps`](prototypes/apps) | Prototype | Reference validation scenarios scheduled to graduate into `examples/` in Phase 4 |

---

## Quick Example (`model`, `tool`, and `budget`)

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
manifest := reg.Compile() // immutable, sorted, SHA-256 hashed

ledger := budget.NewLedger(budget.Envelope{SoftLimitUSD: 1.00, HardLimitUSD: 5.00})
req := &model.Request{
	Model:       "claude-sonnet",
	Tools:       manifest.Specs(tool.DialectAnthropic),
	Temperature: new(0.2),
}
resp, err := model.Collect(ctx, provider, req)
if err == nil {
	_, _ = ledger.Record(resp.Usage, budget.AnthropicSonnet)
}
```

---

## Running Tests, Fuzzers & Benchmarks

Requires **Go 1.26+**.

```bash
# Confirm zero external dependencies (outputs 1 line)
go list -m all

# Static checks and full race-detector test suite (includes testing/synctest)
go vet ./...
go test -race -count=1 -v ./...

# Run benchmarks
go test -run=^$ -bench=. -benchmem -count=3 ./prototypes/...

# Run native Go fuzzers
go test -run=^$ -fuzz=FuzzSSEReader -fuzztime=3s ./model
go test -run=^$ -fuzz=FuzzArgHealer -fuzztime=3s ./tool
go test -run=^$ -fuzz=FuzzCanonicalJSON -fuzztime=3s ./tool
```

---

## Measured Prototype Results (`go1.26.5 darwin/arm64`, Apple M4 Max)

All measurements below are reproducible deterministic offline results from this repository.

### Microbenchmarks (`-benchmem -count=3`)

- **SSE framing (100-frame stream):** `PooledReader.Scan` runs in **4,564-4,622 ns/op** (`80 B/op`, `10 allocs/op`) vs naive `bufio.Scanner` at **8,409-8,493 ns/op** (`36,296 B/op`, `314 allocs/op`), achieving **454x less allocated memory** and handling 128 KiB chunks where default `bufio.Scanner` (64 KiB) fails. (`TestSSELatencyPercentiles` under `-race` over 2,001 frames: `P50 = 1.292 us`, `P95 = 3.125 us`.)
- **Pre-compiled tool manifest (20 tools):** `Manifest.Definitions(DialectOpenAIStrict)` runs in **~1.76 ns/op** (`0 B/op`, `0 allocs/op`) vs per-turn sorting + reflection at **~21,720 ns/op** (`46,941 B/op`, `582 allocs/op`).
- **40-turn context compile:** **~554 us/op** (`0 B/op`, `0 allocs/op` for 4 KiB `TokenEstimator` alone).
- **Hierarchical hazard DAG (8-call mixed batch, 2ms simulated I/O per op):** Sequential `18.08 ms`, contiguous coarse batch `13.63 ms`, hierarchical DAG `4.66 ms` (**3.88x vs sequential, 2.92x vs coarse**, with ~4.0 us scheduling overhead).

### 40-Turn `CacheOracle` Trajectory (`AnthropicSonnet5m` Pricing Simulation)

| Policy | Actual Input Tok | Hit Rate | Unintended Busts | Simulated USD |
|---|---:|---:|---:|---:|
| `Unmanaged` | 1,399,652 | 94.9% | 0 | $0.7983 |
| `NaiveSlidingWindow` | 311,198 | 17.3% | 36 | $1.1137 (+39.5%) |
| `WatermarkMasking` | 380,996 | 69.4% | 0 | $0.6485 (-18.8%) |
| `IngestOffload+WatermarkMasking` | 273,300 | 88.8% | 0 | $0.3193 (-60.0%) |

### Three-App Offline Validation (`TestValidationSummary -race`)

- **Educational Tutor (`prototypes/apps/tutor_test.go`):** 4 LLM calls, `72.6%` cache hit rate, `$0.01522` simulated cost; enforces `Prober -> Teacher` phase switches, `NarrationGuard` prose check, byte-identical main prefix across `Fork()`, and bounded `WorkerPool(2)`.
- **Parallel Research (`prototypes/apps/research_test.go`):** 4 concurrent workers sharing a static KV prefix (`82.4%` hit rate) and `EpochCache` blackboard (`12` doc reads deduplicated to `6` real fetches).
- **Coding Harness (`prototypes/apps/coding_test.go`):** `os.OpenRoot` blocks `../secret.txt`; FSM post-mutate auto-check cuts calls from `7` to `5`; `LoopDetector` breaks stuck retries; disjoint writes run in parallel while RAW reads serialize.

*Validation boundary:* Offline suites prove runtime safety, concurrency, zero dependencies, prefix invariants, and deterministic billing math; they do not measure live LLM solve accuracy (`PassRate`), which requires live model evaluation gates before `v0.1.0`.

---

## Prior Art & Non-Goals

HarnessKit builds directly on lessons from existing open-source harnesses and research:

- **Harnesses & SDKs:** `earendil-works/pi` (acyclic layering, transcript-to-wire projection, branchable JSONL tree, replay semantics), `amosblomqvist/learnharness` (stateless per-turn reconstruction, narration guards, phase transitions, reasoning-aware compaction accounting), `sausheong/harness` (sorted `ToolDefs`, disk spill artifacts, compaction circuit breakers), `charmbracelet/crush` & `fantasy` (`iter.Seq` streaming, `cache_warmer.go`, loop detection), `cloudwego/eino`, and `google/adk-go`.
- **Research:** JetBrains Research & TUM (*The Complexity Trap*, observation masking), Manus AI (KV-cache prefix stability), Anthropic (*Effective Context Engineering*, *Advanced Tool Use*, multi-agent scaling), LLMCompiler / ReWOO, and FrugalGPT / RouteLLM.

**Non-goals for v0.1:** custom `$ref` planner syntax, built-in TUI/browser automation, or bundling cloud SDKs/vector databases into the root module.

---

## Roadmap & Git Flow

1. **Git workflow:** `main` tracks tagged releases; `develop` is the active integration branch; feature PRs (`feature/*`) target `develop`.
2. **Phase 1 (`model`, `tool`, `budget`):** Merged to `develop` via PR #1 with zero external dependencies.
3. **Phase 2 (`session`, `prompt`):** Merged to `develop` via PR #2 with `os.OpenRoot` `DiskArtifactStore`, JSONL crash-safe replay, and byte-scanning offload.
4. **Phase 3 (`toolexec`, `harness`, `harnesstest`):** Implemented at root with `testing/synctest` bubbles, streaming runner hooks, and `CacheOracle`.
5. **Phase 4 (`v0.1.0`):** Add direct zero-dep HTTP providers (`provider/anthropic`, `provider/openai`) and `examples/`, run live smoke tests (`HARNESSKIT_LIVE_TEST=1`), and retire `prototypes/`.
6. **v0.2.0:** Separate optional extension sub-modules (`mcp`, `contrib/otel`, `provider/bedrock`, `provider/vertex`, `provider/gemini`) and KV-cache locality-aware cascade routing.
