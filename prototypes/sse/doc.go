// Package sse implements a low-allocation Server-Sent Events (SSE) stream reader
// tailored for LLM streaming responses.
//
// It avoids bufio.Scanner's 64 KiB default token ceiling and per-line string
// allocations by pooling 8 KiB bufio.Readers and scanning lines via ReadSlice.
// Callers may choose Next() for safe owned events or Scan() for zero-copy
// callback decoding over a reused scratch buffer.
package sse
