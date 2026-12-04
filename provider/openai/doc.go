// Package openai provides a zero-dependency OpenAI HTTP/SSE streaming client
// implementing model.Provider for both the Responses API (/v1/responses) and
// Chat Completions API (/v1/chat/completions).
//
// Requests open lazily inside Stream's returned iter.Seq2 closure, never set
// http.Client.Timeout on streaming calls, and pair ResponseHeaderTimeout with a
// per-chunk idle read watchdog tied to context cancellation.
package openai
