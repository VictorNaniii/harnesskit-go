package toolexec

import (
	"context"
	"testing"

	"github.com/VictorNaniii/harnesskit-go/tool"
)

func buildBenchDAGBatch() []CallSpec {
	noop := func(context.Context) (tool.Result, error) {
		return tool.Result{Text: "ok"}, nil
	}
	return []CallSpec{
		{ID: "0", Name: "write_a", Writes: []string{"fs:/repo/a.go"}, Run: noop},
		{ID: "1", Name: "write_b", Writes: []string{"fs:/repo/b.go"}, Run: noop},
		{ID: "2", Name: "write_c", Writes: []string{"fs:/repo/c.go"}, Run: noop},
		{ID: "3", Name: "read_d", Reads: []string{"fs:/repo/d.go"}, Run: noop},
		{ID: "4", Name: "read_a", Reads: []string{"fs:/repo/a.go"}, Run: noop},
		{ID: "5", Name: "read_e", Reads: []string{"fs:/repo/e.go"}, Run: noop},
		{ID: "6", Name: "write_f", Writes: []string{"fs:/repo/f.go"}, Run: noop},
		{ID: "7", Name: "read_b", Reads: []string{"fs:/repo/b.go"}, Run: noop},
	}
}

func BenchmarkSchedulerMixedDAG(b *testing.B) {
	calls := buildBenchDAGBatch()
	sched := &Scheduler{MaxConcurrency: 8}
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		res, _ := sched.Execute(ctx, calls)
		if len(res) != 8 {
			b.Fatal("unexpected results count")
		}
	}
}
