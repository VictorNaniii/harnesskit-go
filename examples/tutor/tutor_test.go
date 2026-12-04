package main

import (
	"context"
	"testing"
)

func TestTutorExample(t *testing.T) {
	sum, err := runTutorDemo(context.Background())
	if err != nil {
		t.Fatalf("runTutorDemo error: %v", err)
	}
	if sum.Phase != "teacher" {
		t.Fatalf("expected teacher phase, got %q", sum.Phase)
	}
	if sum.BlockedQuiz != 1 || len(sum.DeliveredProse) != 1 {
		t.Fatalf("expected NarrationGuard block=1 and prose=1, got blocked=%d delivered=%d", sum.BlockedQuiz, len(sum.DeliveredProse))
	}
	if !sum.MainPrefixSame {
		t.Fatalf("side-chat fork changed main branch prefix hash")
	}
	if sum.Oracle.PrefixBusts != 0 || sum.Result.LLMCalls != 5 {
		t.Fatalf("unexpected oracle or call count: oracle=%+v calls=%d", sum.Oracle, sum.Result.LLMCalls)
	}
}
