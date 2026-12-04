// Package mcp bridges Model Context Protocol servers into HarnessKit's
// tool.Registry using the official github.com/modelcontextprotocol/go-sdk.
//
// Tools discovered over Session.ListTools register via tool.NewRaw and preserve
// HarnessKit's fail-closed EffectBarrier and ReplayNever defaults unless
// overridden via BridgeOptions.ToolOptions. This package lives in its own go.mod
// so root callers avoid external MCP SDK dependencies.
package mcp
