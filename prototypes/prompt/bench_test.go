package prompt

import (
	"context"
	"slices"
	"testing"
	"time"
)

func BenchmarkContextCompile_40Turns(b *testing.B) {
	ctx := context.Background()
	workload := build40TurnCodingWorkload()
	store := NewMemArtifactStore()
	est := NewTokenEstimator()
	c := NewCompiler(Config{
		Policy:                PolicyIngestOffloadWatermarkMasking,
		TargetProvider:        ProviderAnthropic,
		TargetModel:           "claude-sonnet",
		OffloadThresholdBytes: 8 << 10,
		WindowTokens:          14000,
	}, store, est)

	b.ReportAllocs()
	for b.Loop() {
		res, err := c.Compile(ctx, workload)
		if err != nil || len(res.Messages) == 0 {
			b.Fatal(err)
		}
	}
}

func BenchmarkTokenEstimator_4KiB(b *testing.B) {
	est := NewTokenEstimator()
	sample := build40TurnCodingWorkload().TurnGroups[4].Messages[1].Parts[0].Text[:4096]

	b.ReportAllocs()
	for b.Loop() {
		if n := est.EstimateText(sample); n == 0 {
			b.Fatal("zero tokens")
		}
	}
}

func BenchmarkArtifactOffloadAndGrep(b *testing.B) {
	ctx := context.Background()
	store := NewMemArtifactStore()
	raw := []byte(build40TurnCodingWorkload().TurnGroups[4].Messages[1].Parts[0].Text)

	b.ReportAllocs()
	for b.Loop() {
		meta, err := store.Put(ctx, raw)
		if err != nil {
			b.Fatal(err)
		}
		hits, err := Grep(ctx, store, meta.ID, "FAIL:", 1)
		if err != nil || len(hits) == 0 {
			b.Fatal(err)
		}
	}
}

func TestContextCompileLatencyPercentiles(t *testing.T) {
	ctx := context.Background()
	workload := build40TurnCodingWorkload()
	store := NewMemArtifactStore()
	est := NewTokenEstimator()
	c := NewCompiler(Config{
		Policy:                PolicyIngestOffloadWatermarkMasking,
		TargetProvider:        ProviderAnthropic,
		TargetModel:           "claude-sonnet",
		OffloadThresholdBytes: 8 << 10,
		WindowTokens:          14000,
	}, store, est)

	// Warm store once for steady-state projection check.
	if _, err := c.Compile(ctx, workload); err != nil {
		t.Fatal(err)
	}

	const runs = 200
	durs := make([]time.Duration, runs)
	for i := range runs {
		start := time.Now()
		if _, err := c.Compile(ctx, workload); err != nil {
			t.Fatal(err)
		}
		durs[i] = time.Since(start)
	}
	slices.Sort(durs)
	t.Logf("Compile 40-turn workload (%d runs): P50=%s P95=%s",
		runs, durs[runs*50/100], durs[runs*95/100])
}
