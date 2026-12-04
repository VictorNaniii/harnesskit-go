package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/tool"
)

// Session is the minimal MCP client session contract needed to discover and
// invoke remote tools. *sdkmcp.ClientSession satisfies this interface.
type Session interface {
	ListTools(ctx context.Context, params *sdkmcp.ListToolsParams) (*sdkmcp.ListToolsResult, error)
	CallTool(ctx context.Context, params *sdkmcp.CallToolParams) (*sdkmcp.CallToolResult, error)
}

// BridgeOptions configures naming, tiering, and tool.Option overrides for
// MCP tools registered into HarnessKit.
type BridgeOptions struct {
	NamePrefix  string
	Tier        tool.Tier
	ToolOptions func(entryName string, remote *sdkmcp.Tool) []tool.Option
}

// DiscoverEntries paginates session.ListTools and wraps each remote tool as a
// compiled *tool.Entry using tool.NewRaw.
func DiscoverEntries(ctx context.Context, session Session, opts BridgeOptions) ([]*tool.Entry, error) {
	if session == nil {
		return nil, errors.New("mcp: nil session")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var entries []*tool.Entry
	seenCursors := make(map[string]bool)
	var cursor string

	for {
		res, err := session.ListTools(ctx, &sdkmcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, fmt.Errorf("mcp: list tools: %w", err)
		}
		if res == nil {
			break
		}

		for _, mt := range res.Tools {
			if mt == nil {
				continue
			}
			remoteName := strings.TrimSpace(mt.Name)
			if remoteName == "" {
				return nil, errors.New("mcp: remote tool has empty name")
			}

			entryName := opts.NamePrefix + remoteName
			rawSchema, err := marshalInputSchema(mt.InputSchema)
			if err != nil {
				return nil, fmt.Errorf("mcp: tool %s schema: %w", remoteName, err)
			}

			toolOpts := []tool.Option{tool.WithTier(opts.Tier)}
			if opts.ToolOptions != nil {
				toolOpts = append(toolOpts, opts.ToolOptions(entryName, mt)...)
			}

			nameForCall := remoteName
			entry, err := tool.NewRaw(entryName, mt.Description, rawSchema,
				func(callCtx context.Context, raw json.RawMessage) (tool.Result, error) {
					args := bytes.TrimSpace(raw)
					if len(args) == 0 || bytes.Equal(args, []byte("null")) {
						args = []byte(`{}`)
					}
					callRes, err := session.CallTool(callCtx, &sdkmcp.CallToolParams{
						Name:      nameForCall,
						Arguments: json.RawMessage(args),
					})
					if err != nil {
						return tool.Result{}, err
					}
					return convertCallResult(callRes), nil
				},
				toolOpts...,
			)
			if err != nil {
				return nil, fmt.Errorf("mcp: wrap tool %s: %w", remoteName, err)
			}
			entries = append(entries, entry)
		}

		if res.NextCursor == "" {
			break
		}
		if seenCursors[res.NextCursor] {
			return nil, fmt.Errorf("mcp: duplicate ListTools cursor %q", res.NextCursor)
		}
		seenCursors[res.NextCursor] = true
		cursor = res.NextCursor
	}

	return entries, nil
}

// Register discovers remote tools from session and registers them on reg,
// returning the number of tools registered.
func Register(ctx context.Context, reg *tool.Registry, session Session, opts BridgeOptions) (int, error) {
	if reg == nil {
		return 0, errors.New("mcp: nil registry")
	}
	entries, err := DiscoverEntries(ctx, session, opts)
	if err != nil {
		return 0, err
	}
	for _, e := range entries {
		reg.Register(e)
	}
	return len(entries), nil
}

func marshalInputSchema(v any) (json.RawMessage, error) {
	if v == nil {
		return json.RawMessage(`{"type":"object","properties":{}}`), nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(`{"type":"object","properties":{}}`), nil
	}
	return trimmed, nil
}

func convertCallResult(res *sdkmcp.CallToolResult) tool.Result {
	if res == nil {
		return tool.Result{}
	}

	var texts []string
	var parts []model.Part
	for _, c := range res.Content {
		switch v := c.(type) {
		case *sdkmcp.TextContent:
			if v != nil && v.Text != "" {
				texts = append(texts, v.Text)
			}
		case *sdkmcp.ImageContent:
			if v != nil && len(v.Data) > 0 {
				mime := v.MIMEType
				if mime == "" {
					mime = "image/png"
				}
				parts = append(parts, model.Part{
					Kind:     model.PartImage,
					MimeType: mime,
					Data:     bytes.Clone(v.Data),
				})
			}
		default:
			if raw, err := json.Marshal(v); err == nil && len(raw) > 0 {
				texts = append(texts, string(raw))
			}
		}
	}

	if len(texts) == 0 && res.StructuredContent != nil {
		if raw, err := json.Marshal(res.StructuredContent); err == nil && len(raw) > 0 {
			texts = append(texts, string(raw))
		}
	}
	if len(texts) == 0 && len(parts) == 0 && res.IsError {
		texts = append(texts, "mcp tool returned error")
	}

	return tool.Result{
		Text:    strings.Join(texts, "\n"),
		Parts:   parts,
		IsError: res.IsError,
	}
}
