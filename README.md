# HarnessKit (`harnesskit-go`)

A modular, zero-dependency Go 1.26 toolkit ecosystem for building specialized AI agent harnesses.

HarnessKit distills verified production patterns from real coding, research, and educational harnesses into composable, independently usable Go packages with deterministic offline verification and zero external dependencies in the core `go.mod`.

> **Repository status:** Pre-`v0.1.0` architecture & working Go 1.26 prototypes (`prototypes/`). All tests, race checks, `testing/synctest` bubbles, fuzzers, and offline benchmarks in `prototypes/` compile and run cleanly on `go1.26.5` with zero external dependencies.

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

### Current Prototype Modules (`prototypes/`)

| Package | Focus | Implemented Mechanisms |
|---|---|---|
| [`prototypes/sse`](prototypes/sse) | Streaming framing | Pooled 8 KiB `bufio.Reader`, `ReadSlice('\n')`, `MaxEventBytes` DoS cap, safe owned `Next()` and zero-copy `Scan()` |
| [`prototypes/typedtool`](prototypes/typedtool) | Typed tools & schemas | `New[In, Out]` with `reflect.TypeFor` + `Type.Fields()`, neutral `*Schema` AST + Anthropic / OpenAI Strict / Gemini lowering, `HealArgs` refusing truncated mutating JSON |
| [`prototypes/prompt`](prototypes/prompt) | Context & cache stability | 4-tier SHA-256 `PrefixHashes`, atomic `TurnGroup` validation, foreign `ThinkingPart` stripping, ingest `ArtifactStore` offloading + `Slice`/`Grep`, watermark masking, `CacheOracle` |
| [`prototypes/toolexec`](prototypes/toolexec) | Scheduling & safety | `CanonicalFileKey` symlink resolution, hierarchical prefix RAW/WAR/WAW DAG via `sync.WaitGroup.Go`, opt-in freshness-validated `EpochCache`, `LoopDetector`, cascade crossover math |
| [`prototypes/apps`](prototypes/apps) | End-to-end validation | Offline tutor (phase transitions, side-chat fork, `NarrationGuard`), 4-worker parallel research (shared KV prefix + blackboard), and coding harness (`os.OpenRoot`, FSM turn elision) |

---

## Quick Example (Working `prototypes/typedtool` + `prototypes/toolexec`)

```go
type readArgs struct {
	Path string `json:"path" schema:"desc=Relative file path"`
}

readFile, err := typedtool.New("read_file", "Read a file",
	func(ctx context.Context, in readArgs) (string, error) {
		b, err := rootFS.ReadFile(in.Path)
		return string(b), err
	},
	typedtool.WithEffects(typedtool.EffectSpec{
		Kind: typedtool.EffectRead,
		Reads: func(raw json.RawMessage) []string {
			var a readArgs
			_ = json.Unmarshal(raw, &a)
			return []string{toolexec.CanonicalFileKey(workspace, a.Path)}
		},
	}),
	typedtool.WithReplay(typedtool.ReplaySafe),
)

reg := typedtool.NewRegistry()
reg.Register(readFile)
manifest := reg.Compile() // immutable, sorted, SHA-256 hashed; DialectOpenAIStrict/Anthropic/Gemini ready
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
go test -run=^$ -fuzz=FuzzSSEReader -fuzztime=3s ./prototypes/sse
go test -run=^$ -fuzz=FuzzArgHealer -fuzztime=3s ./prototypes/typedtool
go test -run=^$ -fuzz=FuzzSchemaCompiler -fuzztime=3s ./prototypes/typedtool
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

## Roadmap

1. **v0.1.0:** Graduate `prototypes/{sse,typedtool,prompt,toolexec}` into top-level packages (`model`, `tool`, `budget`, `session`, `prompt`, `toolexec`, `harness`, `harnesstest`) plus direct zero-dep HTTP adapters (`provider/anthropic`, `provider/openai`), `examples/`, and live smoke verification (`HARNESSKIT_LIVE_TEST=1`).
2. **v0.2.0:** Separate optional sub-modules (`mcp`, `contrib/otel`, `provider/bedrock`, `provider/vertex`, `provider/gemini`) and KV-cache locality-aware cascade middleware.
