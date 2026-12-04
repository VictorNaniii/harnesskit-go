package model

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestSSEReaderBasicLargeAndCap(t *testing.T) {
	stream := strings.Join([]string{
		": ping",
		"event: content_block_delta",
		"id: evt-1",
		`data: {"a":`,
		`data: 1}`,
		"",
		"event: message_stop",
		"data: [DONE]",
		"",
		"",
	}, "\r\n")

	r := NewSSEReader(strings.NewReader(stream), SSEConfig{})
	defer r.Close()

	ev1, err := r.Next()
	if err != nil {
		t.Fatalf("ev1 err: %v", err)
	}
	if ev1.Type != "content_block_delta" || ev1.ID != "evt-1" || string(ev1.Data) != "{\"a\":\n1}" {
		t.Fatalf("unexpected ev1: %+v (%q)", ev1, ev1.Data)
	}
	ev2, err := r.Next()
	if err != nil || ev2.Type != "message_stop" || string(ev2.Data) != "[DONE]" {
		t.Fatalf("unexpected ev2: %+v err=%v", ev2, err)
	}
	if _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF, got %v", err)
	}

	// Large >64 KiB payload.
	big := strings.Repeat("x", 96<<10)
	r.Reset(strings.NewReader("data: " + big + "\n\n"))
	var gotLen int
	if err := r.Scan(func(v SSEEventView) error {
		gotLen = len(v.Data)
		return nil
	}); err != nil {
		t.Fatalf("Scan big error: %v", err)
	}
	if gotLen != len(big) {
		t.Fatalf("got %d bytes, want %d", gotLen, len(big))
	}

	// MaxEventBytes guard.
	r2 := NewSSEReader(bytes.NewReader([]byte("data: "+strings.Repeat("a", 2048)+"\n\n")), SSEConfig{MaxEventBytes: 1024})
	defer r2.Close()
	if _, err := r2.Next(); !errors.Is(err, ErrSSEEventTooLarge) {
		t.Fatalf("expected ErrSSEEventTooLarge, got %v", err)
	}
}
