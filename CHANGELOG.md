# Changelog

All notable changes to `github.com/VictorNaniii/harnesskit-go` are documented in this file.

## [v0.1.0] - 2026-12-04

Initial public release of the zero-dependency Go 1.26 HarnessKit toolkit.

### Core Packages
- `model`: lazy single-pass `iter.Seq2` `Provider` streaming contract, provider-scoped `ThinkingPart`, split `Usage` accounting, `APIError`/`IsRetryable`, `Collect`, and pooled `SSEReader`.
- `tool`: `New[In, Out]` and `NewRaw` registration, reflect-once `*Schema` AST with neutral/Anthropic/OpenAI-strict/Gemini dialect lowering, byte-preserving `CanonicalJSON`, `CanonicalFileKey`, and safe `HealArgs` (`HealReadOnly` vs `HealMutating`).
- `budget`: concurrent parent/child `Ledger`, cache-tier `PriceSchedule`, and soft/hard `Envelope` limits.
- `session`: append-only JSONL branchable `Tree` (`Fork`, `Phase`, `MaskManifest`, durable steers), typed `StateKey[T]`, `MemArtifactStore`, and `os.OpenRoot`-confined `DiskArtifactStore`.
- `prompt`: 4-stage cache-preserving `Compiler`, EWMA `TokenEstimator`, raw `[]byte` artifact offload (`ExtractGoTestSummary`, `FormatOffloadStub`), watermark masking, and `TurnGroup` tool pairing invariants.
- `toolexec`: hierarchical prefix RAW/WAR/WAW hazard DAG via `sync.WaitGroup.Go` with panic recovery, freshness-validated `EpochCache`, and epoch-keyed `LoopDetector`.
- `harness`: streaming `Runner`, `Hooks` (`BeforeModel`, `AfterModel`, `BeforeTool`, `AfterTool`, `PostMutateCheck`), bounded `WorkerPool`, `SlogObserver`, and `runtime/trace.FlightRecorder` helper.
- `harnesstest`: `ScriptedProvider` with mid-stream fault injection, `FuncProvider`, offline `CacheOracle` (`Record` / `RecordRequest`), and `AssertPrefixStable`.

### Direct HTTP/SSE Providers (Zero External Dependencies)
- `provider/anthropic`: Anthropic `/v1/messages` streaming client with 5m/1h ephemeral `cache_control`, extended thinking signature preservation, base64 image blocks, pre-stream retries (`Retry-After`), `ResponseHeaderTimeout`, and per-chunk idle read watchdog.
- `provider/openai`: OpenAI `/v1/responses` and `/v1/chat/completions` streaming client with non-double-counted cached token accounting, multi-tool indexed delta assembly, retries, and idle read watchdog.

### Examples & Verification
- `examples/tutor`, `examples/research`, and `examples/coding` reference harnesses built exclusively atop the root library packages.
- Verified with `go list -m all` (zero external dependencies in `go.mod`), `go vet ./...`, `go build ./...`, `go test -race -count=1 ./...`, `testing/synctest`, `os.OpenRoot`, package microbenchmarks, and native fuzz targets (`FuzzSSEReader`, `FuzzArgHealer`, `FuzzCanonicalJSON`).
