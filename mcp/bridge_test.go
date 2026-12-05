package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/VictorNaniii/harnesskit-go/harness"
	"github.com/VictorNaniii/harnesskit-go/harnesstest"
	hkmcp "github.com/VictorNaniii/harnesskit-go/mcp"
	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/tool"
)

func TestMCPBridgeInMemoryAndHarnessMultimodal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	imgBytes := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a}

	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test-server", Version: "0.1.0"}, nil)

	type greetArgs struct {
		Name string `json:"name" jsonschema:"Name to greet"`
	}
	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "greet",
		Description: "Greet caller or return an error when empty",
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, args greetArgs) (*sdkmcp.CallToolResult, any, error) {
		if args.Name == "fail" {
			return &sdkmcp.CallToolResult{
				IsError: true,
				Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "greeting rejected"}},
			}, nil, nil
		}
		return &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "hello " + args.Name}},
		}, nil, nil
	})

	type snapArgs struct {
		Target string `json:"target"`
	}
	sdkmcp.AddTool(srv, &sdkmcp.Tool{
		Name:        "snap",
		Description: "Return text + PNG screenshot",
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, args snapArgs) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{
				&sdkmcp.TextContent{Text: "captured " + args.Target},
				&sdkmcp.ImageContent{MIMEType: "image/png", Data: imgBytes},
			},
		}, nil, nil
	})

	tSrv, tCli := sdkmcp.NewInMemoryTransports()
	srvErrCh := make(chan error, 1)
	go func() {
		srvErrCh <- srv.Run(ctx, tSrv)
	}()

	cli := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	cs, err := cli.Connect(ctx, tCli, nil)
	if err != nil {
		t.Fatalf("client Connect failed: %v", err)
	}
	defer func() {
		_ = cs.Close()
		cancel()
		if sErr := <-srvErrCh; sErr != nil && !errors.Is(sErr, context.Canceled) {
			t.Errorf("server Run error: %v", sErr)
		}
	}()

	reg := tool.NewRegistry()
	n, err := hkmcp.Register(ctx, reg, cs, hkmcp.BridgeOptions{
		NamePrefix: "srv_",
		ToolOptions: func(name string, _ *sdkmcp.Tool) []tool.Option {
			if name == "srv_snap" {
				return []tool.Option{
					tool.WithEffects(tool.EffectSpec{
						Kind:  tool.EffectRead,
						Reads: func(json.RawMessage) []string { return []string{"screen:main"} },
					}),
					tool.WithReplay(tool.ReplaySafe),
				}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	if n != 2 {
		t.Fatalf("expected 2 registered tools, got %d", n)
	}

	manifest := reg.Compile()
	greetEntry, ok := manifest.Get("srv_greet")
	if !ok || greetEntry.EffectKind() != tool.EffectBarrier || greetEntry.Replay() != tool.ReplayNever {
		t.Fatalf("expected fail-closed EffectBarrier/ReplayNever default for srv_greet: ok=%v entry=%+v", ok, greetEntry)
	}
	snapEntry, ok := manifest.Get("srv_snap")
	if !ok || snapEntry.EffectKind() != tool.EffectRead || snapEntry.Replay() != tool.ReplaySafe {
		t.Fatalf("expected custom ToolOptions on srv_snap: ok=%v entry=%+v", ok, snapEntry)
	}

	// Verify direct execution including IsError propagation.
	errRes, err := greetEntry.Execute(ctx, json.RawMessage(`{"name":"fail"}`))
	if err != nil || !errRes.IsError || errRes.Text != "greeting rejected" {
		t.Fatalf("unexpected IsError tool result: res=%+v err=%v", errRes, err)
	}

	// Run end-to-end inside harness.Runner and confirm PartImage reaches turn 2 messages.
	prov := harnesstest.NewScriptedProvider(
		harnesstest.ScriptedStep{
			ToolCalls: []model.ToolCall{
				{ID: "c1", Name: "srv_greet", Input: json.RawMessage(`{"name":"go"}`)},
				{ID: "c2", Name: "srv_snap", Input: json.RawMessage(`{"target":"view"}`)},
			},
		},
		harnesstest.ScriptedStep{Text: "MCP tools complete."},
	)
	runner := harness.New(prov, harness.Config{
		Model:    "scripted",
		Manifest: manifest,
	})
	runRes, err := runner.Run(ctx, harness.RunInput{Prompt: "Use MCP tools"})
	if err != nil {
		t.Fatalf("runner.Run error: %v", err)
	}
	if runRes.FinalText != "MCP tools complete." {
		t.Fatalf("unexpected run result: %+v", runRes)
	}

	seen := prov.Seen()
	if len(seen) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(seen))
	}
	var sawText, sawImg bool
	for _, m := range seen[1].Messages {
		for _, p := range m.Parts {
			if p.Kind == model.PartToolResult && p.ToolCallID == "c1" && strings.Contains(p.Text, "hello go") {
				sawText = true
			}
			if p.Kind == model.PartImage && p.MimeType == "image/png" && bytes.Equal(p.Data, imgBytes) {
				sawImg = true
			}
		}
	}
	if !sawText || !sawImg {
		t.Fatalf("expected text and image in second request, sawText=%v sawImg=%v", sawText, sawImg)
	}
}

type stubPaginatedSession struct {
	pages map[string]*sdkmcp.ListToolsResult
	res   *sdkmcp.CallToolResult
}

func (s *stubPaginatedSession) ListTools(_ context.Context, p *sdkmcp.ListToolsParams) (*sdkmcp.ListToolsResult, error) {
	return s.pages[p.Cursor], nil
}

func (s *stubPaginatedSession) CallTool(_ context.Context, _ *sdkmcp.CallToolParams) (*sdkmcp.CallToolResult, error) {
	return s.res, nil
}

func TestMCPPaginationAndEmptyImageAndErrorFallback(t *testing.T) {
	ctx := context.Background()

	sess := &stubPaginatedSession{
		pages: map[string]*sdkmcp.ListToolsResult{
			"": {
				Tools:      []*sdkmcp.Tool{{Name: "a"}},
				NextCursor: "p2",
			},
			"p2": {
				Tools: []*sdkmcp.Tool{{Name: "b"}},
			},
		},
		res: &sdkmcp.CallToolResult{
			IsError: true,
			Content: []sdkmcp.Content{&sdkmcp.ImageContent{MIMEType: "image/png", Data: nil}},
		},
	}

	entries, err := hkmcp.DiscoverEntries(ctx, sess, hkmcp.BridgeOptions{})
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected 2 paginated entries, got %d err=%v", len(entries), err)
	}
	res, err := entries[0].Execute(ctx, json.RawMessage(`{}`))
	if err != nil || !res.IsError || len(res.Parts) != 0 || res.Text == "" {
		t.Fatalf("expected empty image dropped and fallback error text set, got res=%+v err=%v", res, err)
	}

	// Duplicate cursor guard breaks infinite pagination loops.
	loopSess := &stubPaginatedSession{
		pages: map[string]*sdkmcp.ListToolsResult{
			"":   {Tools: []*sdkmcp.Tool{{Name: "a"}}, NextCursor: "p1"},
			"p1": {Tools: []*sdkmcp.Tool{{Name: "b"}}, NextCursor: "p1"},
		},
	}
	if _, err := hkmcp.DiscoverEntries(ctx, loopSess, hkmcp.BridgeOptions{}); err == nil {
		t.Fatal("expected duplicate cursor error")
	}
}
