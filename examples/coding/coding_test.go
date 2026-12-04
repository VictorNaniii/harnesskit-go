package main

import (
	"context"
	"testing"
)

func TestCodingExample(t *testing.T) {
	sum, err := runCodingDemo(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("runCodingDemo error: %v", err)
	}
	if !sum.SandboxBlocked {
		t.Fatalf("expected os.OpenRoot to block traversal")
	}
	if sum.AutoChecksRan != 2 {
		t.Fatalf("expected 2 FSM auto-checks, got %d", sum.AutoChecksRan)
	}
	if !sum.ReadSawWritten {
		t.Fatalf("expected dependent read_file(a.go) to observe written a.go contents")
	}
	if !sum.Result.LoopBroken {
		t.Fatalf("expected LoopDetector to break stuck run_check repeats")
	}
}
