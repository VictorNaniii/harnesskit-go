package harnesstest

import (
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/prompt"
)

// PricingProfile models provider prompt-caching rules and per-MTok rates for
// offline simulation.
type PricingProfile struct {
	Name             string
	InputUSDPerMTok  float64
	OutputUSDPerMTok float64
	CacheWriteMult   float64
	CacheReadMult    float64
	MinCacheTokens   int
	BlockQuantize    int
}

var (
	// AnthropicSonnet5m simulates 5-minute ephemeral caching (1.25x write, 0.10x read).
	AnthropicSonnet5m = PricingProfile{
		Name:             "Anthropic-5m",
		InputUSDPerMTok:  3.00,
		OutputUSDPerMTok: 15.00,
		CacheWriteMult:   1.25,
		CacheReadMult:    0.10,
		MinCacheTokens:   1024,
		BlockQuantize:    1,
	}

	// AnthropicSonnet1h simulates 1-hour ephemeral caching (2.00x write, 0.10x read).
	AnthropicSonnet1h = PricingProfile{
		Name:             "Anthropic-1h",
		InputUSDPerMTok:  3.00,
		OutputUSDPerMTok: 15.00,
		CacheWriteMult:   2.00,
		CacheReadMult:    0.10,
		MinCacheTokens:   1024,
		BlockQuantize:    1,
	}

	// OpenAIAutoCache simulates automatic 128-token block prefix caching.
	OpenAIAutoCache = PricingProfile{
		Name:             "OpenAI-Auto",
		InputUSDPerMTok:  2.50,
		OutputUSDPerMTok: 10.00,
		CacheWriteMult:   1.00,
		CacheReadMult:    0.50,
		MinCacheTokens:   1024,
		BlockQuantize:    128,
	}
)

// TurnBilling captures simulated token and USD costs for one compiled request.
type TurnBilling struct {
	ActualInputTokens int
	CacheReadTokens   int
	CacheWriteTokens  int
	UncachedTokens    int
	OutputTokens      int
	CostUSD           float64
	PrefixBust        bool
}

// OracleReport summarizes cumulative offline cache and cost metrics.
type OracleReport struct {
	Policy             string
	Profile            string
	Turns              int
	TotalActualTokens  int
	TotalCacheReadTok  int
	TotalCacheWriteTok int
	TotalUncachedTok   int
	TotalOutputTokens  int
	CacheHitRate       float64
	PrefixBusts        int
	TotalCostUSD       float64
}

type msgSpan struct {
	hash   [32]byte
	tokens int
}

// CacheOracle simulates provider prefix matching and billing offline.
type CacheOracle struct {
	profile           PricingProfile
	est               *prompt.TokenEstimator
	cache             [][]msgSpan
	report            OracleReport
	prevCachedEndToks int
}

// NewCacheOracle constructs a CacheOracle for policy and profile.
func NewCacheOracle(policy string, profile PricingProfile, est *prompt.TokenEstimator) *CacheOracle {
	if est == nil {
		est = prompt.NewTokenEstimator()
	}
	return &CacheOracle{
		profile: profile,
		est:     est,
		report: OracleReport{
			Policy:  policy,
			Profile: profile.Name,
		},
	}
}

// Record simulates billing and longest-common-prefix hits for req.
func (o *CacheOracle) Record(req *prompt.CompiledRequest, outputTokens int, expectedCompaction bool) TurnBilling {
	if req == nil {
		return TurnBilling{}
	}
	spans := make([]msgSpan, len(req.Messages))
	for i, m := range req.Messages {
		b := hashableMessageJSON(m)
		spans[i] = msgSpan{
			hash:   sha256.Sum256(b),
			tokens: o.est.EstimateMessages([]model.Message{m}),
		}
	}
	return o.recordSpans(spans, req.Breakpoints, outputTokens, expectedCompaction)
}

// RecordRequest simulates billing and longest-common-prefix hits for a full
// provider request in prefix order (Tools, System, Messages), mapping system
// CacheBreakpoint entries and req.Breakpoints into span indices.
func (o *CacheOracle) RecordRequest(req *model.Request, outputTokens int, expectedCompaction bool) TurnBilling {
	if req == nil {
		return TurnBilling{}
	}
	spans := make([]msgSpan, 0, len(req.Tools)+len(req.System)+len(req.Messages))
	var breakpoints []int

	for _, t := range req.Tools {
		b := hashableToolJSON(t)
		spans = append(spans, msgSpan{
			hash:   hashLabeledSpan("tool", b),
			tokens: o.est.EstimateText(string(b)),
		})
	}
	for _, sp := range req.System {
		b, _ := json.Marshal(sp)
		spans = append(spans, msgSpan{
			hash:   hashLabeledSpan("sys", b),
			tokens: o.est.EstimateText(sp.Text),
		})
		if sp.CacheBreakpoint {
			breakpoints = append(breakpoints, len(spans)-1)
		}
	}

	msgOffset := len(spans)
	for _, m := range req.Messages {
		b := hashableMessageJSON(m)
		spans = append(spans, msgSpan{
			hash:   hashLabeledSpan("msg", b),
			tokens: o.est.EstimateMessages([]model.Message{m}),
		})
	}
	for _, bp := range req.Breakpoints {
		if bp >= 0 && bp < len(req.Messages) {
			breakpoints = append(breakpoints, msgOffset+bp)
		}
	}
	return o.recordSpans(spans, breakpoints, outputTokens, expectedCompaction)
}

// hashableRaw returns raw unchanged when it is valid JSON, otherwise its
// contents re-encoded as a JSON string, so json.Marshal never fails on it.
func hashableRaw(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || json.Valid(raw) {
		return raw
	}
	quoted, _ := json.Marshal(string(raw))
	return quoted
}

// hashableMessageJSON encodes m deterministically for prefix hashing. Invalid
// tool input (for example a truncated streamed tool call) would make
// json.Marshal fail and the message hash as empty, so distinct prefixes would
// collide and the oracle would report false cache hits.
func hashableMessageJSON(m model.Message) []byte {
	if b, err := json.Marshal(m); err == nil {
		return b
	}
	c := model.Message{Role: m.Role, Parts: make([]model.Part, len(m.Parts))}
	copy(c.Parts, m.Parts)
	for i := range c.Parts {
		c.Parts[i].ToolInput = hashableRaw(c.Parts[i].ToolInput)
	}
	b, _ := json.Marshal(c)
	return b
}

// hashableToolJSON encodes t deterministically for prefix hashing, tolerating
// invalid Parameters JSON in the same way as hashableMessageJSON.
func hashableToolJSON(t model.ToolSpec) []byte {
	t.Parameters = hashableRaw(t.Parameters)
	b, _ := json.Marshal(t)
	return b
}

func hashLabeledSpan(tag string, payload []byte) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(tag))
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write(payload)
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

func (o *CacheOracle) recordSpans(spans []msgSpan, breakpoints []int, outputTokens int, expectedCompaction bool) TurnBilling {
	totalTokens := 0
	for _, s := range spans {
		totalTokens += s.tokens
	}

	bestLCP := 0
	for _, cached := range o.cache {
		lcp := 0
		limit := min(len(cached), len(spans))
		for i := range limit {
			if cached[i].hash != spans[i].hash {
				break
			}
			lcp += spans[i].tokens
		}
		if lcp > bestLCP {
			bestLCP = lcp
		}
	}

	if o.profile.BlockQuantize > 1 {
		bestLCP = (bestLCP / o.profile.BlockQuantize) * o.profile.BlockQuantize
	}
	if bestLCP < o.profile.MinCacheTokens {
		bestLCP = 0
	}

	var cacheRead, cacheWrite, uncached int
	if bestLCP > 0 {
		cacheRead = min(bestLCP, totalTokens)
		cacheWrite = totalTokens - cacheRead
	} else if totalTokens >= o.profile.MinCacheTokens {
		cacheWrite = totalTokens
	} else {
		uncached = totalTokens
	}

	bust := false
	if o.report.Turns > 0 && !expectedCompaction && o.prevCachedEndToks >= o.profile.MinCacheTokens && bestLCP < o.prevCachedEndToks {
		bust = true
		o.report.PrefixBusts++
	}

	cachedEndToks := 0
	if len(breakpoints) > 0 {
		for _, bp := range breakpoints {
			if bp >= 0 && bp < len(spans) {
				cp := make([]msgSpan, bp+1)
				copy(cp, spans[:bp+1])
				o.cache = append(o.cache, cp)
				tokSum := 0
				for _, s := range cp {
					tokSum += s.tokens
				}
				if tokSum > cachedEndToks {
					cachedEndToks = tokSum
				}
			}
		}
	} else {
		cp := make([]msgSpan, len(spans))
		copy(cp, spans)
		o.cache = append(o.cache, cp)
		cachedEndToks = totalTokens
	}
	if o.profile.BlockQuantize > 1 {
		cachedEndToks = (cachedEndToks / o.profile.BlockQuantize) * o.profile.BlockQuantize
	}
	o.prevCachedEndToks = cachedEndToks

	inPrice := o.profile.InputUSDPerMTok / 1e6
	outPrice := o.profile.OutputUSDPerMTok / 1e6
	cost := float64(uncached)*inPrice +
		float64(cacheWrite)*inPrice*o.profile.CacheWriteMult +
		float64(cacheRead)*inPrice*o.profile.CacheReadMult +
		float64(outputTokens)*outPrice

	o.report.Turns++
	o.report.TotalActualTokens += totalTokens
	o.report.TotalCacheReadTok += cacheRead
	o.report.TotalCacheWriteTok += cacheWrite
	o.report.TotalUncachedTok += uncached
	o.report.TotalOutputTokens += outputTokens
	o.report.TotalCostUSD += cost
	if o.report.TotalActualTokens > 0 {
		o.report.CacheHitRate = float64(o.report.TotalCacheReadTok) / float64(o.report.TotalActualTokens)
	}

	return TurnBilling{
		ActualInputTokens: totalTokens,
		CacheReadTokens:   cacheRead,
		CacheWriteTokens:  cacheWrite,
		UncachedTokens:    uncached,
		OutputTokens:      outputTokens,
		CostUSD:           cost,
		PrefixBust:        bust,
	}
}

// Report returns cumulative CacheOracle statistics.
func (o *CacheOracle) Report() OracleReport {
	return o.report
}

// AssertPrefixStable fails t if before and after differ at prefix tier (0..3).
func AssertPrefixStable(t testing.TB, before, after *prompt.CompiledRequest, tier int) {
	t.Helper()
	if before == nil || after == nil {
		t.Fatalf("AssertPrefixStable: nil request (before=%v after=%v)", before == nil, after == nil)
	}
	if tier < 0 || tier >= len(before.PrefixHashes) {
		t.Fatalf("AssertPrefixStable: invalid tier %d", tier)
	}
	if before.PrefixHashes[tier] != after.PrefixHashes[tier] {
		t.Fatalf("prefix hash drifted at tier %d: %x != %x",
			tier, before.PrefixHashes[tier][:8], after.PrefixHashes[tier][:8])
	}
}
