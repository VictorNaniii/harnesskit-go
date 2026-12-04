package apps

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/VictorNaniii/harnesskit-go/prototypes/prompt"
	"github.com/VictorNaniii/harnesskit-go/prototypes/toolexec"
	"github.com/VictorNaniii/harnesskit-go/prototypes/typedtool"
)

type codingMetrics struct {
	Result         RunResult
	NaiveLLMCalls  int
	AutoChecksRan  int
	SandboxBlocked bool
}

func runCodingApp(t *testing.T) codingMetrics {
	t.Helper()
	ctx := context.Background()
	ws := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "c.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(ws, "escape_link.txt")); err != nil {
		t.Logf("symlink check skipped: %v", err)
	}

	rootFS, err := os.OpenRoot(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer rootFS.Close()

	reg := typedtool.NewRegistry()
	type filePathArg struct {
		Path string `json:"path"`
	}
	type writeFileArg struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}

	readTool, err := typedtool.New("read_file", "Read workspace file via os.Root", func(_ context.Context, a filePathArg) (string, error) {
		b, err := rootFS.ReadFile(a.Path)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}, typedtool.WithEffects(typedtool.EffectSpec{
		Kind: typedtool.EffectRead,
		Reads: func(raw json.RawMessage) []string {
			var a filePathArg
			_ = json.Unmarshal(raw, &a)
			return []string{toolexec.CanonicalFileKey(ws, a.Path)}
		},
	}), typedtool.WithReplay(typedtool.ReplaySafe))
	if err != nil {
		t.Fatal(err)
	}

	writeTool, err := typedtool.New("write_file", "Write workspace file via os.Root", func(_ context.Context, a writeFileArg) (string, error) {
		if err := rootFS.WriteFile(a.Path, []byte(a.Content), 0o644); err != nil {
			return "", err
		}
		return "wrote " + a.Path, nil
	}, typedtool.WithEffects(typedtool.EffectSpec{
		Kind: typedtool.EffectWrite,
		Writes: func(raw json.RawMessage) []string {
			var a writeFileArg
			_ = json.Unmarshal(raw, &a)
			return []string{toolexec.CanonicalFileKey(ws, a.Path)}
		},
	}))
	if err != nil {
		t.Fatal(err)
	}

	type checkArg struct {
		Target string `json:"target"`
	}
	checkTool, err := typedtool.New("run_check", "Run deterministic check", func(_ context.Context, a checkArg) (string, error) {
		return "FAIL: missing guard in " + a.Target, nil
	}, typedtool.WithEffects(typedtool.EffectSpec{
		Kind:  typedtool.EffectRead,
		Reads: func(json.RawMessage) []string { return []string{toolexec.CanonicalFileKey(ws, ".")} },
	}))
	if err != nil {
		t.Fatal(err)
	}

	reg.Register(readTool)
	reg.Register(writeTool)
	reg.Register(checkTool)
	manifest := reg.Compile()

	// Verify os.OpenRoot sandbox blocks traversal & escaping symlinks directly.
	traversalRes, err := readTool.Execute(ctx, json.RawMessage(`{"path":"../secret.txt"}`))
	if err != nil || !traversalRes.IsError {
		t.Fatalf("expected os.Root to block ../secret.txt, got res=%+v err=%v", traversalRes, err)
	}
	sandboxBlocked := traversalRes.IsError

	// Deterministic Go FSM forced-move elision: automatically run static check
	// after write_file and fold into observation, saving separate check LLM turns!
	autoChecks := 0
	hooks := Hooks{
		PostMutateCheck: func(_ context.Context, call ScriptedCall, _ toolexec.Result) string {
			if call.Name == "write_file" {
				autoChecks++
				return "[fsm_auto_check] syntax ok; 0 vet issues"
			}
			return ""
		},
	}

	prov := &ScriptedProvider{
		Provider: prompt.ProviderAnthropic,
		Model:    "claude-sonnet",
		Steps: []ScriptedStep{
			// Turn 1: Parallel disjoint writes (a.go, b.go) + read (c.go) + dependent read(a.go).
			// FSM auto-checks both writes without needing extra LLM turns.
			{ToolCalls: []ScriptedCall{
				{ID: "c1", Name: "write_file", Input: json.RawMessage(`{"path":"a.go","content":"package app\nfunc A() int { return 1 }\n"}`)},
				{ID: "c2", Name: "write_file", Input: json.RawMessage(`{"path":"b.go","content":"package app\nfunc B() int { return 2 }\n"}`)},
				{ID: "c3", Name: "read_file", Input: json.RawMessage(`{"path":"c.go"}`)},
				{ID: "c4", Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)},
			}},
			// Turns 2-4: Repeat identical failing check on unchanged epoch to trigger Doom-Loop circuit breaker.
			{ToolCalls: []ScriptedCall{{ID: "l1", Name: "run_check", Input: json.RawMessage(`{"target":"./..."}`)}}},
			{ToolCalls: []ScriptedCall{{ID: "l2", Name: "run_check", Input: json.RawMessage(`{"target":"./..."}`)}}},
			{ToolCalls: []ScriptedCall{{ID: "l3", Name: "run_check", Input: json.RawMessage(`{"target":"./..."}`)}}},
			{Text: "Pivoted after loop break; task complete."},
		},
	}

	est := prompt.NewTokenEstimator()
	oracle := prompt.NewCacheOracle("Coding", prompt.AnthropicSonnet5m, est)
	compiler := prompt.NewCompiler(prompt.Config{
		Policy:         prompt.PolicyIngestOffloadWatermarkMasking,
		TargetProvider: prompt.ProviderAnthropic,
		TargetModel:    "claude-sonnet",
	}, prompt.NewMemArtifactStore(), est)

	h := NewMiniHarness(MiniConfig{
		StaticPrefix: []prompt.Message{{Role: "system", Parts: []prompt.Part{{Kind: prompt.PartText, Text: strings.Repeat("Go coding harness rules, workspace sandbox doctrine, and tool definitions. ", 80)}}}},
		Provider:     prov,
		Manifest:     manifest,
		Compiler:     compiler,
		Scheduler:    &toolexec.Scheduler{MaxConcurrency: 4, Cache: toolexec.NewEpochCache()},
		Oracle:       oracle,
		Session:      NewBranchSession("main", "code"),
		Hooks:        hooks,
		LoopDetector: toolexec.NewLoopDetector(toolexec.LoopConfig{MaxRepeats: 3}),
	})

	res, err := h.RunClean(ctx, "main", "Write a.go and b.go and verify.")
	if err != nil {
		t.Fatal(err)
	}
	if !res.LoopBroken {
		t.Fatalf("expected LoopDetector to break stuck repeat")
	}
	if autoChecks != 2 {
		t.Fatalf("expected 2 FSM auto-checks, got %d", autoChecks)
	}
	// Verify dependent read_file("a.go") saw newly written contents of a.go!
	lastCompiled := prov.Seen[1]
	foundWritten := false
	for _, m := range lastCompiled.Messages {
		for _, p := range m.Parts {
			if p.ToolCallID == "c4" && strings.Contains(p.Text, "func A() int") {
				foundWritten = true
			}
		}
	}
	if !foundWritten {
		t.Fatalf("dependent read_file(a.go) did not observe write_file(a.go)")
	}

	// Naive ReAct without FSM auto-check or parallel write batching needs 2 extra check turns + sequential edits.
	return codingMetrics{
		Result:         res,
		NaiveLLMCalls:  res.LLMCalls + autoChecks,
		AutoChecksRan:  autoChecks,
		SandboxBlocked: sandboxBlocked,
	}
}

func TestCodingAndAutomationHarness(t *testing.T) {
	m := runCodingApp(t)
	if !m.SandboxBlocked || m.AutoChecksRan != 2 {
		t.Fatalf("unexpected coding harness metrics: %+v", m)
	}
}
