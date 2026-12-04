package sse

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestReaderBasicAndMultiline(t *testing.T) {
	stream := strings.Join([]string{
		": keepalive comment",
		"event: content_block_delta",
		"id: evt-1",
		"data: {\"delta\":\"hel\"",
		"data: \"lo\"}",
		"",
		"event: message_stop",
		"data: [DONE]",
		"",
		"",
	}, "\r\n")

	r := NewReader(strings.NewReader(stream), Config{})
	defer r.Close()

	ev1, err := r.Next()
	if err != nil {
		t.Fatalf("ev1 error: %v", err)
	}
	if ev1.Type != "content_block_delta" || ev1.ID != "evt-1" {
		t.Fatalf("unexpected metadata: %+v", ev1)
	}
	want1 := "{\"delta\":\"hel\"\n\"lo\"}"
	if string(ev1.Data) != want1 {
		t.Fatalf("got %q, want %q", ev1.Data, want1)
	}

	ev2, err := r.Next()
	if err != nil {
		t.Fatalf("ev2 error: %v", err)
	}
	if ev2.Type != "message_stop" || string(ev2.Data) != "[DONE]" {
		t.Fatalf("unexpected ev2: %+v", ev2)
	}
	// Verify ev1.Data was owned and not overwritten by ev2.
	if string(ev1.Data) != want1 {
		t.Fatalf("ev1.Data mutated after ev2: %q", ev1.Data)
	}

	if _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF, got %v", err)
	}
}

func TestReaderExceedsScanner64KiBLimit(t *testing.T) {
	largePayload := strings.Repeat("x", 96<<10) // 96 KiB > 64 KiB bufio.Scanner default
	stream := "event: tool_delta\ndata: " + largePayload + "\n\n"

	base := NewBaselineScanner(strings.NewReader(stream), 0)
	if _, err := base.Next(); err == nil {
		t.Fatalf("expected default bufio.Scanner to fail on 96 KiB line")
	}

	r := NewReader(strings.NewReader(stream), Config{})
	defer r.Close()
	ev, err := r.Next()
	if err != nil {
		t.Fatalf("Reader failed on 96 KiB payload: %v", err)
	}
	if len(ev.Data) != len(largePayload) {
		t.Fatalf("payload len mismatch: got %d, want %d", len(ev.Data), len(largePayload))
	}
}

func TestReaderEnforcesMaxEventBytes(t *testing.T) {
	stream := "data: " + strings.Repeat("a", 2048) + "\n\n"
	r := NewReader(strings.NewReader(stream), Config{MaxEventBytes: 1024})
	defer r.Close()

	if _, err := r.Next(); !errors.Is(err, ErrEventTooLarge) {
		t.Fatalf("expected ErrEventTooLarge, got %v", err)
	}
}

func TestReaderScanAndReset(t *testing.T) {
	stream := "event: ping\ndata: ok\n\nevent: message_stop\ndata: done\n\n"
	r := NewReader(strings.NewReader(stream), Config{})
	defer r.Close()

	var seen []string
	if err := r.Scan(func(ev EventView) error {
		seen = append(seen, ev.Type+":"+string(ev.Data))
		return nil
	}); err != nil {
		t.Fatalf("Scan error: %v", err)
	}
	if len(seen) != 2 || seen[0] != "ping:ok" || seen[1] != "message_stop:done" {
		t.Fatalf("unexpected Scan results: %v", seen)
	}

	r.Reset(bytes.NewReader([]byte("data: second-stream\n\n")))
	ev, err := r.Next()
	if err != nil || string(ev.Data) != "second-stream" {
		t.Fatalf("Reset failed: ev=%+v err=%v", ev, err)
	}
}

func TestReaderDropsUnterminatedTailOnEOF(t *testing.T) {
	r := NewReader(strings.NewReader("data: partial_without_blank_line\n"), Config{})
	defer r.Close()
	if _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF for unterminated event, got %v", err)
	}
}
