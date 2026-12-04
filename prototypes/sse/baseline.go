package sse

import (
	"bufio"
	"io"
	"strings"
)

// BaselineScannerReader implements the common naive bufio.Scanner pattern for
// comparison benchmarks against Reader.
type BaselineScannerReader struct {
	sc *bufio.Scanner
}

// NewBaselineScanner creates a baseline SSE reader using bufio.Scanner.
// If maxTokenBytes <= 0, bufio.Scanner's default 64 KiB cap is left in place.
func NewBaselineScanner(r io.Reader, maxTokenBytes int) *BaselineScannerReader {
	sc := bufio.NewScanner(r)
	if maxTokenBytes > 0 {
		sc.Buffer(make([]byte, 0, 4<<10), maxTokenBytes)
	}
	return &BaselineScannerReader{sc: sc}
}

// Next reads the next event using string allocations and bufio.Scanner.
func (b *BaselineScannerReader) Next() (Event, error) {
	var (
		eventType string
		eventID   string
		dataLines []string
		hasAny    bool
	)
	for b.sc.Scan() {
		line := b.sc.Text()
		if line == "" {
			if hasAny {
				return Event{
					Type: eventType,
					ID:   eventID,
					Data: []byte(strings.Join(dataLines, "\n")),
				}, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line, "data:")
			val = strings.TrimPrefix(val, " ")
			dataLines = append(dataLines, val)
			hasAny = true
		} else if strings.HasPrefix(line, "event:") {
			val := strings.TrimPrefix(line, "event:")
			val = strings.TrimPrefix(val, " ")
			eventType = val
			hasAny = true
		} else if strings.HasPrefix(line, "id:") {
			val := strings.TrimPrefix(line, "id:")
			val = strings.TrimPrefix(val, " ")
			if !strings.ContainsRune(val, 0) {
				eventID = val
				hasAny = true
			}
		}
	}
	if err := b.sc.Err(); err != nil {
		return Event{}, err
	}
	return Event{}, io.EOF
}
