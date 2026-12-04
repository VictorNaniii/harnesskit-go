// Package anthropic provides a zero-dependency Anthropic Messages API
// HTTP/SSE streaming client implementing model.Provider.
//
// Requests open lazily inside Stream's returned iter.Seq2 closure, never set
// http.Client.Timeout on streaming responses, and combine ResponseHeaderTimeout
// with a per-chunk idle read watchdog tied to context cancellation.
package anthropic
