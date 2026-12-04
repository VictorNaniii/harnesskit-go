package model

import (
	"bytes"
	"strings"
	"testing"
)

func buildSyntheticSSEStream(frames, payloadSize int) []byte {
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

func BenchmarkSSEReaderScan(b *testing.B) {
	raw := buildSyntheticSSEStream(100, 64)
	src := bytes.NewReader(raw)
	r := NewSSEReader(src, SSEConfig{})
	defer func() { _ = r.Close() }()

	b.ReportAllocs()
	for b.Loop() {
		src.Reset(raw)
		r.Reset(src)
		if err := r.Scan(func(ev SSEEventView) error {
			if len(ev.Data) == 0 {
				b.Fatal("empty data")
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
}
