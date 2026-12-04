package main

import (
	"context"
	"testing"
)

func TestResearchExample(t *testing.T) {
	sum, err := runResearchDemo(context.Background())
	if err != nil {
		t.Fatalf("runResearchDemo error: %v", err)
	}
	if sum.ActualFetches != 6 || sum.BlackboardHits != 6 {
		t.Fatalf("expected 6 real fetches and 6 blackboard hits, got fetches=%d hits=%d", sum.ActualFetches, sum.BlackboardHits)
	}
	if sum.Oracle.CacheHitRate < 0.70 {
		t.Fatalf("expected shared KV cache hit rate >=70%%, got %.1f%%", sum.Oracle.CacheHitRate*100)
	}
	if len(sum.Ledger.Children) != 4 || sum.Ledger.Calls != 8 {
		t.Fatalf("unexpected ledger child rollup: %+v", sum.Ledger)
	}
}
