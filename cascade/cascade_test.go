package cascade_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/VictorNaniii/harnesskit-go/budget"
	"github.com/VictorNaniii/harnesskit-go/cascade"
	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/harnesstest"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/session"
	"github.com/VictorNaniii/harnesskit-go/tool"
)

func TestCascadeAlgebraAndECST(t *testing.T) {
	ratio := cascade.PrefixInputCrossoverRatio(1.25, 0.10)
	if math.Abs(ratio-12.5) > 1e-9 {
		t.Fatalf("expected crossover ratio 12.5, got %v", ratio)
	}
	if cascade.PrefixInputCrossoverRatio(1.25, 0) != 0 {
		t.Fatal("expected 0 when cacheReadMult <= 0")
	}

	// 80k warm prefix on Sonnet ($3/MTok) vs Haiku ($1/MTok) stays warm (ratio 3 < 12.5).
	keepUSD, swUSD := cascade.MidThreadSwitchCost(budget.AnthropicSonnet, budget.AnthropicHaiku, 80000, 500, 400)
	if keepUSD >= swUSD {
		t.Fatalf("expected staying warm cheaper: keep=$%.5f switch=$%.5f", keepUSD, swUSD)
	}
	if !cascade.ShouldStayWarm(budget.AnthropicSonnet, budget.AnthropicHaiku, 80000, 500, 400) {
		t.Fatal("expected ShouldStayWarm true for 80k Sonnet vs Haiku")
	}
	if cascade.ShouldStayWarm(budget.AnthropicSonnet, budget.AnthropicHaiku, 0, 2000, 400) {
		t.Fatal("expected ShouldStayWarm false when hotPrefixTokens == 0")
	}

	out := cascade.SimulateIsolatedCascade(0.80, 0.05, budget.AnthropicSonnet, budget.AnthropicHaiku, 2000, 400)
	if out.SavingsRatio <= 0.40 || out.ECST >= out.StrongOnlyUSD {
		t.Fatalf("expected strong isolated cascade ECST savings, got %+v", out)
	}
}

func TestRouterVerifierCascadeLocalityStickyAndErrors(t *testing.T) {
	ctx := context.Background()

	weak := harnesstest.NewScriptedProvider(
		// Call 1: accepted by verifier.
		harnesstest.ScriptedStep{
			Text:  "VALID: answer",
			Usage: &model.Usage{InputTokens: 120, OutputTokens: 15},
		},
		// Call 2: rejected by verifier -> escalates to strong.
		harnesstest.ScriptedStep{
			Text:  "BAD: guess",
			Usage: &model.Usage{InputTokens: 130, OutputTokens: 10},
		},
	)
	strong := harnesstest.NewScriptedProvider(
		// Fallback for call 2.
		harnesstest.ScriptedStep{
			Text:  "STRONG: verified",
			Usage: &model.Usage{InputTokens: 200, OutputTokens: 30},
		},
		// Call 3 after MarkStrongWarm(80000): bypasses weak due to cache locality.
		harnesstest.ScriptedStep{
			Text:  "STRONG: stayed warm",
			Usage: &model.Usage{InputTokens: 100, CacheReadTokens: 80000, OutputTokens: 25},
		},
	)

	var decisions []cascade.Decision
	router := cascade.New(cascade.Config{
		Weak:          weak,
		WeakModel:     "claude-haiku-4-5",
		WeakPricing:   budget.AnthropicHaiku,
		Strong:        strong,
		StrongModel:   "claude-sonnet-4-5",
		StrongPricing: budget.AnthropicSonnet,
		Verifier: func(_ context.Context, _ *model.Request, resp *model.Response) (bool, string) {
			if len(resp.Message.Parts) > 0 && strings.HasPrefix(resp.Message.Parts[0].Text, "VALID:") {
				return true, "ok"
			}
			return false, "missing VALID prefix"
		},
		OnDecision: func(d cascade.Decision) {
			decisions = append(decisions, d)
		},
	})

	req := &model.Request{
		Model: "caller-default",
		Messages: []model.Message{{
			Role:  model.RoleUser,
			Parts: []model.Part{{Kind: model.PartText, Text: "Short task"}},
		}},
	}

	// Call 1: Weak accepted; caller request untouched.
	resp1, err := model.Collect(ctx, router, req)
	if err != nil {
		t.Fatalf("call 1 failed: %v", err)
	}
	if resp1.Message.Parts[0].Text != "VALID: answer" {
		t.Fatalf("unexpected call 1 reply: %+v", resp1.Message.Parts)
	}
	if req.Model != "caller-default" {
		t.Fatalf("router mutated caller req.Model to %q", req.Model)
	}
	if len(strong.Seen()) != 0 {
		t.Fatalf("expected 0 strong calls on call 1, got %d", len(strong.Seen()))
	}

	// Call 2: Weak fails verifier -> escalates to Strong.
	resp2, err := model.Collect(ctx, router, req)
	if err != nil {
		t.Fatalf("call 2 failed: %v", err)
	}
	if resp2.Message.Parts[0].Text != "STRONG: verified" {
		t.Fatalf("unexpected call 2 reply: %+v", resp2.Message.Parts)
	}
	if seenWeak := weak.Seen(); seenWeak[0].Model != "claude-haiku-4-5" || strong.Seen()[0].Model != "claude-sonnet-4-5" {
		t.Fatalf("unexpected model overrides: weak=%q strong=%q", seenWeak[0].Model, strong.Seen()[0].Model)
	}

	// Call 3: warm strong prefix forces BypassedCacheLocality; weak not called again.
	router.MarkStrongWarm(80000)
	resp3, err := model.Collect(ctx, router, req)
	if err != nil {
		t.Fatalf("call 3 failed: %v", err)
	}
	if resp3.Message.Parts[0].Text != "STRONG: stayed warm" {
		t.Fatalf("unexpected call 3 reply: %+v", resp3.Message.Parts)
	}
	if len(weak.Seen()) != 2 {
		t.Fatalf("expected weak bypassed cleanly on warm prefix, weak calls=%d", len(weak.Seen()))
	}

	st := router.Stats()
	if st.TotalCalls != 3 || st.WeakAccepted != 1 || st.EscalatedVerifier != 1 || st.BypassedCacheLocality != 1 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if st.WeakUsage.InputTokens != 250 || st.StrongUsage.CacheReadTokens != 80000 {
		t.Fatalf("unexpected usage split: %+v", st)
	}
	if len(decisions) != 3 || decisions[2].Kind != cascade.DecisionBypassedCacheLocality {
		t.Fatalf("unexpected decisions: %+v", decisions)
	}

	// Error escalation & canceled context behavior without verifier.
	apiErr := &model.APIError{StatusCode: 529, Message: "overloaded"}
	errWeak := harnesstest.NewScriptedProvider(
		harnesstest.ScriptedStep{Err: apiErr},
		harnesstest.ScriptedStep{Text: "never-reached-on-cancel"},
	)
	fbStrong := harnesstest.NewScriptedProvider(
		harnesstest.ScriptedStep{Text: "strong-fallback"},
	)
	errRouter := cascade.New(cascade.Config{
		Weak:            errWeak,
		Strong:          fbStrong,
		MonotonicSticky: true,
		EscalateOnError: true,
	})
	respErr, err := model.Collect(ctx, errRouter, req)
	if err != nil || respErr.Message.Parts[0].Text != "strong-fallback" {
		t.Fatalf("expected strong fallback on weak error: resp=%+v err=%v", respErr, err)
	}
	// Next call uses sticky strong tier without touching weak.
	_, err = model.Collect(ctx, errRouter, req)
	if err != nil || len(errWeak.Seen()) != 1 || errRouter.Stats().BypassedSticky != 1 {
		t.Fatalf("expected monotonic sticky strong routing, stats=%+v weakCalls=%d err=%v", errRouter.Stats(), len(errWeak.Seen()), err)
	}

	// ResetWarm clears stickiness; canceled context must NOT escalate to strong.
	errRouter.ResetWarm()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := model.Collect(canceledCtx, errRouter, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled without escalation, got %v", err)
	}
	if errRouter.Stats().EscalatedError != 1 {
		t.Fatalf("expected canceled call not to increment EscalatedError, stats=%+v", errRouter.Stats())
	}
}

func TestRouterEndToEndWithRunnerAndArtifactTools(t *testing.T) {
	ctx := context.Background()
	store := session.NewMemArtifactStore()
	payload := strings.Repeat("ok line\n", 10) + "FAIL: assertion mismatch on line 11\n" + strings.Repeat("tail line\n", 5)
	meta, err := store.Put(ctx, []byte(payload))
	if err != nil {
		t.Fatal(err)
	}

	reg := tool.NewRegistry()
	if err := tool.RegisterArtifactTools(reg, store); err != nil {
		t.Fatal(err)
	}

	weak := harnesstest.NewScriptedProvider(
		harnesstest.ScriptedStep{
			ToolCalls: []model.ToolCall{{
				ID:    "t1",
				Name:  "artifact_grep",
				Input: json.RawMessage(`{"artifact_id":"` + meta.ID + `","pattern":"FAIL:"}`),
			}},
			Usage: &model.Usage{InputTokens: 300, OutputTokens: 20},
		},
		harnesstest.ScriptedStep{
			Text:  "VERIFIED: Found FAIL: assertion mismatch on line 11.",
			Usage: &model.Usage{InputTokens: 360, OutputTokens: 20},
		},
	)
	strong := harnesstest.NewScriptedProvider()

	router := cascade.New(cascade.Config{
		Weak:          weak,
		WeakModel:     "weak-tier",
		WeakPricing:   budget.AnthropicHaiku,
		Strong:        strong,
		StrongModel:   "strong-tier",
		StrongPricing: budget.AnthropicSonnet,
		Verifier: func(_ context.Context, _ *model.Request, resp *model.Response) (bool, string) {
			if len(resp.ToolCalls) > 0 {
				return true, "tool call"
			}
			if len(resp.Message.Parts) > 0 && strings.HasPrefix(resp.Message.Parts[0].Text, "VERIFIED:") {
				return true, "verified output"
			}
			return false, "unverified"
		},
	})

	runner := harness.New(router, harness.Config{
		Manifest:  reg.Compile(),
		Artifacts: store,
	})
	res, err := runner.Run(ctx, harness.RunInput{Prompt: "Inspect artifact " + meta.ID})
	if err != nil {
		t.Fatalf("runner.Run error: %v", err)
	}
	if !strings.Contains(res.FinalText, "assertion mismatch on line 11") || res.LLMCalls != 2 {
		t.Fatalf("unexpected runner result: %+v", res)
	}
	if len(strong.Seen()) != 0 || router.Stats().WeakAccepted != 2 {
		t.Fatalf("expected both turns accepted on weak tier: stats=%+v", router.Stats())
	}

	// Early consumer break during replay exits cleanly.
	for _, err := range router.Stream(ctx, &model.Request{Model: "m"}) {
		if err != nil {
			t.Fatal(err)
		}
		break
	}
}

func TestUnsetPricingDoesNotBypassWeakAndVerifierCancelAborts(t *testing.T) {
	weak := harnesstest.NewScriptedProvider(
		harnesstest.ScriptedStep{Text: "weak-still-used"},
		harnesstest.ScriptedStep{Text: "bad-draft"},
	)
	strong := harnesstest.NewScriptedProvider(
		harnesstest.ScriptedStep{Text: "strong-never-called"},
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	router := cascade.New(cascade.Config{
		Weak:   weak,
		Strong: strong,
		Verifier: func(_ context.Context, _ *model.Request, resp *model.Response) (bool, string) {
			if len(resp.Message.Parts) > 0 && resp.Message.Parts[0].Text == "bad-draft" {
				cancel()
				return false, "canceled during verify"
			}
			return true, "ok"
		},
	})

	// Unset pricing (0) with warm prefix must NOT permanently lock out Weak.
	router.MarkStrongWarm(80000)
	resp, err := model.Collect(ctx, router, &model.Request{Model: "m"})
	if err != nil || resp.Message.Parts[0].Text != "weak-still-used" || len(strong.Seen()) != 0 {
		t.Fatalf("expected weak to run with unset pricing, resp=%+v strong=%d err=%v", resp, len(strong.Seen()), err)
	}

	// Context canceled inside Verifier must abort instead of escalating to Strong.
	if _, err := model.Collect(ctx, router, &model.Request{Model: "m"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from verifier cancel, got %v", err)
	}
	if len(strong.Seen()) != 0 || router.Stats().EscalatedVerifier != 0 {
		t.Fatalf("expected 0 strong escalations on verifier cancel, strong=%d stats=%+v", len(strong.Seen()), router.Stats())
	}
}
