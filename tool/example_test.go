package tool_test

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/VictorNaniii/harnesskit-go/tool"
)

func ExampleNew() {
	type sumArgs struct {
		A int `json:"a" schema:"desc=First integer"`
		B int `json:"b" schema:"desc=Second integer"`
	}

	addTool, err := tool.New("add", "Add two integers",
		func(_ context.Context, in sumArgs) (string, error) {
			return fmt.Sprintf("%d", in.A+in.B), nil
		},
		tool.WithEffects(tool.EffectSpec{
			Kind:  tool.EffectRead,
			Reads: func(json.RawMessage) []string { return []string{"pure:math"} },
		}),
		tool.WithReplay(tool.ReplaySafe),
	)
	if err != nil {
		fmt.Println("error:", err)
		return
	}

	res, err := addTool.Execute(context.Background(), []byte(`{"a":2,"b":40}`))
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(res.Text)
	// Output:
	// 42
}
