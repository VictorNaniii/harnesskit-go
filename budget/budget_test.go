package budget

import (
	"fmt"
	"math"
	"sync"
	"testing"

	"github.com/VictorNaniii/harnesskit-go/model"
)

func approxEq(a, b float64) bool {
	return math.Abs(a-b) < 1e-9
}

func TestPricingCacheSplitsAndReasoning(t *testing.T) {
	u := model.Usage{
		InputTokens:        100_000,
		CacheWrite5mTokens: 200_000,
		CacheWrite1hTokens: 100_000,
		CacheReadTokens:    1_000_000,
		OutputTokens:       10_000,
		ReasoningTokens:    5_000,
	}
	bd := EstimateCost(u, AnthropicSonnet)
	// Expected ($3/MTok in, $15/MTok out):
	// Input: 0.1 * 3 = 0.30
	// Write5m: 0.2 * 3 * 1.25 = 0.75
	// Write1h: 0.1 * 3 * 2.00 = 0.60
	// Read: 1.0 * 3 * 0.10 = 0.30
	// Output: 0.01 * 15 = 0.15
	// Reasoning: 0.005 * 15 = 0.075
	// Total: 2.175
	if !approxEq(bd.InputUSD, 0.30) || !approxEq(bd.CacheWrite5mUSD, 0.75) ||
		!approxEq(bd.CacheWrite1hUSD, 0.60) || !approxEq(bd.CacheReadUSD, 0.30) ||
		!approxEq(bd.OutputUSD, 0.15) || !approxEq(bd.ReasoningUSD, 0.075) ||
		!approxEq(bd.TotalUSD, 2.175) {
		t.Fatalf("unexpected AnthropicSonnet breakdown: %+v", bd)
	}

	local := EstimateCost(u, FreeLocal)
	if local.TotalUSD != 0 {
		t.Fatalf("expected FreeLocal cost 0, got %v", local.TotalUSD)
	}
}

func TestLedgerSoftHardEnvelopes(t *testing.T) {
	root := NewLedger(Envelope{
		SoftLimitUSD: 0.010,
		HardLimitUSD: 0.025,
	})

	// 1st call: 1000 out tokens @ $15/MTok = $0.015 -> crosses SoftLimit, under HardLimit.
	st, err := root.Record(model.Usage{OutputTokens: 1000}, AnthropicSonnet)
	if err != nil || st != StatusSoftLimit {
		t.Fatalf("expected StatusSoftLimit with nil err, got st=%s err=%v", st, err)
	}
	if root.Check() != StatusSoftLimit {
		t.Fatalf("expected Check() == StatusSoftLimit")
	}

	// 2nd call: another $0.015 -> $0.030 >= HardLimitUSD ($0.025).
	st, err = root.Record(model.Usage{OutputTokens: 1000}, AnthropicSonnet)
	if st != StatusHardLimit || !IsExceeded(err) {
		t.Fatalf("expected StatusHardLimit + IsExceeded(err), got st=%s err=%v", st, err)
	}
}

func TestLedgerConcurrentChildrenRollup(t *testing.T) {
	root := NewLedger(Envelope{HardLimitUSD: 10.0})

	var wg sync.WaitGroup
	for i := range 8 {
		child := root.Child(fmt.Sprintf("worker-%d", i))
		wg.Go(func() {
			for range 5 {
				_, err := child.Record(model.Usage{
					InputTokens:     1000,
					CacheReadTokens: 9000,
					OutputTokens:    100,
				}, AnthropicSonnet)
				if err != nil {
					t.Errorf("unexpected budget error: %v", err)
				}
				_ = root.Snapshot()
			}
		})
	}
	wg.Wait()

	snap := root.Snapshot()
	if snap.Calls != 40 {
		t.Fatalf("expected 40 rolled-up calls, got %d", snap.Calls)
	}
	if snap.Usage.InputTokens != 40_000 || snap.Usage.CacheReadTokens != 360_000 || snap.Usage.OutputTokens != 4_000 {
		t.Fatalf("unexpected rolled-up usage: %+v", snap.Usage)
	}
	if !approxEq(snap.CacheHitRate, 0.90) {
		t.Fatalf("expected 0.90 cache hit rate, got %v", snap.CacheHitRate)
	}
	if len(snap.Children) != 8 {
		t.Fatalf("expected 8 child snapshots, got %d", len(snap.Children))
	}
}

func TestGeminiPriceSchedules(t *testing.T) {
	u := model.Usage{
		InputTokens:     1_000_000,
		CacheReadTokens: 1_000_000,
		OutputTokens:    100_000,
		ReasoningTokens: 50_000,
	}

	pro := EstimateCost(u, GeminiPro)
	// $1.25 + $0.3125 + $1.00 + $0.50 = $3.0625
	if !approxEq(pro.CacheReadUSD, 0.3125) || !approxEq(pro.ReasoningUSD, 0.50) || !approxEq(pro.TotalUSD, 3.0625) {
		t.Fatalf("unexpected GeminiPro breakdown: %+v", pro)
	}

	flash := EstimateCost(u, GeminiFlash)
	// $0.30 + $0.075 + $0.25 + $0.125 = $0.75
	if !approxEq(flash.CacheReadUSD, 0.075) || !approxEq(flash.ReasoningUSD, 0.125) || !approxEq(flash.TotalUSD, 0.75) {
		t.Fatalf("unexpected GeminiFlash breakdown: %+v", flash)
	}
}
