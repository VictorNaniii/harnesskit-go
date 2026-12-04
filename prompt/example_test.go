package prompt_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/prompt"
	"github.com/VictorNaniii/harnesskit-go/session"
)

func ExampleCompiler() {
	ctx := context.Background()
	store := session.NewMemArtifactStore()
	c := prompt.NewCompiler(prompt.Config{
		Policy:                prompt.PolicyIngestOffloadWatermarkMasking,
		TargetProvider:        model.ProviderAnthropic,
		OffloadThresholdBytes: 512,
	}, store, nil)

	out, err := c.Compile(ctx, prompt.CompileInput{
		StaticPrefix: []model.Message{
			{Role: model.RoleSystem, Parts: []model.Part{{Kind: model.PartText, Text: "Be concise."}}},
		},
		TurnGroups: []session.TurnGroup{{
			ID: "g1",
			Messages: []model.Message{
				{Role: model.RoleAssistant, Parts: []model.Part{{Kind: model.PartToolUse, ToolCallID: "c1", ToolName: "test"}}},
				{Role: model.RoleUser, Parts: []model.Part{{Kind: model.PartToolResult, ToolCallID: "c1", ToolName: "test", Text: strings.Repeat("ok\n", 400)}}},
			},
		}},
	})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Printf("msgs=%d offloaded=%d\n", len(out.Messages), out.OffloadedCount)
	// Output:
	// msgs=3 offloaded=1
}
