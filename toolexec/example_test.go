package toolexec_test

import (
	"context"
	"fmt"

	"github.com/VictorNaniii/harnesskit-go/tool"
	"github.com/VictorNaniii/harnesskit-go/toolexec"
)

func ExampleScheduler() {
	sched := &toolexec.Scheduler{MaxConcurrency: 4}
	calls := []toolexec.CallSpec{
		{
			ID: "1", Name: "write_a", Writes: []string{"fs:/repo/a.go"},
			Run: func(context.Context) (tool.Result, error) { return tool.Result{Text: "wrote a"}, nil },
		},
		{
			ID: "2", Name: "read_a", Reads: []string{"fs:/repo/a.go"},
			Run: func(context.Context) (tool.Result, error) { return tool.Result{Text: "read a"}, nil },
		},
	}

	res, _ := sched.Execute(context.Background(), calls)
	fmt.Println(res[0].Result.Text, "|", res[1].Result.Text)
	// Output:
	// wrote a | read a
}
