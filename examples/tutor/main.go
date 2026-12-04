package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/VictorNaniii/harnesskit-go/budget"
	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/harnesstest"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/prompt"
	"github.com/VictorNaniii/harnesskit-go/session"
	"github.com/VictorNaniii/harnesskit-go/tool"
	"github.com/VictorNaniii/harnesskit-go/toolexec"
)

type tutorSummary struct {
	Result         harness.RunResult
	Phase          string
	DeliveredProse []string
	BlockedQuiz    int
	MainPrefixSame bool
	Oracle         harnesstest.OracleReport
}

func runTutorDemo(ctx context.Context) (tutorSummary, error) {
	tree := session.NewTree("main", "prober")

	var (
		delivered []string
		blocked   int
	)
	reg := tool.NewRegistry()

	type sendArg struct {
		Text string `json:"text"`
	}
	sendTool, err := tool.New("send_to_user", "Deliver lesson prose", func(_ context.Context, a sendArg) (string, error) {
		delivered = append(delivered, a.Text)
		return "delivered", nil
	}, tool.WithEffects(tool.EffectSpec{
		Kind:   tool.EffectWrite,
		Writes: func(json.RawMessage) []string { return []string{"ui:stream"} },
	}))
	if err != nil {
		return tutorSummary{}, err
	}

	type probeDoneArg struct {
		Summary string `json:"summary"`
	}
	probeDoneTool, err := tool.New("probe_done", "Transition prober to teacher", func(ctx context.Context, _ probeDoneArg) (string, error) {
		if err := tree.SetPhase(ctx, "main", "teacher"); err != nil {
			return "", err
		}
		return "phase transitioned to teacher", nil
	})
	if err != nil {
		return tutorSummary{}, err
	}

	type quizArg struct {
		Question string `json:"question"`
	}
	quizTool, err := tool.New("quiz_question", "Ask learner a quiz question", func(_ context.Context, a quizArg) (string, error) {
		return "learner answered correctly: " + a.Question, nil
	})
	if err != nil {
		return tutorSummary{}, err
	}

	reg.Register(sendTool)
	reg.Register(probeDoneTool)
	reg.Register(quizTool)

	var proseDelivered bool
	hooks := harness.Hooks{
		BeforeTool: func(_ context.Context, call model.ToolCall, _ *model.Response) string {
			if call.Name == "quiz_question" && !proseDelivered {
				blocked++
				return "narration guard: call send_to_user with explanation before quiz_question"
			}
			return ""
		},
		AfterTool: func(_ context.Context, call model.ToolCall, res toolexec.Result, _ *model.Response) {
			if call.Name == "send_to_user" && !res.Result.IsError {
				proseDelivered = true
			}
		},
	}

	prov := harnesstest.NewScriptedProvider(
		harnesstest.ScriptedStep{
			ToolCalls: []model.ToolCall{{ID: "t1", Name: "probe_done", Input: json.RawMessage(`{"summary":"ready"}`)}},
			Usage:     &model.Usage{InputTokens: 1400, OutputTokens: 20},
		},
		harnesstest.ScriptedStep{
			Thinking:  &model.ThinkingPart{Provider: model.ProviderAnthropic, Signature: "sig_1", Text: "narration: explaining Go slices"},
			ToolCalls: []model.ToolCall{{ID: "t2", Name: "quiz_question", Input: json.RawMessage(`{"question":"What is cap?"}`)}},
			Usage:     &model.Usage{InputTokens: 120, CacheReadTokens: 1300, OutputTokens: 25},
		},
		harnesstest.ScriptedStep{
			ToolCalls: []model.ToolCall{{ID: "t3", Name: "send_to_user", Input: json.RawMessage(`{"text":"Slices reference backing arrays with len and cap."}`)}},
			Usage:     &model.Usage{InputTokens: 140, CacheReadTokens: 1400, OutputTokens: 30},
		},
		harnesstest.ScriptedStep{
			ToolCalls: []model.ToolCall{{ID: "t4", Name: "quiz_question", Input: json.RawMessage(`{"question":"What is cap?"}`)}},
			Usage:     &model.Usage{InputTokens: 160, CacheReadTokens: 1500, OutputTokens: 20},
		},
		harnesstest.ScriptedStep{
			Text:  "Great job! Concept mastered.",
			Usage: &model.Usage{InputTokens: 180, CacheReadTokens: 1600, OutputTokens: 15},
		},
	)

	pool := harness.NewWorkerPool(2)
	for i := range 3 {
		idx := i
		pool.Submit(ctx, tree, "main", func(context.Context) (string, error) {
			time.Sleep(time.Millisecond)
			return fmt.Sprintf("visual ready #%d", idx+1), nil
		})
	}
	if peak := pool.Wait(); peak > 2 {
		return tutorSummary{}, fmt.Errorf("worker pool exceeded cap 2: %d", peak)
	}

	sys := []model.SystemPart{{
		Text:            strings.Repeat("Socratic Go tutor doctrine and safety rules. ", 120),
		CacheBreakpoint: true,
	}}
	est := prompt.NewTokenEstimator()
	compiler := prompt.NewCompiler(prompt.Config{
		Policy:         prompt.PolicyIngestOffloadWatermarkMasking,
		TargetProvider: model.ProviderAnthropic,
		TargetModel:    "claude-sonnet-4-5",
	}, session.NewMemArtifactStore(), est)

	runner := harness.New(prov, harness.Config{
		Model:    "claude-sonnet-4-5",
		Dialect:  tool.DialectAnthropic,
		Manifest: reg.Compile(),
		System:   sys,
		Tree:     tree,
		Compiler: compiler,
		Ledger:   budget.NewLedger(budget.Envelope{HardLimitUSD: 1.00}),
		Pricing:  budget.AnthropicSonnet,
		Hooks:    hooks,
	})

	res, err := runner.Run(ctx, harness.RunInput{Prompt: "Teach me Go slices."})
	if err != nil {
		return tutorSummary{}, err
	}

	oracle := harnesstest.NewCacheOracle("Tutor", harnesstest.AnthropicSonnet5m, est)
	for _, seen := range prov.Seen() {
		oracle.RecordRequest(seen, 25, false)
	}

	// Fork a side-chat tangent and verify main prefix hash remains byte-identical.
	before, err := compiler.CompileBranch(ctx, tree, "main", nil, nil)
	if err != nil {
		return tutorSummary{}, err
	}
	if err := tree.Fork(ctx, "side-chat", tree.Head("main"), "side-chat"); err != nil {
		return tutorSummary{}, err
	}
	if _, err := tree.AppendGroup(ctx, "side-chat", session.TurnGroup{
		ID:       "side_1",
		Messages: []model.Message{{Role: model.RoleUser, Parts: []model.Part{{Kind: model.PartText, Text: "Tangent question"}}}},
	}); err != nil {
		return tutorSummary{}, err
	}
	after, err := compiler.CompileBranch(ctx, tree, "main", nil, nil)
	if err != nil {
		return tutorSummary{}, err
	}

	return tutorSummary{
		Result:         *res,
		Phase:          tree.Phase("main"),
		DeliveredProse: delivered,
		BlockedQuiz:    blocked,
		MainPrefixSame: before.PrefixHashes[2] == after.PrefixHashes[2],
		Oracle:         oracle.Report(),
	}, nil
}

func main() {
	sum, err := runTutorDemo(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("tutor phase=%s calls=%d blocked_quiz=%d cache_hit=%.1f%% prefix_busts=%d text=%q\n",
		sum.Phase, sum.Result.LLMCalls, sum.BlockedQuiz, sum.Oracle.CacheHitRate*100, sum.Oracle.PrefixBusts, sum.Result.FinalText)
}
