package harness_test

import (
	"context"
	"fmt"
	"iter"

	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/model"
)

type demoProvider struct{}

func (demoProvider) Stream(_ context.Context, _ *model.Request) iter.Seq2[model.StreamEvent, error] {
	return func(yield func(model.StreamEvent, error) bool) {
		if !yield(model.StreamEvent{Kind: model.EventTextDelta, Text: "Ready."}, nil) {
			return
		}
		yield(model.StreamEvent{Kind: model.EventDone, StopReason: model.StopEndTurn}, nil)
	}
}

func ExampleRunner() {
	r := harness.New(demoProvider{}, harness.Config{Model: "demo"})
	res, err := r.Run(context.Background(), harness.RunInput{Prompt: "Ping"})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(res.FinalText)
	// Output:
	// Ready.
}
