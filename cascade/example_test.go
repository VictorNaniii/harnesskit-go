package cascade_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/VictorNaniii/harnesskit-go/budget"
	"github.com/VictorNaniii/harnesskit-go/cascade"
	"github.com/VictorNaniii/harnesskit-go/harnesstest"
	"github.com/VictorNaniii/harnesskit-go/model"
)

func ExampleRouter() {
	weak := harnesstest.NewScriptedProvider(
		harnesstest.ScriptedStep{Text: "bad draft", Usage: &model.Usage{InputTokens: 100, OutputTokens: 5}},
	)
	strong := harnesstest.NewScriptedProvider(
		harnesstest.ScriptedStep{Text: "PASS: verified result", Usage: &model.Usage{InputTokens: 120, OutputTokens: 8}},
	)

	router := cascade.New(cascade.Config{
		Weak:          weak,
		WeakModel:     "claude-haiku-4-5",
		WeakPricing:   budget.AnthropicHaiku,
		Strong:        strong,
		StrongModel:   "claude-sonnet-4-5",
		StrongPricing: budget.AnthropicSonnet,
		Verifier: func(_ context.Context, _ *model.Request, resp *model.Response) (bool, string) {
			if len(resp.Message.Parts) > 0 && strings.HasPrefix(resp.Message.Parts[0].Text, "PASS:") {
				return true, "ok"
			}
			return false, "missing PASS prefix"
		},
	})

	resp, err := model.Collect(context.Background(), router, &model.Request{
		Messages: []model.Message{{Role: model.RoleUser, Parts: []model.Part{{Kind: model.PartText, Text: "Verify"}}}},
	})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(resp.Message.Parts[0].Text, "escalations:", router.Stats().EscalatedVerifier)
	// Output:
	// PASS: verified result escalations: 1
}
