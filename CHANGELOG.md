# Changelog

All notable changes to `github.com/VictorNaniii/harnesskit-go` are documented
in this file. The root module and the `contrib/otel` and `mcp` sub-modules
share version numbers.

## [v0.2.0] - 2026-12-04

Adds artifact recovery tools, cache-aware cascade routing, a Gemini provider,
and the optional `contrib/otel` and `mcp` sub-modules. The root module still
has no external dependencies.

### Added
- `tool`: built-in `artifact_slice` and `artifact_grep` tools over the `ArtifactReader` interface (satisfied by `session.ArtifactStore`), registered with `RegisterArtifactTools`. Slicing is bounded and UTF-8 safe; both tools declare `EffectRead` keys (`artifact:<id>`) and `ReplaySafe`.
- `cascade`: `Router` middleware (implements `model.Provider`) that routes between model tiers while accounting for KV-cache locality. Includes break-even helpers (`PrefixInputCrossoverRatio`, `MidThreadSwitchCost`, `ShouldStayWarm`, `SimulateIsolatedCascade`), verifier-gated escalation, monotonic stickiness, and per-tier usage `Stats`.
- `budget`: `GeminiPro` and `GeminiFlash` `PriceSchedule` presets.
- `provider/gemini`: Google Gemini streaming client (`streamGenerateContent?alt=sse`) implementing `model.Provider`, with `x-goog-api-key` auth, `thought`/`thoughtSignature` round-tripping, `functionCall`/`functionResponse` mapping, `cachedContent`, `usageMetadata` without double-counting cached tokens, pre-stream retries honoring `Retry-After`, `ResponseHeaderTimeout`, an idle-stream watchdog, and the opt-in `TestLiveGeminiSmoke`.
- `contrib/otel` (new sub-module `github.com/VictorNaniii/harnesskit-go/contrib/otel`): `harness.Observer` that emits OpenTelemetry turn/tool spans and the metrics `harness.turns`, `harness.tool.calls`, `harness.tokens`, `harness.cost.usd`, `harness.loop.breaks` and `harness.budget.soft_limits`. Span tracking is concurrency-safe and `Close()` is idempotent.
- `mcp` (new sub-module `github.com/VictorNaniii/harnesskit-go/mcp`): registers tools from `modelcontextprotocol/go-sdk` servers into `tool.Registry` via paginated `Session.ListTools` and `tool.NewRaw`. Bridged tools default to `EffectBarrier`/`ReplayNever`; `TextContent`, `ImageContent` and `StructuredContent` results are converted.
- `contrib/otel`, `mcp`: package documentation and runnable examples.
- Apache-2.0 license (`LICENSE`).
- CI: `go vet` and `go test -race` for `contrib/otel` and `mcp`, alongside the existing root zero-dependency check.

### Changed
- `provider/openai` (**behavior change**): `Usage.OutputTokens` now excludes reasoning tokens, matching the disjoint `Usage` contract. Previously reasoning tokens were billed and budgeted twice.
- `provider/*`: a `Retry-After` longer than 60s is no longer slept on; the 429/5xx error is returned with `RetryAfter` set so the caller can reschedule.
- `mcp`: `golang.org/x/sys` bumped to v0.44.0; `modelcontextprotocol/go-sdk` listed as a direct requirement.

### Fixed
- `provider/*`: the idle-read watchdog now counts only time blocked on the network, so slow consumers no longer trigger `stream_idle_timeout`.
- `provider/anthropic`, `provider/openai`: stop reading after the terminal event (`message_stop`, `[DONE]`, `response.completed`/`response.incomplete`) instead of waiting for the server to close the connection.
- `provider/*`: a stream that ends before its terminal event now returns a retryable `*model.APIError` (`502`, `stream_truncated`) instead of a silent partial result.
- `prompt`, `harnesstest`: prefix hashes and the cache oracle no longer collide when tool-call arguments are malformed JSON.

## [v0.1.0] - 2026-12-04

Initial release.

### Added
- `model`: single-pass `iter.Seq2` `Provider` streaming contract, provider-scoped `ThinkingPart`, split `Usage` accounting, `APIError`/`IsRetryable`, `Collect`, and pooled `SSEReader`.
- `tool`: `New[In, Out]` and `NewRaw`, a `*Schema` AST built once via reflection and lowered to neutral, Anthropic, OpenAI-strict and Gemini dialects, byte-preserving `CanonicalJSON`, `CanonicalFileKey`, and `HealArgs` (`HealReadOnly` vs `HealMutating`).
- `budget`: concurrent parent/child `Ledger`, cache-tier `PriceSchedule`, and soft/hard `Envelope` limits.
- `session`: append-only JSONL `Tree` (`Fork`, `Phase`, `MaskManifest`, durable steers), typed `StateKey[T]`, `MemArtifactStore`, and `os.OpenRoot`-confined `DiskArtifactStore`.
- `prompt`: 4-stage cache-preserving `Compiler`, EWMA `TokenEstimator`, artifact offload on raw bytes (`ExtractGoTestSummary`, `FormatOffloadStub`), watermark masking, and `TurnGroup` tool-call pairing invariants.
- `toolexec`: hierarchical prefix RAW/WAR/WAW hazard DAG run via `sync.WaitGroup.Go` with panic recovery, freshness-validated `EpochCache`, and epoch-keyed `LoopDetector`.
- `harness`: streaming `Runner`, `Hooks` (`BeforeModel`, `AfterModel`, `BeforeTool`, `AfterTool`, `PostMutateCheck`), bounded `WorkerPool`, `SlogObserver`, and a `runtime/trace.FlightRecorder` helper.
- `harnesstest`: `ScriptedProvider` with mid-stream fault injection, `FuncProvider`, offline `CacheOracle` (`Record` / `RecordRequest`), and `AssertPrefixStable`.
- `provider/anthropic`: `/v1/messages` streaming client with 5m/1h ephemeral `cache_control`, extended-thinking signature preservation, base64 image blocks, pre-stream retries honoring `Retry-After`, `ResponseHeaderTimeout`, and a per-chunk idle-read watchdog.
- `provider/openai`: `/v1/responses` and `/v1/chat/completions` streaming client with cached-token accounting that avoids double counting, indexed multi-tool delta assembly, retries, and an idle-read watchdog.
- `examples/tutor`, `examples/research`, `examples/coding`: offline reference harnesses using only the root packages.
- Fuzz targets `FuzzSSEReader`, `FuzzArgHealer` and `FuzzCanonicalJSON`, and package benchmarks.
