package sse

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func FuzzSSEReader(f *testing.F) {
	f.Add([]byte("event: ping\ndata: ok\n\n"))
	f.Add([]byte("data: line1\r\ndata: line2\r\n\r\n"))
	f.Add([]byte(": comment\nid: 42\ndata:\n\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		r := NewReader(bytes.NewReader(data), Config{MaxEventBytes: 64 << 10})
		defer r.Close()
		for range 1000 {
			_, err := r.Next()
			if err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, ErrEventTooLarge) {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
		}
	})
}
