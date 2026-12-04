package budget

import "github.com/VictorNaniii/harnesskit-go/model"

// PriceSchedule defines per-million-token prices (USD) and prompt-cache
// billing multipliers for a model tier.
//
// Predefined schedules are reference defaults; callers should override values
// for custom deployments or updated provider pricing.
type PriceSchedule struct {
	Name                   string
	InputPerMTok           float64
	OutputPerMTok          float64
	CacheWrite5mMult       float64
	CacheWrite1hMult       float64
	CacheReadMult          float64
	ReasoningOutputPerMTok float64 // defaults to OutputPerMTok when 0
}

var (
	// AnthropicSonnet models reference Claude Sonnet API cache-tier pricing.
	AnthropicSonnet = PriceSchedule{
		Name:             "anthropic-sonnet",
		InputPerMTok:     3.00,
		OutputPerMTok:    15.00,
		CacheWrite5mMult: 1.25,
		CacheWrite1hMult: 2.00,
		CacheReadMult:    0.10,
	}

	// AnthropicHaiku models reference Claude Haiku API cache-tier pricing.
	AnthropicHaiku = PriceSchedule{
		Name:             "anthropic-haiku",
		InputPerMTok:     1.00,
		OutputPerMTok:    5.00,
		CacheWrite5mMult: 1.25,
		CacheWrite1hMult: 2.00,
		CacheReadMult:    0.10,
	}

	// OpenAIGPT5 models reference OpenAI automatic prefix-cache pricing.
	OpenAIGPT5 = PriceSchedule{
		Name:             "openai-gpt5",
		InputPerMTok:     2.50,
		OutputPerMTok:    10.00,
		CacheWrite5mMult: 1.00,
		CacheWrite1hMult: 1.00,
		CacheReadMult:    0.50,
	}

	// GeminiPro models reference Gemini Pro context-caching pricing.
	GeminiPro = PriceSchedule{
		Name:             "gemini-pro",
		InputPerMTok:     1.25,
		OutputPerMTok:    10.00,
		CacheWrite5mMult: 1.00,
		CacheWrite1hMult: 1.00,
		CacheReadMult:    0.25,
	}

	// GeminiFlash models reference Gemini Flash context-caching pricing.
	GeminiFlash = PriceSchedule{
		Name:             "gemini-flash",
		InputPerMTok:     0.30,
		OutputPerMTok:    2.50,
		CacheWrite5mMult: 1.00,
		CacheWrite1hMult: 1.00,
		CacheReadMult:    0.25,
	}

	// FreeLocal models zero-API-cost local inference endpoints.
	FreeLocal = PriceSchedule{
		Name: "local-free",
	}
)

// CostBreakdown separates USD spend across uncached input, 5m/1h cache writes,
// cache reads, visible output, and reasoning output tokens.
type CostBreakdown struct {
	InputUSD        float64
	CacheWrite5mUSD float64
	CacheWrite1hUSD float64
	CacheReadUSD    float64
	OutputUSD       float64
	ReasoningUSD    float64
	TotalUSD        float64
}

// Add accumulates b into c.
func (c *CostBreakdown) Add(b CostBreakdown) {
	c.InputUSD += b.InputUSD
	c.CacheWrite5mUSD += b.CacheWrite5mUSD
	c.CacheWrite1hUSD += b.CacheWrite1hUSD
	c.CacheReadUSD += b.CacheReadUSD
	c.OutputUSD += b.OutputUSD
	c.ReasoningUSD += b.ReasoningUSD
	c.TotalUSD += b.TotalUSD
}

// EstimateCost computes USD cost for u under schedule s.
// OutputTokens and ReasoningTokens are billed distinctly (ReasoningTokens
// uses ReasoningOutputPerMTok, falling back to OutputPerMTok when unset).
func EstimateCost(u model.Usage, s PriceSchedule) CostBreakdown {
	inRate := s.InputPerMTok / 1e6
	outRate := s.OutputPerMTok / 1e6
	reasonRate := s.ReasoningOutputPerMTok / 1e6
	if s.ReasoningOutputPerMTok == 0 {
		reasonRate = outRate
	}

	w5m := s.CacheWrite5mMult
	if w5m == 0 && s.InputPerMTok > 0 {
		w5m = 1.0
	}
	w1h := s.CacheWrite1hMult
	if w1h == 0 && s.InputPerMTok > 0 {
		w1h = 1.0
	}

	bd := CostBreakdown{
		InputUSD:        float64(u.InputTokens) * inRate,
		CacheWrite5mUSD: float64(u.CacheWrite5mTokens) * inRate * w5m,
		CacheWrite1hUSD: float64(u.CacheWrite1hTokens) * inRate * w1h,
		CacheReadUSD:    float64(u.CacheReadTokens) * inRate * s.CacheReadMult,
		OutputUSD:       float64(u.OutputTokens) * outRate,
		ReasoningUSD:    float64(u.ReasoningTokens) * reasonRate,
	}
	bd.TotalUSD = bd.InputUSD + bd.CacheWrite5mUSD + bd.CacheWrite1hUSD +
		bd.CacheReadUSD + bd.OutputUSD + bd.ReasoningUSD
	return bd
}
