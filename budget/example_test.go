package budget_test

import (
	"fmt"

	"github.com/VictorNaniii/harnesskit-go/budget"
	"github.com/VictorNaniii/harnesskit-go/model"
)

func ExampleLedger() {
	root := budget.NewLedger(budget.Envelope{
		SoftLimitUSD: 1.00,
		HardLimitUSD: 5.00,
	})
	worker := root.Child("researcher-1")

	_, _ = worker.Record(model.Usage{
		InputTokens:     100_000,
		CacheReadTokens: 900_000,
		OutputTokens:    10_000,
	}, budget.AnthropicSonnet)

	snap := root.Snapshot()
	fmt.Printf("calls=%d hit_rate=%.2f cost=$%.2f\n", snap.Calls, snap.CacheHitRate, snap.Cost.TotalUSD)
	// Output:
	// calls=1 hit_rate=0.90 cost=$0.72
}
