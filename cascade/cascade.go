package cascade

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"sync"

	"github.com/VictorNaniii/harnesskit-go/budget"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/prompt"
)

const (
	defaultWarmPrefixThreshold  = 1024
	defaultExpectedOutputTokens = 400
)

// Verifier inspects a completed Weak model response before it is exposed
// upstream. Returning ok=false triggers escalation to the Strong provider when
// configured.
type Verifier func(ctx context.Context, req *model.Request, resp *model.Response) (ok bool, reason string)

// DecisionKind identifies how Router handled a Stream invocation.
type DecisionKind uint8

const (
	DecisionWeakAccepted DecisionKind = iota
	DecisionEscalatedVerifier
	DecisionEscalatedError
	DecisionBypassedCacheLocality
	DecisionBypassedSticky
	DecisionBypassedDirect
)

// String returns a short human-readable label for k.
func (k DecisionKind) String() string {
	switch k {
	case DecisionWeakAccepted:
		return "weak_accepted"
	case DecisionEscalatedVerifier:
		return "escalated_verifier"
	case DecisionEscalatedError:
		return "escalated_error"
	case DecisionBypassedCacheLocality:
		return "bypassed_cache_locality"
	case DecisionBypassedSticky:
		return "bypassed_sticky"
	case DecisionBypassedDirect:
		return "bypassed_direct"
	default:
		return "unknown"
	}
}

// Decision captures routing metadata passed to Config.OnDecision.
type Decision struct {
	Kind            DecisionKind
	Model           string
	Reason          string
	HotPrefixTokens int
	KeepStrongUSD   float64
	SwitchWeakUSD   float64
}

// Stats holds cumulative routing counts and token usage split by tier.
type Stats struct {
	TotalCalls            int64
	WeakAccepted          int64
	EscalatedVerifier     int64
	EscalatedError        int64
	BypassedCacheLocality int64
	BypassedSticky        int64
	BypassedDirect        int64
	WeakUsage             model.Usage
	StrongUsage           model.Usage
}

// Outcome summarizes an offline isolated cascade ECST calculation.
type Outcome struct {
	ExpectedCostUSD float64
	StrongOnlyUSD   float64
	ECST            float64
	SavingsRatio    float64
}

// Config configures a KV-cache locality-aware cascade Router.
type Config struct {
	Weak                 model.Provider
	WeakModel            string
	WeakPricing          budget.PriceSchedule
	Strong               model.Provider
	StrongModel          string
	StrongPricing        budget.PriceSchedule
	Verifier             Verifier
	Estimator            *prompt.TokenEstimator
	WarmPrefixThreshold  int
	ExpectedOutputTokens int
	MonotonicSticky      bool
	EscalateOnError      bool
	OnDecision           func(Decision)
}

// Router implements model.Provider with KV-cache locality protection and
// optional verifier-gated escalation.
type Router struct {
	cfg Config
	est *prompt.TokenEstimator

	mu               sync.Mutex
	warmStrongTokens int
	stickyStrong     bool
	stats            Stats
}

// New constructs a Router from cfg, applying safe defaults.
func New(cfg Config) *Router {
	if cfg.WarmPrefixThreshold <= 0 {
		cfg.WarmPrefixThreshold = defaultWarmPrefixThreshold
	}
	if cfg.ExpectedOutputTokens <= 0 {
		cfg.ExpectedOutputTokens = defaultExpectedOutputTokens
	}
	est := cfg.Estimator
	if est == nil {
		est = prompt.NewTokenEstimator()
	}
	return &Router{
		cfg: cfg,
		est: est,
	}
}

// PrefixInputCrossoverRatio returns w / r: the minimum Strong/Weak input price
// ratio needed for a cold Weak cache write to cost less than a warm Strong read.
func PrefixInputCrossoverRatio(cacheWriteMult, cacheReadMult float64) float64 {
	if cacheReadMult <= 0 {
		return 0
	}
	return cacheWriteMult / cacheReadMult
}

// MidThreadSwitchCost compares keeping a turn on a warm Strong cache against
// switching mid-thread to Weak (which incurs a cold cache write over hot+delta)
// using budget.EstimateCost.
func MidThreadSwitchCost(
	strong, weak budget.PriceSchedule,
	hotPrefixTokens, deltaTokens, outputTokens int,
) (keepStrongUSD, switchWeakUSD float64) {
	hot := max(0, hotPrefixTokens)
	delta := max(0, deltaTokens)
	out := max(0, outputTokens)

	keepUsage := model.Usage{
		CacheReadTokens:    hot,
		CacheWrite5mTokens: delta,
		OutputTokens:       out,
	}
	switchUsage := model.Usage{
		CacheWrite5mTokens: hot + delta,
		OutputTokens:       out,
	}
	return budget.EstimateCost(keepUsage, strong).TotalUSD,
		budget.EstimateCost(switchUsage, weak).TotalUSD
}

// ShouldStayWarm reports whether keeping an active thread on a warm Strong
// prefix is at least as cheap as cold-writing the prefix to Weak.
func ShouldStayWarm(
	strong, weak budget.PriceSchedule,
	hotPrefixTokens, deltaTokens, outputTokens int,
) bool {
	if hotPrefixTokens <= 0 {
		return false
	}
	keep, sw := MidThreadSwitchCost(strong, weak, hotPrefixTokens, deltaTokens, outputTokens)
	return keep <= sw
}

// SimulateIsolatedCascade models expected cost and expected cost per successful
// task (ECST) for an isolated short-prefix task run on Weak and verified in Go.
func SimulateIsolatedCascade(
	pWeakPass, falsePass float64,
	strong, weak budget.PriceSchedule,
	sideTaskInputTokens, outputTokens int,
) Outcome {
	pWeakPass = max(0, min(1, pWeakPass))
	falsePass = max(0, min(1, falsePass))

	in := max(0, sideTaskInputTokens)
	out := max(0, outputTokens)
	u := model.Usage{InputTokens: in, OutputTokens: out}

	weakCost := budget.EstimateCost(u, weak).TotalUSD
	strongCost := budget.EstimateCost(u, strong).TotalUSD

	escalateProb := (1.0 - pWeakPass) * (1.0 - falsePass)
	expectedCost := weakCost + escalateProb*strongCost
	successProb := pWeakPass + escalateProb
	if successProb <= 0 {
		successProb = 1e-9
	}

	savings := 0.0
	if strongCost > 0 {
		savings = 1.0 - (expectedCost / strongCost)
	}
	return Outcome{
		ExpectedCostUSD: expectedCost,
		StrongOnlyUSD:   strongCost,
		ECST:            expectedCost / successProb,
		SavingsRatio:    savings,
	}
}

// MarkStrongWarm primes the tracked warm Strong prefix token count.
func (r *Router) MarkStrongWarm(prefixTokens int) {
	if r == nil || prefixTokens <= 0 {
		return
	}
	r.mu.Lock()
	if prefixTokens > r.warmStrongTokens {
		r.warmStrongTokens = prefixTokens
	}
	r.mu.Unlock()
}

// ResetWarm clears tracked warm Strong prefix state and monotonic stickiness.
func (r *Router) ResetWarm() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.warmStrongTokens = 0
	r.stickyStrong = false
	r.mu.Unlock()
}

// WarmPrefixTokens returns the highest warm Strong prefix token count observed.
func (r *Router) WarmPrefixTokens() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.warmStrongTokens
}

// Stats returns a snapshot of routing counts and accumulated token usage.
func (r *Router) Stats() Stats {
	if r == nil {
		return Stats{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats
}

// Stream routes req lazily between Weak and Strong providers, enforcing
// KV-cache prefix locality and optional verifier-gated escalation.
func (r *Router) Stream(ctx context.Context, req *model.Request) iter.Seq2[model.StreamEvent, error] {
	return func(yield func(model.StreamEvent, error) bool) {
		if req == nil {
			yield(model.StreamEvent{}, errors.New("cascade: nil request"))
			return
		}
		if ctx == nil {
			ctx = context.Background()
		}

		weakProv := r.cfg.Weak
		strongProv := r.cfg.Strong
		if weakProv == nil && strongProv == nil {
			yield(model.StreamEvent{}, errors.New("cascade: neither Weak nor Strong provider configured"))
			return
		}

		reqTokens := r.estimateRequestTokens(req)

		r.mu.Lock()
		r.stats.TotalCalls++
		hot := r.warmStrongTokens
		sticky := r.stickyStrong
		r.mu.Unlock()

		strongReq := reqWithModel(req, r.cfg.StrongModel)

		if weakProv == nil {
			r.recordDecision(DecisionBypassedDirect, strongReq.Model, "no weak provider configured", hot, 0, 0)
			r.streamStrong(ctx, &strongReq, reqTokens, false, yield)
			return
		}

		if r.cfg.MonotonicSticky && sticky && strongProv != nil {
			r.recordDecision(DecisionBypassedSticky, strongReq.Model, "monotonic escalation sticky on strong tier", hot, 0, 0)
			r.streamStrong(ctx, &strongReq, reqTokens, true, yield)
			return
		}

		if hot >= r.cfg.WarmPrefixThreshold && strongProv != nil && r.cfg.StrongPricing.InputPerMTok > 0 {
			delta := max(1, reqTokens-hot)
			keepUSD, switchUSD := MidThreadSwitchCost(r.cfg.StrongPricing, r.cfg.WeakPricing, hot, delta, r.cfg.ExpectedOutputTokens)
			if keepUSD <= switchUSD {
				reason := fmt.Sprintf("warm prefix (%d tok) cheaper on strong ($%.5f <= $%.5f)", hot, keepUSD, switchUSD)
				r.recordDecision(DecisionBypassedCacheLocality, strongReq.Model, reason, hot, keepUSD, switchUSD)
				r.streamStrong(ctx, &strongReq, reqTokens, false, yield)
				return
			}
		}

		weakReq := reqWithModel(req, r.cfg.WeakModel)
		if r.cfg.Verifier != nil {
			resp, err := model.Collect(ctx, weakProv, &weakReq)
			if resp != nil {
				r.addWeakUsage(resp.Usage)
			}
			if err != nil {
				if r.cfg.EscalateOnError && ctx.Err() == nil && strongProv != nil {
					r.recordDecision(DecisionEscalatedError, strongReq.Model, err.Error(), hot, 0, 0)
					r.streamStrong(ctx, &strongReq, reqTokens, r.cfg.MonotonicSticky, yield)
					return
				}
				yield(model.StreamEvent{}, err)
				return
			}

			ok, reason := r.cfg.Verifier(ctx, req, resp)
			if ok {
				r.recordDecision(DecisionWeakAccepted, weakReq.Model, reason, hot, 0, 0)
				replayResponse(resp, yield)
				return
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				yield(model.StreamEvent{}, ctxErr)
				return
			}
			if strongProv == nil {
				yield(model.StreamEvent{}, fmt.Errorf("cascade: verifier rejected response with no strong fallback: %s", reason))
				return
			}
			r.recordDecision(DecisionEscalatedVerifier, strongReq.Model, reason, hot, 0, 0)
			r.streamStrong(ctx, &strongReq, reqTokens, r.cfg.MonotonicSticky, yield)
			return
		}

		// Direct streaming from Weak when no Verifier is configured.
		var (
			yielded     bool
			canEscalate bool
			weakUsage   model.Usage
			escalateErr error
		)
		for ev, err := range weakProv.Stream(ctx, &weakReq) {
			if err != nil {
				if !yielded && r.cfg.EscalateOnError && ctx.Err() == nil && strongProv != nil {
					canEscalate = true
					escalateErr = err
					break
				}
				r.addWeakUsage(weakUsage)
				yield(model.StreamEvent{}, err)
				return
			}
			if ev.Usage != nil {
				weakUsage.Add(*ev.Usage)
			}
			yielded = true
			if !yield(ev, nil) {
				r.addWeakUsage(weakUsage)
				r.recordDecision(DecisionWeakAccepted, weakReq.Model, "consumer stopped early", hot, 0, 0)
				return
			}
		}
		r.addWeakUsage(weakUsage)
		if canEscalate {
			r.recordDecision(DecisionEscalatedError, strongReq.Model, escalateErr.Error(), hot, 0, 0)
			r.streamStrong(ctx, &strongReq, reqTokens, r.cfg.MonotonicSticky, yield)
			return
		}
		r.recordDecision(DecisionWeakAccepted, weakReq.Model, "streamed weak response", hot, 0, 0)
	}
}

func (r *Router) streamStrong(
	ctx context.Context,
	req *model.Request,
	reqTokens int,
	markSticky bool,
	yield func(model.StreamEvent, error) bool,
) {
	var (
		strongUsage  model.Usage
		streamFailed bool
	)
	for ev, err := range r.cfg.Strong.Stream(ctx, req) {
		if err != nil {
			streamFailed = true
			r.addStrongUsage(strongUsage, 0, false)
			yield(model.StreamEvent{}, err)
			return
		}
		if ev.Usage != nil {
			strongUsage.Add(*ev.Usage)
		}
		if !yield(ev, nil) {
			r.addStrongUsage(strongUsage, 0, false)
			return
		}
	}
	if !streamFailed {
		warm := max(reqTokens, strongUsage.TotalInputTokens())
		r.addStrongUsage(strongUsage, warm, markSticky)
	}
}

func (r *Router) addWeakUsage(u model.Usage) {
	if u.TotalInputTokens() == 0 && u.OutputTokens == 0 && u.ReasoningTokens == 0 {
		return
	}
	r.mu.Lock()
	r.stats.WeakUsage.Add(u)
	r.mu.Unlock()
}

func (r *Router) addStrongUsage(u model.Usage, warmTokens int, markSticky bool) {
	r.mu.Lock()
	r.stats.StrongUsage.Add(u)
	if warmTokens > r.warmStrongTokens {
		r.warmStrongTokens = warmTokens
	}
	if markSticky && r.cfg.MonotonicSticky {
		r.stickyStrong = true
	}
	r.mu.Unlock()
}

func (r *Router) recordDecision(kind DecisionKind, mdl, reason string, hot int, keepUSD, swUSD float64) {
	r.mu.Lock()
	switch kind {
	case DecisionWeakAccepted:
		r.stats.WeakAccepted++
	case DecisionEscalatedVerifier:
		r.stats.EscalatedVerifier++
	case DecisionEscalatedError:
		r.stats.EscalatedError++
	case DecisionBypassedCacheLocality:
		r.stats.BypassedCacheLocality++
	case DecisionBypassedSticky:
		r.stats.BypassedSticky++
	case DecisionBypassedDirect:
		r.stats.BypassedDirect++
	}
	cb := r.cfg.OnDecision
	r.mu.Unlock()

	if cb != nil {
		cb(Decision{
			Kind:            kind,
			Model:           mdl,
			Reason:          reason,
			HotPrefixTokens: hot,
			KeepStrongUSD:   keepUSD,
			SwitchWeakUSD:   swUSD,
		})
	}
}

func (r *Router) estimateRequestTokens(req *model.Request) int {
	total := 0
	for _, sp := range req.System {
		total += r.est.EstimateText(sp.Text)
	}
	for _, t := range req.Tools {
		total += r.est.EstimateText(t.Name) + r.est.EstimateText(t.Description) + r.est.EstimateText(string(t.Parameters))
	}
	total += r.est.EstimateMessages(req.Messages)
	return total
}

func reqWithModel(req *model.Request, override string) model.Request {
	cp := *req
	if override != "" {
		cp.Model = override
	}
	return cp
}

func replayResponse(resp *model.Response, yield func(model.StreamEvent, error) bool) {
	if resp == nil {
		return
	}
	emittedToolCalls := 0
	for _, p := range resp.Message.Parts {
		switch p.Kind {
		case model.PartThinking:
			if p.Thinking != nil && (p.Thinking.Text != "" || p.Thinking.Signature != "") {
				tp := *p.Thinking
				if !yield(model.StreamEvent{Kind: model.EventThinkingDelta, Thinking: &tp}, nil) {
					return
				}
			}
		case model.PartText:
			if p.Text != "" {
				if !yield(model.StreamEvent{Kind: model.EventTextDelta, Text: p.Text}, nil) {
					return
				}
			}
		case model.PartToolUse:
			emittedToolCalls++
			if !yield(model.StreamEvent{
				Kind:       model.EventToolCallStart,
				ToolCallID: p.ToolCallID,
				ToolName:   p.ToolName,
			}, nil) {
				return
			}
			if !yield(model.StreamEvent{
				Kind: model.EventToolCallDone,
				ToolCall: &model.ToolCall{
					ID:    p.ToolCallID,
					Name:  p.ToolName,
					Input: p.ToolInput,
				},
			}, nil) {
				return
			}
		}
	}
	if emittedToolCalls == 0 {
		for _, tc := range resp.ToolCalls {
			if !yield(model.StreamEvent{Kind: model.EventToolCallStart, ToolCallID: tc.ID, ToolName: tc.Name}, nil) {
				return
			}
			tcCopy := tc
			if !yield(model.StreamEvent{Kind: model.EventToolCallDone, ToolCall: &tcCopy}, nil) {
				return
			}
		}
	}
	u := resp.Usage
	yield(model.StreamEvent{
		Kind:       model.EventDone,
		Usage:      &u,
		StopReason: resp.StopReason,
	}, nil)
}
