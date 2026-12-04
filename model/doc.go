// Package model defines provider-neutral LLM request/response wire types,
// the single-method streaming Provider contract, and a pooled SSE reader.
//
// Providers implement Stream returning an iter.Seq2[StreamEvent, error] that
// opens network connections lazily inside the iterator closure and closes
// response bodies via defer on completion or early loop break.
package model
