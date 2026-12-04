package sse

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

func buildSyntheticSSEStream(frames int, payloadSize int) []byte {
	var buf bytes.Buffer
	chunk := strings.Repeat("a", payloadSize)
	for i := range frames {
		buf.WriteString("event: content_block_delta\n")
		if i%10 == 0 {
			buf.WriteString("id: frame-id\n")
		}
		buf.WriteString(`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"`)
		buf.WriteString(chunk)
		buf.WriteString("\"}}\n\n")
	}
	buf.WriteString("event: message_stop\ndata: {}\n\n")
	return buf.Bytes()
}

func BenchmarkSSE_PooledReader_Scan_100Frames(b *testing.B) {
	raw := buildSyntheticSSEStream(100, 64)
	src := bytes.NewReader(raw)
	r := NewReader(src, Config{})
	defer r.Close()

	b.ReportAllocs()
	for b.Loop() {
		src.Reset(raw)
		r.Reset(src)
		if err := r.Scan(func(ev EventView) error {
			if len(ev.Data) == 0 {
				b.Fatal("empty data")
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSSE_PooledReader_Owned_100Frames(b *testing.B) {
	raw := buildSyntheticSSEStream(100, 64)
	src := bytes.NewReader(raw)
	r := NewReader(src, Config{})
	defer r.Close()

	b.ReportAllocs()
	for b.Loop() {
		src.Reset(raw)
		r.Reset(src)
		for {
			ev, err := r.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
			if len(ev.Data) == 0 {
				b.Fatal("empty data")
			}
		}
	}
}

func BenchmarkSSE_BaselineScanner_100Frames(b *testing.B) {
	raw := buildSyntheticSSEStream(100, 64)
	src := bytes.NewReader(raw)

	b.ReportAllocs()
	for b.Loop() {
		src.Reset(raw)
		r := NewBaselineScanner(src, 1<<20)
		for {
			ev, err := r.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
			if len(ev.Data) == 0 {
				b.Fatal("empty data")
			}
		}
	}
}

func BenchmarkSSE_LargeChunk128KiB(b *testing.B) {
	raw := buildSyntheticSSEStream(1, 128<<10)
	src := bytes.NewReader(raw)
	r := NewReader(src, Config{})
	defer r.Close()

	b.ReportAllocs()
	for b.Loop() {
		src.Reset(raw)
		r.Reset(src)
		if err := r.Scan(func(ev EventView) error {
			if len(ev.Data) == 0 {
				b.Fatal("empty data")
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func TestSSELatencyPercentiles(t *testing.T) {
	const frames = 2000
	raw := buildSyntheticSSEStream(frames, 128)
	r := NewReader(bytes.NewReader(raw), Config{})
	defer r.Close()

	durs := make([]time.Duration, 0, frames+1)
	for {
		start := time.Now()
		_, err := r.Next()
		elapsed := time.Since(start)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		durs = append(durs, elapsed)
	}
	slices.Sort(durs)
	p50 := durs[len(durs)*50/100]
	p95 := durs[len(durs)*95/100]
	t.Logf("SSE Next() %d frames: P50=%s P95=%s", len(durs), p50, p95)
}
