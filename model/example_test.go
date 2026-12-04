package model_test

import (
	"context"
	"fmt"
	"iter"

	"github.com/VictorNaniii/harnesskit-go/model"
)

type echoProvider struct{}

func (echoProvider) Stream(_ context.Context, req *model.Request) iter.Seq2[model.StreamEvent, error] {
	return func(yield func(model.StreamEvent, error) bool) {
		if !yield(model.StreamEvent{Kind: model.EventTextDelta, Text: "Hello from " + req.Model}, nil) {
			return
		}
		yield(model.StreamEvent{
			Kind:       model.EventDone,
			Usage:      &model.Usage{InputTokens: 12, OutputTokens: 5},
			StopReason: model.StopEndTurn,
		}, nil)
	}
}

func ExampleCollect() {
	resp, err := model.Collect(context.Background(), echoProvider{}, &model.Request{
		Model:       "demo-model",
		Temperature: new(0.2),
		Messages: []model.Message{
			{Role: model.RoleUser, Parts: []model.Part{{Kind: model.PartText, Text: "Hi"}}},
		},
	})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(resp.Message.Parts[0].Text)
	// Output:
	// Hello from demo-model
}
