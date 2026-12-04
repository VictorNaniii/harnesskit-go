package apps

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/VictorNaniii/harnesskit-go/prototypes/prompt"
	"github.com/VictorNaniii/harnesskit-go/prototypes/toolexec"
	"github.com/VictorNaniii/harnesskit-go/prototypes/typedtool"
)

func runTutorApp(t *testing.T) RunResult {
	t.Helper()
	ctx := context.Background()
	sess := NewBranchSession("main", "prober")

	var deliveredToUser []string
	reg := typedtool.NewRegistry()

	type sendArg struct {
		Text string `json:"text"`
	}
	sendTool, err := typedtool.New("send_to_user", "Deliver lesson prose", func(ctx context.Context, a sendArg) (string, error) {
		deliveredToUser = append(deliveredToUser, a.Text)
		return "delivered", nil
	}, typedtool.WithEffects(typedtool.EffectSpec{Kind: typedtool.EffectWrite, Writes: func(json.RawMessage) []string { return []string{"ui:stream"} }}))
	if err != nil {
		t.Fatal(err)
	}

	type probeDoneArg struct {
		Summary string `json:"summary"`
	}
	probeDoneTool, err := typedtool.New("probe_done", "Transition prober to teacher", func(ctx context.Context, a probeDoneArg) (string, error) {
		sess.SetPhase("main", "teacher")
		return "phase transitioned to teacher", nil
	})
	if err != nil {
		t.Fatal(err)
	}

	type quizArg struct {
		Question string `json:"question"`
	}
	quizTool, err := typedtool.New("quiz_question", "Ask learner a quiz question", func(ctx context.Context, a quizArg) (string, error) {
		return "learner answered correctly", nil
	})
	if err != nil {
		t.Fatal(err)
	}

	reg.Register(sendTool)
	reg.Register(probeDoneTool)
	reg.Register(quizTool)
	manifest := reg.Compile()

	// Stateful NarrationGuard modeled on learnharness/src/agent/narration-guard.ts:
	// blocks quiz_question if assistant emitted thinking narration without send_to_user.
	var deliveredSig string
	hooks := Hooks{
		BeforeTool: func(_ context.Context, call ScriptedCall, step ScriptedStep) string {
			if call.Name == "quiz_question" && step.ThinkingSignature != "" && deliveredSig != step.ThinkingSignature {
				return "narration guard: call send_to_user with explanation before quiz_question"
			}
			return ""
		},
		AfterTool: func(_ context.Context, call ScriptedCall, res toolexec.Result, step ScriptedStep) {
			if call.Name == "send_to_user" && !res.IsError {
				deliveredSig = step.ThinkingSignature
			}
		},
	}

	provider := &ScriptedProvider{
		Provider: prompt.ProviderAnthropic,
		Model:    "claude-sonnet",
		Steps: []ScriptedStep{
			// Turn 1: prober completes diagnostic -> transitions phase to teacher.
			{ToolCalls: []ScriptedCall{{ID: "t1", Name: "probe_done", Input: json.RawMessage(`{"summary":"ready"}`)}}},
			// Turn 2: model attempts quiz_question with narration thinking -> BLOCKED by NarrationGuard.
			{
				ThinkingSignature: "sig_narration_1",
				ThinkingText:      "narration: explaining Go slices",
				ToolCalls:         []ScriptedCall{{ID: "t2", Name: "quiz_question", Input: json.RawMessage(`{"question":"What is cap?"}`)}},
			},
			// Turn 3: model delivers prose via send_to_user first, then quiz_question succeeds.
			{
				ThinkingSignature: "sig_narration_2",
				ThinkingText:      "narration: explaining Go slices",
				ToolCalls: []ScriptedCall{
					{ID: "t3", Name: "send_to_user", Input: json.RawMessage(`{"text":"Slices reference backing arrays with length and capacity."}`)},
					{ID: "t4", Name: "quiz_question", Input: json.RawMessage(`{"question":"What is cap?"}`)},
				},
			},
			// Turn 4: final summary.
			{Text: "Great job! Concept mastered."},
		},
	}

	// Enqueue bounded background research workers delivering durable steers.
	pool := NewWorkerPool(2)
	for i := range 3 {
		idx := i
		pool.Submit(ctx, sess, "main", func(context.Context) string {
			time.Sleep(2 * time.Millisecond)
			return "visual ready #" + string(rune('1'+idx))
		})
	}
	maxWorkers := pool.Wait()
	if maxWorkers > 2 {
		t.Fatalf("worker pool exceeded cap 2: %d", maxWorkers)
	}

	staticPrefix := []prompt.Message{{
		Role:  "system",
		Parts: []prompt.Part{{Kind: prompt.PartText, Text: strings.Repeat("Socratic Go tutor doctrine, accuracy contract, and tool schemas. ", 90)}},
	}}

	est := prompt.NewTokenEstimator()
	oracle := prompt.NewCacheOracle("Tutor", prompt.AnthropicSonnet5m, est)
	compiler := prompt.NewCompiler(prompt.Config{
		Policy:         prompt.PolicyIngestOffloadWatermarkMasking,
		TargetProvider: prompt.ProviderAnthropic,
		TargetModel:    "claude-sonnet",
	}, prompt.NewMemArtifactStore(), est)

	h := NewMiniHarness(MiniConfig{
		StaticPrefix: staticPrefix,
		Provider:     provider,
		Manifest:     manifest,
		Compiler:     compiler,
		Oracle:       oracle,
		Session:      sess,
		Hooks:        hooks,
	})

	res, err := h.RunClean(ctx, "main", "Teach me Go slices.")
	if err != nil {
		t.Fatal(err)
	}
	if sess.Phase("main") != "teacher" {
		t.Fatalf("expected phase teacher, got %s", sess.Phase("main"))
	}
	if len(deliveredToUser) != 1 {
		t.Fatalf("expected 1 send_to_user delivery, got %d", len(deliveredToUser))
	}

	// Fork a side-chat tangent from main head, append a tangent turn, and verify
	// the main branch's prefix hash remains 100% unchanged.
	beforeFork, err := compiler.Compile(ctx, prompt.CompileInput{
		StaticPrefix: staticPrefix,
		TurnGroups:   sess.Groups("main"),
	})
	if err != nil {
		t.Fatal(err)
	}
	mainHead := sess.Head("main")
	sess.Fork("side-chat", mainHead, "side-chat")
	sess.AppendGroup("side-chat", prompt.TurnGroup{
		ID:       "side_1",
		Messages: []prompt.Message{{Role: "user", Parts: []prompt.Part{{Kind: prompt.PartText, Text: "Tangent: how does append grow?"}}}},
	})
	recheck, err := compiler.Compile(ctx, prompt.CompileInput{
		StaticPrefix: staticPrefix,
		TurnGroups:   sess.Groups("main"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if recheck.PrefixHashes[2] != beforeFork.PrefixHashes[2] {
		t.Fatalf("side-chat fork mutated main branch prefix hash")
	}
	return res
}

func TestEducationalTutorHarness(t *testing.T) {
	res := runTutorApp(t)
	if res.FinalText == "" || res.LLMCalls != 4 {
		t.Fatalf("unexpected tutor result: %+v", res)
	}
}
