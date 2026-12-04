package harnesstest_test

import (
	"context"
	"fmt"

	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/harnesstest"
)

func ExampleScriptedProvider() {
	p := harnesstest.NewScriptedProvider(harnesstest.ScriptedStep{
		Text:      "Offline deterministic answer.",
		ChunkSize: 8,
	})
	r := harness.New(p, harness.Config{Model: "scripted"})
	res, err := r.Run(context.Background(), harness.RunInput{Prompt: "Test offline"})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(res.FinalText)
	// Output:
	// Offline deterministic answer.
}
