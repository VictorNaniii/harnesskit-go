package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/VictorNaniii/harnesskit-go/budget"
	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/harnesstest"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/prompt"
	"github.com/VictorNaniii/harnesskit-go/session"
	"github.com/VictorNaniii/harnesskit-go/tool"
	"github.com/VictorNaniii/harnesskit-go/toolexec"
)

type codingSummary struct {
	Result         harness.RunResult
	SandboxBlocked bool
	AutoChecksRan  int
	ReadSawWritten bool
}

func runCodingDemo(ctx context.Context, workspace string) (codingSummary, error) {
	outsideDir, err := os.MkdirTemp("", "harnesskit-outside-*")
	if err != nil {
		return codingSummary{}, err
	}
	defer func() { _ = os.RemoveAll(outsideDir) }()

	outsideSecret := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("top-secret"), 0o644); err != nil {
		return codingSummary{}, err
	}
	if err := os.WriteFile(filepath.Join(workspace, "c.go"), []byte("package app\n"), 0o644); err != nil {
		return codingSummary{}, err
	}

	rootFS, err := os.OpenRoot(workspace)
	if err != nil {
		return codingSummary{}, err
	}
	defer func() { _ = rootFS.Close() }()

	reg := tool.NewRegistry()
	type filePathArg struct {
		Path string `json:"path"`
	}
	type writeFileArg struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}

	readTool, err := tool.New("read_file", "Read workspace file via os.Root", func(_ context.Context, a filePathArg) (string, error) {
		b, err := rootFS.ReadFile(a.Path)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}, tool.WithEffects(tool.EffectSpec{
		Kind: tool.EffectRead,
		Reads: func(raw json.RawMessage) []string {
			var a filePathArg
			_ = json.Unmarshal(raw, &a)
			return []string{tool.CanonicalFileKey(workspace, a.Path)}
		},
	}), tool.WithReplay(tool.ReplaySafe))
	if err != nil {
		return codingSummary{}, err
	}

	writeTool, err := tool.New("write_file", "Write workspace file via os.Root", func(_ context.Context, a writeFileArg) (string, error) {
		if err := rootFS.WriteFile(a.Path, []byte(a.Content), 0o644); err != nil {
			return "", err
		}
		return "wrote " + a.Path, nil
	}, tool.WithEffects(tool.EffectSpec{
		Kind: tool.EffectWrite,
		Writes: func(raw json.RawMessage) []string {
			var a writeFileArg
			_ = json.Unmarshal(raw, &a)
			return []string{tool.CanonicalFileKey(workspace, a.Path)}
		},
	}))
	if err != nil {
		return codingSummary{}, err
	}

	type checkArg struct {
		Target string `json:"target"`
	}
	checkTool, err := tool.New("run_check", "Run static verification", func(_ context.Context, a checkArg) (string, error) {
		return "FAIL: missing guard in " + a.Target, nil
	}, tool.WithEffects(tool.EffectSpec{
		Kind:  tool.EffectRead,
		Reads: func(json.RawMessage) []string { return []string{tool.CanonicalFileKey(workspace, ".")} },
	}))
	if err != nil {
		return codingSummary{}, err
	}

	reg.Register(readTool)
	reg.Register(writeTool)
	reg.Register(checkTool)

	traversalRes, err := readTool.Execute(ctx, json.RawMessage(`{"path":"../secret.txt"}`))
	if err != nil {
		return codingSummary{}, err
	}

	autoChecks := 0
	hooks := harness.Hooks{
		PostMutateCheck: func(_ context.Context, call model.ToolCall, _ toolexec.Result) string {
			if call.Name == "write_file" {
				autoChecks++
				return "[fsm_auto_check] syntax ok; 0 vet issues"
			}
			return ""
		},
	}

	prov := harnesstest.NewScriptedProvider(
		harnesstest.ScriptedStep{
			ToolCalls: []model.ToolCall{
				{ID: "c1", Name: "write_file", Input: json.RawMessage(`{"path":"a.go","content":"package app\nfunc A() int { return 1 }\n"}`)},
				{ID: "c2", Name: "write_file", Input: json.RawMessage(`{"path":"b.go","content":"package app\nfunc B() int { return 2 }\n"}`)},
				{ID: "c3", Name: "read_file", Input: json.RawMessage(`{"path":"c.go"}`)},
				{ID: "c4", Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)},
			},
			Usage: &model.Usage{InputTokens: 1200, OutputTokens: 60},
		},
		harnesstest.ScriptedStep{ToolCalls: []model.ToolCall{{ID: "l1", Name: "run_check", Input: json.RawMessage(`{"target":"./..."}`)}}},
		harnesstest.ScriptedStep{ToolCalls: []model.ToolCall{{ID: "l2", Name: "run_check", Input: json.RawMessage(`{"target":"./..."}`)}}},
		harnesstest.ScriptedStep{ToolCalls: []model.ToolCall{{ID: "l3", Name: "run_check", Input: json.RawMessage(`{"target":"./..."}`)}}},
		harnesstest.ScriptedStep{Text: "Pivoted after loop break; task complete."},
	)

	tree := session.NewTree("main", "code")
	runner := harness.New(prov, harness.Config{
		Model:        "claude-sonnet-4-5",
		Dialect:      tool.DialectAnthropic,
		Manifest:     reg.Compile(),
		System:       []model.SystemPart{{Text: "Go coding harness rules.", CacheBreakpoint: true}},
		Tree:         tree,
		Compiler:     prompt.NewCompiler(prompt.Config{TargetProvider: model.ProviderAnthropic}, session.NewMemArtifactStore(), prompt.NewTokenEstimator()),
		Scheduler:    &toolexec.Scheduler{MaxConcurrency: 4, Cache: toolexec.NewEpochCache()},
		Ledger:       budget.NewLedger(budget.Envelope{HardLimitUSD: 1.00}),
		Pricing:      budget.AnthropicSonnet,
		LoopDetector: toolexec.NewLoopDetector(toolexec.LoopConfig{MaxRepeats: 3}),
		Hooks:        hooks,
	})

	res, err := runner.Run(ctx, harness.RunInput{Prompt: "Write a.go and b.go and verify."})
	if err != nil {
		return codingSummary{}, err
	}

	var readSawWritten bool
	seen := prov.Seen()
	if len(seen) > 1 {
		for _, m := range seen[1].Messages {
			for _, p := range m.Parts {
				if p.ToolCallID == "c4" && strings.Contains(p.Text, "func A() int") {
					readSawWritten = true
				}
			}
		}
	}

	return codingSummary{
		Result:         *res,
		SandboxBlocked: traversalRes.IsError,
		AutoChecksRan:  autoChecks,
		ReadSawWritten: readSawWritten,
	}, nil
}

func main() {
	ws, err := os.MkdirTemp("", "harnesskit-coding-*")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(ws) }()

	sum, err := runCodingDemo(context.Background(), ws)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("coding sandbox_blocked=%v auto_checks=%d raw_read_ok=%v loop_broken=%v text=%q\n",
		sum.SandboxBlocked, sum.AutoChecksRan, sum.ReadSawWritten, sum.Result.LoopBroken, sum.Result.FinalText)
}
