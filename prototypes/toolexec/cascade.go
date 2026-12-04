package toolexec

// CascadeParams parameterizes an offline ECST comparison between always-strong
// execution, an isolated cheap->verifier->strong cascade, and naive mid-thread
// model switching on a hot cached prefix.
type CascadeParams struct {
	StrongInUSDPerMTok  float64 // e.g., $3.00
	StrongOutUSDPerMTok float64 // e.g., $15.00
	WeakInUSDPerMTok    float64 // e.g., $0.25
	WeakOutUSDPerMTok   float64 // e.g., $1.25
	CacheWriteMult      float64 // e.g., 1.25
	CacheReadMult       float64 // e.g., 0.10
	SideTaskInputTokens int     // e.g., 2,000
	HotPrefixTokens     int     // e.g., 80,000 cached tokens on primary thread
	DeltaTurnTokens     int     // e.g., 500 new tokens on turn
	OutputTokens        int     // e.g., 400
}

// CascadeOutcome reports expected cost per successful task (ECST).
type CascadeOutcome struct {
	ExpectedCostUSD float64
	StrongOnlyUSD   float64
	ECST            float64
	SavingsRatio    float64
}

// SimulateIsolatedCascade computes expected cost and ECST when running a
// bounded side-task on a cheap model gated by a zero-cost deterministic Go
// verifier (with false-pass probability falsePass) before escalating to strong.
func SimulateIsolatedCascade(pWeakPass, falsePass float64, p CascadeParams) CascadeOutcome {
	weakCost := float64(p.SideTaskInputTokens)*(p.WeakInUSDPerMTok/1e6) +
		float64(p.OutputTokens)*(p.WeakOutUSDPerMTok/1e6)
	strongCost := float64(p.SideTaskInputTokens)*(p.StrongInUSDPerMTok/1e6) +
		float64(p.OutputTokens)*(p.StrongOutUSDPerMTok/1e6)

	// Verifier passes true positives (pWeakPass) + false positives (falsePass*(1-pWeakPass));
	// remaining failures escalate to strong (assumed accurate on escalation).
	escalateProb := (1.0 - pWeakPass) * (1.0 - falsePass)
	expectedCost := weakCost + escalateProb*strongCost
	successProb := pWeakPass + escalateProb
	if successProb <= 0 {
		successProb = 1e-9
	}
	return CascadeOutcome{
		ExpectedCostUSD: expectedCost,
		StrongOnlyUSD:   strongCost,
		ECST:            expectedCost / successProb,
		SavingsRatio:    1.0 - (expectedCost / strongCost),
	}
}

// MidThreadSwitchCost compares keeping turn T on a warm Strong cache against
// routing turn T to Weak (paying a full cold cache write on Weak!) on a long thread.
// Returns (keepStrongUSD, switchWeakUSD).
func MidThreadSwitchCost(p CascadeParams) (keepStrongUSD float64, switchWeakUSD float64) {
	strongIn := p.StrongInUSDPerMTok / 1e6
	strongOut := p.StrongOutUSDPerMTok / 1e6
	weakIn := p.WeakInUSDPerMTok / 1e6
	weakOut := p.WeakOutUSDPerMTok / 1e6

	// Staying on Strong reads HotPrefix at CacheReadMult (0.10x) + writes Delta.
	keepStrongUSD = float64(p.HotPrefixTokens)*strongIn*p.CacheReadMult +
		float64(p.DeltaTurnTokens)*strongIn*p.CacheWriteMult +
		float64(p.OutputTokens)*strongOut

	// Switching mid-thread to Weak pays a cold write of HotPrefix + Delta on Weak.
	switchWeakUSD = float64(p.HotPrefixTokens+p.DeltaTurnTokens)*weakIn*p.CacheWriteMult +
		float64(p.OutputTokens)*weakOut
	return keepStrongUSD, switchWeakUSD
}

// PrefixInputCrossoverRatio returns w / r: the minimum Strong/Weak input price
// ratio needed for a cold Weak input prefill to beat a warm Strong cache read.
func PrefixInputCrossoverRatio(cacheWriteMult, cacheReadMult float64) float64 {
	if cacheReadMult <= 0 {
		return 0
	}
	return cacheWriteMult / cacheReadMult
}
