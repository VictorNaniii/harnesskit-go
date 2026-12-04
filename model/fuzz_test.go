package model

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func FuzzSSEReader(f *testing.F) {
	f.Add([]byte("event: ping\ndata: ok\n\n"))
	f.Add([]byte("data: a\r\ndata: b\r\n\r\n"))
	f.Add([]byte(": c\nid: 1\ndata:\n\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		r := NewSSEReader(bytes.NewReader(data), SSEConfig{MaxEventBytes: 64 << 10})
		defer r.Close()
		for range 1000 {
			_, err := r.Next()
			if err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, ErrSSEEventTooLarge) {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
		}
	})
}
