// Package mcp bridges Model Context Protocol servers into HarnessKit's
// tool.Registry using the official github.com/modelcontextprotocol/go-sdk.
//
// # Usage
//
// Connect an MCP client session with the SDK, then call Register to add every
// remote tool to a tool.Registry:
//
//	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "my-agent", Version: "1.0.0"}, nil)
//	session, err := client.Connect(ctx, transport, nil)
//	if err != nil {
//		return err
//	}
//	defer session.Close()
//
//	reg := tool.NewRegistry()
//	if _, err := mcp.Register(ctx, reg, session, mcp.BridgeOptions{NamePrefix: "fs_"}); err != nil {
//		return err
//	}
//	runner := harness.New(provider, harness.Config{Model: "...", Manifest: reg.Compile()})
//
// Any value implementing Session works; *sdkmcp.ClientSession satisfies it.
// Use DiscoverEntries instead of Register to inspect or filter the wrapped
// *tool.Entry values before registering them.
//
// # Safety defaults
//
// Tools discovered over Session.ListTools are wrapped with tool.NewRaw and keep
// HarnessKit's fail-closed defaults: tool.EffectBarrier (the scheduler runs
// each call as a full barrier, never in parallel with other calls) and
// tool.ReplayNever. Use BridgeOptions.ToolOptions to declare effects or replay
// policy for tools you trust, and BridgeOptions.Tier to place them in a
// deferred tier.
//
// Text content in a tool result maps to tool.Result.Text, image content to
// model.PartImage parts, and IsError to tool.Result.IsError.
//
// # Module layout
//
// This package lives in its own module, github.com/VictorNaniii/harnesskit-go/mcp,
// so programs that use HarnessKit without MCP keep the root module free of
// external dependencies.
package mcp
