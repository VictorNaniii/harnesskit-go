# AGENTS.md

Instructions for AI agents that change this repository. If you are writing
code that *uses* HarnessKit in another project, read
[docs/ai-guide.md](docs/ai-guide.md) instead.

Human-oriented details (setup, branches, commit format, PR checklist) are in
[CONTRIBUTING.md](CONTRIBUTING.md); releases are in [RELEASING.md](RELEASING.md).
This file summarizes what you must do and links there for the rest.

## Layout

Three Go modules (Go 1.26+):

| Directory | Module | External deps |
|---|---|---|
| `.` | `github.com/VictorNaniii/harnesskit-go` | none, enforced in CI |
| `contrib/otel` | `github.com/VictorNaniii/harnesskit-go/contrib/otel` | OpenTelemetry |
| `mcp` | `github.com/VictorNaniii/harnesskit-go/mcp` | MCP go-sdk |

Both sub-modules `require` the root at a released version and `replace` it
with the local checkout (`..` in `mcp`, `../..` in `contrib/otel`), so root
changes are picked up locally.

Root packages, lowest layer first:

- `model` - `Provider` interface, wire types, `Usage`, `SSEReader`, `Collect`.
- `tool` - typed tools, schema compiler and dialect lowering, `Registry`/`Manifest`, arg healing, canonical JSON, artifact tools.
- `session` - append-only branchable `Tree`, JSONL store, artifact stores, typed state.
- `budget` - `Ledger`, `Envelope`, `PriceSchedule` presets.
- `toolexec` - hazard-aware `Scheduler`, `EpochCache`, `LoopDetector`.
- `prompt` - 4-stage cache-preserving `Compiler`, `TokenEstimator`.
- `harness` - `Runner` agent loop, `Hooks`, `Observer`, `WorkerPool`.
- `harnesstest` - `ScriptedProvider`, `FuncProvider`, `AssertPrefixStable`, `CacheOracle`.
- `cascade` - weak/strong `Router` that implements `model.Provider`.
- `provider/anthropic`, `provider/openai`, `provider/gemini` - HTTP/SSE clients.
- `examples/tutor`, `examples/research`, `examples/coding` - offline runnable programs, each with a `_test.go`.

Dependency direction: `harness` -> `prompt`, `toolexec`, `budget` ->
`session`, `tool`, `model`. Lower packages must not import higher ones. Every
package has a `doc.go` and an `example_test.go`.

## Verification gate

Run from the repository root. CI ([.github/workflows/ci.yml](.github/workflows/ci.yml))
runs the same commands; all must pass.

```sh
# Root module
test "$(go list -m all | wc -l | tr -d ' ')" -eq 1   # zero external deps
go build ./...
go vet ./...
go test -race -count=1 ./...
go run ./examples/tutor
go run ./examples/research
go run ./examples/coding

# Sub-modules
(cd contrib/otel && go build ./... && go vet ./... && go test -race -count=1 ./...)
(cd mcp && go build ./... && go vet ./... && go test -race -count=1 ./...)

# Formatting: must print nothing
gofmt -l $(git ls-files '*.go')

# ASCII: must print nothing
git ls-files -z -- '*.go' '*.md' \
  | xargs -0 perl -ne 'print "$ARGV:$.: $_" if /[^\x00-\x7F]/; close ARGV if eof'

# Static analysis and vulns (run in ., contrib/otel and mcp)
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...

# Fuzz smoke (CI runs 10s each)
go test -run='^$' -fuzz='^FuzzSSEReader$'      -fuzztime=10s ./model
go test -run='^$' -fuzz='^FuzzArgHealer$'      -fuzztime=10s ./tool
go test -run='^$' -fuzz='^FuzzSchemaCompiler$' -fuzztime=10s ./tool
go test -run='^$' -fuzz='^FuzzCanonicalJSON$'  -fuzztime=10s ./tool
```

CI also runs the root tests on Ubuntu, macOS and Windows, so avoid
OS-specific paths and line endings in tests (the repo uses LF, see
`.gitattributes`).

## Hard rules

1. **No external dependencies in the root module.** The root `go.mod` never
   gets a `require` line. Standard library only. Code that needs a
   third-party package goes in a separate sub-module with its own `go.mod`,
   like `contrib/otel` and `mcp`. Run tools by version with `go run
   pkg@version` so they never enter a `go.mod`.
2. **Pure 7-bit ASCII** in every tracked `.go` and `.md` file. Use `->`, `-`,
   straight quotes, and `\u` escapes in Go strings when a test needs
   non-ASCII input.
3. **gofmt clean.**
4. **Tests are offline and deterministic** and pass under `-race`. Use
   `net/http/httptest`, `harnesstest.ScriptedProvider`, and `testing/synctest`
   for timing. Never require an API key; live smoke tests must skip unless
   `HARNESSKIT_LIVE_TEST=1` is set.
5. **Conventional Commits**: `<type>(<scope>): <summary>`, scope is the
   package or module (`fix(provider/openai): ...`, `feat(mcp): ...`).
   Breaking changes use `!` and a `BREAKING CHANGE:` footer. Details in
   [CONTRIBUTING.md](CONTRIBUTING.md#commit-messages).
6. **Branch from `develop`; PRs target `develop`.** Only release and hotfix
   branches target `main`.
7. **Update `CHANGELOG.md`** for user-visible changes, and keep the README
   package table in sync when you add a package.
8. **Keep library invariants** (also listed in
   [docs/ai-guide.md](docs/ai-guide.md#pitfalls-and-invariants)):
   - Tools without declared effects stay `tool.EffectBarrier` (fail closed).
     Truncated JSON for non-read tools is refused, never auto-closed.
   - Do not change anything that alters prompt prefix bytes between turns
     (tool spec order, schema lowering output, compiler stages) without
     updating the prefix-stability tests.
   - `model.Usage` fields stay disjoint: `InputTokens` excludes cache
     tokens, `OutputTokens` excludes `ReasoningTokens`.
   - Provider streams are lazy and single-pass: no I/O before the iterator
     runs, stop when `yield` returns false, close bodies with `defer`.
   - Retries happen only before the response stream starts.

## Where things live

- Unit tests: `*_test.go` next to the code in each package.
- Examples (doc tests with `// Output:`): `example_test.go` in each package.
- Provider robustness tests (idle timeout, truncation, Retry-After,
  cancellation, key redaction): `provider/*/hardening_test.go`.
- Live provider smoke tests: `TestLive*Smoke` in `provider/*/*_test.go`,
  skipped unless `HARNESSKIT_LIVE_TEST=1`.
- Fuzz targets: `model/fuzz_test.go` (`FuzzSSEReader`) and
  `tool/fuzz_test.go` (`FuzzArgHealer`, `FuzzSchemaCompiler`,
  `FuzzCanonicalJSON`). Failing inputs land in `testdata/fuzz/`; commit a
  minimized one as a regression case when you fix a fuzz finding.
- Benchmarks: `bench_test.go` in `model`, `tool`, `prompt`, `toolexec`
  (`go test -run='^$' -bench=. -benchmem ./model ./tool ./prompt ./toolexec`).

## Adding a provider

Copy the structure of an existing one (`provider/anthropic` is the reference):

1. New package `provider/<name>` with `doc.go`, `<name>.go`,
   `<name>_test.go`, `hardening_test.go`, `example_test.go`.
2. API shape: `type Config struct{...}`, `New(apiKey string, opts
   ...func(*Config)) *Client`, `NewWithConfig(cfg Config) *Client`, and
   `(*Client).Stream(ctx, *model.Request) iter.Seq2[model.StreamEvent, error]`.
   Common config fields: `APIKey`, `BaseURL`, `HTTPClient`,
   `ResponseHeaderTimeout`, `StreamIdleTimeout`, `MaxRetries` (0 = default,
   negative = off), `BaseBackoff`, `MaxEventBytes`.
3. Use `model.NewSSEReader` for SSE. Never set `http.Client.Timeout` on
   streaming requests; use `ResponseHeaderTimeout` plus a per-read idle
   watchdog. Retry only while opening the stream, using `model.IsRetryable`
   and `*model.APIError`; cap `Retry-After`.
4. Map the wire format to `model.StreamEvent` kinds and disjoint
   `model.Usage`. Tag thinking parts with a `model.ProviderID`; add a constant
   in `model` if the provider is new. Never put API keys in URLs or errors.
5. If the provider needs its own JSON Schema rules, add a `tool.Dialect` and
   handle it in `tool/schema.go` lowering (and `Registry.Compile`). Add a
   `budget.PriceSchedule` preset if useful.
6. Tests: `httptest` servers with recorded SSE frames, the hardening cases
   from the other providers, and a skipped-by-default live smoke test.
7. Update the README package table and `CHANGELOG.md`.

A provider that needs a vendor SDK cannot live in the root module; make it a
sub-module.

## Adding a built-in tool

Built-in tools live in package `tool` (see `tool/artifact.go`):

1. Define an args struct with `json` and `schema:"desc=...;min=...;enum=a|b"`
   tags.
2. Provide a constructor returning `(*tool.Entry, error)` built with
   `tool.New`, and declare effects (`tool.WithEffects`) with precise resource
   keys. Add `tool.WithReplay(tool.ReplaySafe)` only if repeating the call is
   harmless.
3. Return model-facing errors as `error` (they become error results); wrap
   with `tool.Fatal` only when the run must stop.
4. Add unit tests, an `Example` in `example_test.go`, and fuzz coverage if
   the tool parses untrusted input.

Tools that depend on third-party packages belong in a sub-module, like the
MCP bridge in `mcp`.

## Before you finish

- Run the verification gate for every module you touched.
- Do not commit generated binaries, coverage files or secrets.
- Do not edit `go.sum` by hand; use `go mod tidy` inside the affected
  sub-module only.
