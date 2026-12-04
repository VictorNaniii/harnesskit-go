package session_test

import (
	"context"
	"fmt"

	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/session"
)

func ExampleTree() {
	ctx := context.Background()
	tree := session.NewTree("main", "prober")

	head, _ := tree.AppendGroup(ctx, "main", session.TurnGroup{
		ID: "t1",
		Messages: []model.Message{
			{Role: model.RoleUser, Parts: []model.Part{{Kind: model.PartText, Text: "Explain channels"}}},
		},
	})
	_ = tree.Fork(ctx, "side-chat", head, "tangent")
	_, _ = tree.AppendGroup(ctx, "side-chat", session.TurnGroup{
		ID: "t2",
		Messages: []model.Message{
			{Role: model.RoleUser, Parts: []model.Part{{Kind: model.PartText, Text: "Buffered vs unbuffered?"}}},
		},
	})

	fmt.Printf("main=%d side-chat=%d\n", len(tree.Groups("main")), len(tree.Groups("side-chat")))
	// Output:
	// main=1 side-chat=2
}
