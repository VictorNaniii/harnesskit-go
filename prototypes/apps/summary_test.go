package apps

import "testing"

func TestValidationSummary(t *testing.T) {
	tutor := runTutorApp(t)
	research := runResearchApp(t)
	coding := runCodingApp(t)

	t.Logf("APP1_TUTOR:    LLMCalls=%d Turns=%d ActualTok=%d HitRate=%.1f%% CostUSD=$%.5f",
		tutor.LLMCalls, tutor.Turns, tutor.Report.TotalActualTokens, tutor.Report.CacheHitRate*100, tutor.Report.TotalCostUSD)
	t.Logf("APP2_RESEARCH: Subagents=4 DocReads=12 ActualFetches=%d BlackboardHits=%d SharedTok=%d HitRate=%.1f%% CostUSD=$%.5f",
		research.ActualDocFetches, research.BlackboardHits, research.SharedOracle.TotalActualTokens,
		research.SharedOracle.CacheHitRate*100, research.SharedOracle.TotalCostUSD)
	t.Logf("APP3_CODING:   LLMCalls=%d NaiveCalls=%d AutoChecks=%d LoopBroken=%v SandboxBlocked=%v ActualTok=%d HitRate=%.1f%% CostUSD=$%.5f",
		coding.Result.LLMCalls, coding.NaiveLLMCalls, coding.AutoChecksRan, coding.Result.LoopBroken,
		coding.SandboxBlocked, coding.Result.Report.TotalActualTokens, coding.Result.Report.CacheHitRate*100, coding.Result.Report.TotalCostUSD)
}
