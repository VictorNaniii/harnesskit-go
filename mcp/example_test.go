package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	hkmcp "github.com/VictorNaniii/harnesskit-go/mcp"
	"github.com/VictorNaniii/harnesskit-go/tool"
)

// ExampleRegister connects an MCP client session to a server and bridges the
// server's tools into a tool.Registry. A real application would connect over
// a CommandTransport or a streamable HTTP transport; this example uses the
// SDK's in-memory transports so it runs offline.
func ExampleRegister() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Server side: a single "greet" tool.
	type greetArgs struct {
		Name string `json:"name"`
	}
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "demo-server", Version: "1.0.0"}, nil)
	sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: "greet", Description: "Greet someone"},
		func(_ context.Context, _ *sdkmcp.CallToolRequest, args greetArgs) (*sdkmcp.CallToolResult, any, error) {
			return &sdkmcp.CallToolResult{
				Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "hello " + args.Name}},
			}, nil, nil
		})

	serverT, clientT := sdkmcp.NewInMemoryTransports()
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		_ = srv.Run(ctx, serverT)
	}()
	defer func() { cancel(); <-serverDone }()

	// Client side: connect, then bridge every remote tool into the registry.
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "demo-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	defer func() { _ = session.Close() }()

	reg := tool.NewRegistry()
	n, err := hkmcp.Register(ctx, reg, session, hkmcp.BridgeOptions{NamePrefix: "demo_"})
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println("registered:", n)

	// The compiled Manifest is what harness.Config.Manifest expects.
	manifest := reg.Compile()
	entry, ok := manifest.Get("demo_greet")
	if !ok {
		fmt.Println("demo_greet not found")
		return
	}
	res, err := entry.Execute(ctx, json.RawMessage(`{"name":"world"}`))
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(entry.Name(), "->", res.Text)
	// Output:
	// registered: 1
	// demo_greet -> hello world
}
