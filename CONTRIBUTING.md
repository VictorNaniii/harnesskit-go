# Contributing to HarnessKit

Thanks for your interest in improving `harnesskit-go`. This guide covers how to
set up a development environment, the checks every change must pass, and the
project's branching and commit conventions.

## Development setup

Requirements:

- Go 1.26 or newer (`go version`). CI uses the latest `1.26.x` patch release.
- Git.
- Optional: Perl (used by the ASCII check below; preinstalled on macOS and
  most Linux distributions).

```sh
git clone https://github.com/VictorNaniii/harnesskit-go.git
cd harnesskit-go
git switch develop
go build ./...
```

The repository contains three Go modules:

| Directory       | Module path                                            | External dependencies |
| --------------- | ------------------------------------------------------ | --------------------- |
| `.`             | `github.com/VictorNaniii/harnesskit-go`                | none (enforced)       |
| `contrib/otel`  | `github.com/VictorNaniii/harnesskit-go/contrib/otel`   | OpenTelemetry         |
| `mcp`           | `github.com/VictorNaniii/harnesskit-go/mcp`            | MCP go-sdk            |

The sub-modules use a `replace github.com/VictorNaniii/harnesskit-go => ...`
directive, so local changes to the root module are picked up immediately when
you work inside `contrib/otel` or `mcp`.

All tests run offline. No API keys are needed; live provider smoke tests are
opt-in and skipped by default.

## Verification gate

Run these from the repository root before opening a pull request. CI runs the
same commands (see `.github/workflows/ci.yml`); the `verify` job is a required
check.

Root module:

```sh
# Zero external dependencies: must print exactly 1.
go list -m all | wc -l

go build ./...
go vet ./...
go test -race -count=1 ./...

# Offline examples must run to completion.
go run ./examples/tutor
go run ./examples/research
go run ./examples/coding
```

Sub-modules:

```sh
(cd contrib/otel && go build ./... && go vet ./... && go test -race -count=1 ./...)
(cd mcp && go build ./... && go vet ./... && go test -race -count=1 ./...)
```

Static analysis and vulnerability scanning (run in each of `.`,
`contrib/otel` and `mcp`; tools are invoked by version so they never enter a
`go.mod`):

```sh
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
```

Fuzz smoke tests (CI runs each target for 10 seconds):

```sh
go test -run='^$' -fuzz='^FuzzSSEReader$'      -fuzztime=10s ./model
go test -run='^$' -fuzz='^FuzzArgHealer$'      -fuzztime=10s ./tool
go test -run='^$' -fuzz='^FuzzSchemaCompiler$' -fuzztime=10s ./tool
go test -run='^$' -fuzz='^FuzzCanonicalJSON$'  -fuzztime=10s ./tool
```

ASCII check (must print nothing):

```sh
git ls-files -z -- '*.go' '*.md' \
  | xargs -0 perl -ne 'print "$ARGV:$.: $_" if /[^\x00-\x7F]/; close ARGV if eof'
```

Formatting: run `gofmt -w` on files you change.

CI additionally runs the root module tests on Ubuntu, macOS and Windows.

## Project rules

### Zero dependencies in the root module

The root `go.mod` must never gain a `require` line. `go list -m all` run at
the repository root must print only `github.com/VictorNaniii/harnesskit-go`.
Use the standard library only. Integrations that need third-party packages
(SDKs, exporters, protocol libraries) belong in a separate optional
sub-module with its own `go.mod`, like `contrib/otel` and `mcp`.

### ASCII only

All tracked `.go` and `.md` files must be pure 7-bit ASCII. Use `->` instead
of arrows, `-` instead of en/em dashes, straight quotes instead of curly
quotes, and `\u` escapes in Go string literals when a test needs non-ASCII
input.

### Offline, deterministic tests

Tests must not require network access or API keys. Use `net/http/httptest`,
`harnesstest.ScriptedProvider`, and `testing/synctest` for timing-dependent
code. Tests must pass under `-race` on Linux, macOS and Windows.

## Branches (git-flow)

| Branch           | Purpose                                         | Merges into          |
| ---------------- | ----------------------------------------------- | -------------------- |
| `main`           | Released code; every merge is tagged.           | -                    |
| `develop`        | Integration branch for the next release.        | -                    |
| `feature/<x>`    | New work, branched from `develop`.              | `develop`            |
| `release/vX.Y.Z` | Release stabilization, branched from `develop`. | `main` and `develop` |
| `hotfix/vX.Y.Z`  | Urgent fixes, branched from `main`.             | `main` and `develop` |

Open pull requests for features and fixes against `develop`. Only
`release/*` and `hotfix/*` branches target `main`. See `RELEASING.md` for the
release procedure.

## Commit messages

Use [Conventional Commits](https://www.conventionalcommits.org/):

```
<type>(<optional scope>): <short imperative summary>

<optional body explaining what and why>
```

Common types: `feat`, `fix`, `docs`, `test`, `refactor`, `perf`, `build`,
`ci`, `chore`. Use the package or module as the scope, for example
`fix(provider/openai): ...`, `feat(mcp): ...`, `ci: ...`. Mark breaking
changes with `!` after the type/scope (`feat(tool)!: ...`) and a
`BREAKING CHANGE:` footer.

## Pull requests

- Keep pull requests focused; one logical change per PR.
- Fill in the pull request template checklist.
- Update `CHANGELOG.md` for user-visible changes.
- Security issues: do not open a public issue or PR; follow `SECURITY.md`.
