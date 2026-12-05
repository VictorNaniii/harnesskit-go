# HarnessKit

Go packages for building LLM agent harnesses.

[![ci](https://github.com/VictorNaniii/harnesskit-go/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/VictorNaniii/harnesskit-go/actions/workflows/ci.yml) [![Go Reference](https://pkg.go.dev/badge/github.com/VictorNaniii/harnesskit-go.svg)](https://pkg.go.dev/github.com/VictorNaniii/harnesskit-go) [![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

HarnessKit gives you the parts of an agent loop as small Go packages:
streaming provider clients, typed tools, a persistent session tree, a prompt
compiler, a tool scheduler, cost tracking, and a bounded runner that ties
them together. Each package works on its own, so you can use the runner as
is or take only the pieces you need. The root module has no external
dependencies.

## Features

- Streaming clients for Anthropic, OpenAI (Responses and Chat Completions)
  and Gemini behind one `model.Provider` interface built on `iter.Seq2`.
- Typed tools from plain Go functions, with JSON Schema generated per
  provider dialect.
- Tools declare which resources they read and write. Reads run in
  parallel; conflicting calls are ordered. Tools that declare nothing run
  alone.
- Prompt compilation that keeps cached prefixes stable, offloads large tool
  outputs to artifacts and masks old observations in batches.
- Per-run cost accounting with soft and hard USD limits and parent/child
  ledgers for sub-agents.
- Append-only JSONL session tree with branching.
- Loop detection, hooks, a bounded worker pool and `log/slog` observability.
- Offline test helpers: a scripted provider with fault injection and a
  prompt-cache billing simulator.

## Install

Requires Go 1.26 or newer.

```sh
go get github.com/VictorNaniii/harnesskit-go
```

## Quick start

An agent with one read-only tool, backed by Claude. Run it from a directory
that contains a `go.mod`, with `ANTHROPIC_API_KEY` set.

```go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"

	"github.com/VictorNaniii/harnesskit-go/budget"
	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/provider/anthropic"
	"github.com/VictorNaniii/harnesskit-go/tool"
)

type readArgs struct {
	Path string `json:"path" schema:"desc=File path relative to the workspace"`
}

func main() {
	ctx := context.Background()

	workspace, err := os.Getwd()
	if err != nil {
		log.Fatal(err)
	}
	// os.OpenRoot keeps file access inside the workspace directory.
	root, err := os.OpenRoot(workspace)
	if err != nil {
		log.Fatal(err)
	}
	defer root.Close()

	readFile, err := tool.New("read_file", "Read a text file from the workspace",
		func(ctx context.Context, in readArgs) (string, error) {
			b, err := root.ReadFile(in.Path)
			return string(b), err
		},
		// Declaring a read effect lets the scheduler run this tool in
		// parallel with other reads of different files.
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
	if err != nil {
		log.Fatal(err)
	}

	reg := tool.NewRegistry()
	reg.Register(readFile)

	runner := harness.New(
		anthropic.New(os.Getenv("ANTHROPIC_API_KEY")),
		harness.Config{
			Model:    "claude-sonnet-4-5",
			Dialect:  tool.DialectAnthropic,
			Manifest: reg.Compile(),
			System: []model.SystemPart{
				{Text: "You are a concise assistant.", CacheBreakpoint: true},
			},
			Ledger:   budget.NewLedger(budget.Envelope{SoftLimitUSD: 0.50, HardLimitUSD: 2.00}),
			Pricing:  budget.AnthropicSonnet,
			MaxTurns: 8,
		},
	)

	res, err := runner.Run(ctx, harness.RunInput{Prompt: "Read go.mod and tell me the module path."})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(res.FinalText)
	fmt.Printf("turns=%d cost=$%.4f\n", res.Turns, res.CostUSD)
}
```

Use `runner.Stream` instead of `runner.Run` to receive events as they
happen.

### Without an API key

`harnesstest.ScriptedProvider` replays canned model responses, so you can
run and test an agent offline. Here the scripted model calls a tool, then
answers:

```go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"

	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/harnesstest"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/tool"
)

type addArgs struct {
	A int `json:"a"`
	B int `json:"b"`
}

func main() {
	add, err := tool.New("add", "Add two integers",
		func(_ context.Context, in addArgs) (string, error) {
			return fmt.Sprint(in.A + in.B), nil
		})
	if err != nil {
		log.Fatal(err)
	}
	reg := tool.NewRegistry()
	reg.Register(add)

	// The scripted "model" first calls the tool, then answers.
	p := harnesstest.NewScriptedProvider(
		harnesstest.ScriptedStep{
			ToolCalls: []model.ToolCall{
				{ID: "call_1", Name: "add", Input: json.RawMessage(`{"a":2,"b":40}`)},
			},
			StopReason: model.StopToolUse,
		},
		harnesstest.ScriptedStep{Text: "2 + 40 = 42", StopReason: model.StopEndTurn},
	)

	runner := harness.New(p, harness.Config{Model: "scripted", Manifest: reg.Compile()})
	res, err := runner.Run(context.Background(), harness.RunInput{Prompt: "What is 2 + 40?"})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(res.FinalText, "| turns:", res.Turns, "| model calls:", len(p.Seen()))
}
```

Output:

```text
2 + 40 = 42 | turns: 2 | model calls: 2
```

## Packages

All packages below are in the root module.

| Package | Purpose |
|---|---|
| [`model`](model) | Provider interface, request and response types, `Collect`, SSE reader |
| [`tool`](tool) | Typed tools (`New`, `NewRaw`), `Registry`, schema dialects, effect declarations, argument repair |
| [`toolexec`](toolexec) | Scheduler that orders tool calls by read/write conflicts, `EpochCache`, `LoopDetector` |
| [`prompt`](prompt) | Context `Compiler` that keeps cached prefixes stable, token estimation, artifact offload, observation masking |
| [`session`](session) | Append-only JSONL `Tree` with forks, typed state keys, memory and disk artifact stores |
| [`budget`](budget) | Cost `Ledger` with soft and hard limits, child ledgers, `PriceSchedule` presets |
| [`harness`](harness) | `Runner` agent loop, `Hooks`, `WorkerPool`, `SlogObserver` |
| [`cascade`](cascade) | `Router` that escalates between model tiers while accounting for prompt-cache locality |
| [`harnesstest`](harnesstest) | `ScriptedProvider`, `FuncProvider`, `CacheOracle`, prefix-stability assertions |
| [`provider/anthropic`](provider/anthropic) | Anthropic Messages API client |
| [`provider/openai`](provider/openai) | OpenAI Responses and Chat Completions client |
| [`provider/gemini`](provider/gemini) | Google Gemini client |

`harness` builds on `prompt`, `toolexec` and `budget`, which build on
`session`, `tool` and `model`. The providers and `cascade.Router` implement
`model.Provider`.

## Optional modules

Integrations that need third-party code live in separate modules, so the
root module stays dependency-free. They share version numbers with it.

| Module | Purpose |
|---|---|
| [`contrib/otel`](contrib/otel) | `harness.Observer` that emits OpenTelemetry spans and metrics |
| [`mcp`](mcp) | Registers tools from Model Context Protocol servers into a `tool.Registry` |

```sh
go get github.com/VictorNaniii/harnesskit-go/contrib/otel
go get github.com/VictorNaniii/harnesskit-go/mcp
```

## Examples

The [`examples`](examples) directory has three complete programs. They use
scripted providers, so they run offline without API keys.

```sh
go run ./examples/tutor     # phased tutor with forked sessions and a worker pool
go run ./examples/research  # parallel sub-agents sharing a cached prefix and an EpochCache
go run ./examples/coding    # sandboxed file tools, post-write checks, loop detection
```

Each package also has runnable examples on
[pkg.go.dev](https://pkg.go.dev/github.com/VictorNaniii/harnesskit-go).

## Documentation

- API reference: [pkg.go.dev/github.com/VictorNaniii/harnesskit-go](https://pkg.go.dev/github.com/VictorNaniii/harnesskit-go)
- Release notes: [CHANGELOG.md](CHANGELOG.md)
- Development and CI checks: [CONTRIBUTING.md](CONTRIBUTING.md)
- Reporting vulnerabilities: [SECURITY.md](SECURITY.md)

### Using with AI coding assistants

[AGENTS.md](AGENTS.md) describes the repository layout and conventions for
coding agents. [docs/ai-guide.md](docs/ai-guide.md) explains how to use the
library correctly when an assistant writes code against it.

## Stability

HarnessKit follows semantic versioning and is pre-1.0. Minor releases may
contain breaking changes; each one is listed in [CHANGELOG.md](CHANGELOG.md).

## Contributing

Issues and pull requests are welcome. Read [CONTRIBUTING.md](CONTRIBUTING.md)
first. It covers the test commands, the zero-dependency rule for the root
module and the checks CI runs.

## Prior art

HarnessKit draws on ideas from `charmbracelet/crush`, `cloudwego/eino`,
`google/adk-go` and published work on context engineering, including
observation masking and KV-cache prefix stability.

## License

[Apache License 2.0](LICENSE). The `contrib/otel` and `mcp` modules use the
same license.
