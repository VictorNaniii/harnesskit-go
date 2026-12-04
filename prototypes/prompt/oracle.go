package prompt

import (
	"crypto/sha256"
	"encoding/json"
)

// PricingProfile models a provider's prompt-caching rules and per-MTok pricing.
type PricingProfile struct {
	Name               string
	InputUSDPerMTok    float64
	OutputUSDPerMTok   float64
	CacheWriteMult     float64
	CacheReadMult      float64
	MinCacheTokens     int
	BlockQuantize      int // e.g., 128 for OpenAI; 1 for byte/message exact prefix
}

var (
	// AnthropicSonnet5m models Claude Sonnet 5-minute ephemeral prompt caching.
	AnthropicSonnet5m = PricingProfile{
		Name:             "Anthropic-5m",
		InputUSDPerMTok:  3.00,
		OutputUSDPerMTok: 15.00,
		CacheWriteMult:   1.25,
		CacheReadMult:    0.10,
		MinCacheTokens:   1024,
		BlockQuantize:    1,
	}
	// OpenAIAutoCache models OpenAI automatic 128-token block prefix caching.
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

// TurnBilling captures simulated token and USD costs for a single request.
type TurnBilling struct {
	ActualInputTokens int
	CacheReadTokens   int
	CacheWriteTokens  int
	UncachedTokens    int
	OutputTokens      int
	CostUSD           float64
	PrefixBust        bool
}

// OracleReport summarizes cache efficiency across a multi-turn trajectory.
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

type cachedSlot struct {
	msgHashes []msgSpan
}

type msgSpan struct {
	hash   [32]byte
	tokens int
}

// CacheOracle is a deterministic offline prefix-cache and billing simulator.
type CacheOracle struct {
	profile           PricingProfile
	est               *TokenEstimator
	cache             [][]msgSpan
	report            OracleReport
	prevCachedEndToks int
}

// NewCacheOracle creates a CacheOracle for profile.
func NewCacheOracle(policy string, profile PricingProfile, est *TokenEstimator) *CacheOracle {
	if est == nil {
		est = NewTokenEstimator()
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

// Record simulates billing and prefix matching for one compiled request.
// expectedCompaction suppresses counting a planned watermark compaction as an
// unintended prefix bust.
func (o *CacheOracle) Record(req *CompiledRequest, outputTokens int, expectedCompaction bool) TurnBilling {
	spans := make([]msgSpan, len(req.Messages))
	totalTokens := 0
	for i, m := range req.Messages {
		b, _ := json.Marshal(m)
		tok := o.est.EstimateMessages([]Message{m})
		spans[i] = msgSpan{
			hash:   sha256.Sum256(b),
			tokens: tok,
		}
		totalTokens += tok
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

	// Detect unintended prefix bust: previously cached prefix at last breakpoint
	// failed to hit on this turn without an explicit watermark compaction event.
	bust := false
	if o.report.Turns > 0 && !expectedCompaction && o.prevCachedEndToks >= o.profile.MinCacheTokens && bestLCP < o.prevCachedEndToks {
		bust = true
		o.report.PrefixBusts++
	}

	// Record new prefixes at cache breakpoints (or full message array for OpenAI).
	cachedEndToks := 0
	if len(req.Breakpoints) > 0 {
		for _, bp := range req.Breakpoints {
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

// Report returns the cumulative CacheOracle statistics.
func (o *CacheOracle) Report() OracleReport {
	return o.report
}
