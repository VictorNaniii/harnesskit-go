// Package gemini provides a zero-dependency Google Gemini API HTTP/SSE streaming
// client implementing model.Provider via streamGenerateContent?alt=sse.
//
// Requests open lazily inside Stream's returned iter.Seq2 closure, pass API keys
// via the x-goog-api-key header rather than URL query parameters, never set
// http.Client.Timeout on streaming calls, and combine ResponseHeaderTimeout
// with a per-chunk idle read watchdog tied to context cancellation.
package gemini
