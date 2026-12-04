package prompt

import (
	"fmt"
	"strings"
	"testing"

	"github.com/VictorNaniii/harnesskit-go/session"
)

func buildTestLogSample() []byte {
	var b strings.Builder
	for i := range 340 {
		if i == 170 {
			b.WriteString("--- FAIL: TestOrderBook (0.04s)\n    order_test.go:88: expected status 200, got 503\n")
		} else {
			fmt.Fprintf(&b, "=== RUN   TestUnitCase_%03d\n--- PASS: TestUnitCase_%03d (0.00s)\n", i, i)
		}
	}
	return []byte(b.String())
}

func BenchmarkExtractGoTestSummary(b *testing.B) {
	raw := buildTestLogSample()
	b.ReportAllocs()
	for b.Loop() {
		hits := ExtractGoTestSummary(raw)
		if len(hits) == 0 {
			b.Fatal("expected failure hits")
		}
	}
}

func BenchmarkFormatOffloadStub(b *testing.B) {
	raw := buildTestLogSample()
	meta := session.ArtifactMeta{ID: "art_0123456789ab", Bytes: len(raw), Lines: 681}
	b.ReportAllocs()
	for b.Loop() {
		s := FormatOffloadStub(meta, raw, 4, 4)
		if len(s) == 0 {
			b.Fatal("empty stub")
		}
	}
}
