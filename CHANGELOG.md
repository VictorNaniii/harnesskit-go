# Changelog

All notable changes to `github.com/VictorNaniii/harnesskit-go` are documented in this file.

## [v0.2.0] - 2026-12-04

Expands HarnessKit with built-in artifact recovery tools, KV-cache locality-aware cascade routing, a zero-dependency Google Gemini provider, and independent optional sub-modules for OpenTelemetry and MCP while preserving zero external dependencies in the root `go.mod`.

### Production Hardening
- `provider/*`: idle-read watchdog now measures only time blocked on the network, so slow consumers no longer trip `stream_idle_timeout`.
- `provider/anthropic`, `provider/openai`: stop reading after the terminal event (`message_stop`, `[DONE]`, `response.completed`/`response.incomplete`) instead of waiting for the server to close.
- `provider/*`: a stream that ends before its terminal event now returns a retryable `*model.APIError` (`502`, `stream_truncated`) instead of a silent partial result.
- `provider/*`: `Retry-After` above 60s is no longer slept on; the 429/5xx error is returned with `RetryAfter` set so callers can reschedule.
- `provider/openai` (**behavior change**): `Usage.OutputTokens` now excludes reasoning tokens, matching the disjoint `Usage` contract; previously reasoning was billed and budgeted twice.
- `prompt`, `harnesstest`: prefix hashes and the cache oracle no longer collide when tool-call arguments are malformed JSON.
- `mcp`: bump `golang.org/x/sys` to v0.44.0; list `modelcontextprotocol/go-sdk` as a direct requirement.
- `contrib/otel`, `mcp`: expanded package docs and runnable examples.

### Licensing
- Licensed under Apache-2.0 (`LICENSE`).

### Built-in Artifact Tools & Cascade Routing
- `tool`: built-in `artifact_slice` and `artifact_grep` recovery tools over the structural `ArtifactReader` interface (satisfied by `session.ArtifactStore`), `RegisterArtifactTools`, UTF-8-safe bounded byte slicing, `EffectRead` keys (`artifact:<id>`), and `ReplaySafe`.
- `cascade`: KV-cache locality-aware `Router` middleware (`model.Provider`), break-even helpers (`PrefixInputCrossoverRatio`, `MidThreadSwitchCost`, `ShouldStayWarm`, `SimulateIsolatedCascade`), verifier-gated escalation, monotonic stickiness, and split tier usage `Stats`.

### Zero-Dependency Gemini Provider & Pricing
- `budget`: `GeminiPro` and `GeminiFlash` reference `PriceSchedule` presets.
- `provider/gemini`: zero-dependency Google Gemini `streamGenerateContent?alt=sse` streaming client implementing `model.Provider`, with `x-goog-api-key` authentication, `thought`/`thoughtSignature` round-tripping, `functionCall`/`functionResponse` mapping, `cachedContent`, non-double-counted `usageMetadata`, pre-stream retries (`Retry-After`), `ResponseHeaderTimeout`, idle stream watchdog, and opt-in `TestLiveGeminiSmoke`.

### Optional Extension Sub-Modules & Verification
- `contrib/otel`: independent Go sub-module (`github.com/VictorNaniii/harnesskit-go/contrib/otel`) bridging `harness.Observer` to OpenTelemetry turn/tool spans and runtime metrics (`harness.turns`, `harness.tool.calls`, `harness.tokens`, `harness.cost.usd`, `harness.loop.breaks`, `harness.budget.soft_limits`) with concurrency-safe span tracking and idempotent `Close()`.
- `mcp`: independent Go sub-module (`github.com/VictorNaniii/harnesskit-go/mcp`) bridging `modelcontextprotocol/go-sdk` servers into `tool.Registry` via paginated `Session.ListTools` + `tool.NewRaw`, preserving fail-closed `EffectBarrier`/`ReplayNever` defaults and converting `TextContent`/`ImageContent`/`StructuredContent`.
- `.github/workflows/ci.yml`: preserves the root zero-dependency gate (`go list -m all` outputs 1 line) while adding `go vet` and `go test -race` verification for `contrib/otel` and `mcp`.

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
