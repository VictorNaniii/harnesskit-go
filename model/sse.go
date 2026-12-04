package model

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"sync"
)

const (
	defaultSSEReaderSize    = 8 << 10  // 8 KiB pooled bufio.Reader
	defaultMaxSSEEventBytes = 4 << 20  // 4 MiB DoS cap per event
	maxPooledSSEScratchCap  = 64 << 10 // drop oversized scratch buffers on Close
)

// ErrSSEEventTooLarge indicates a single SSE line or assembled frame exceeded MaxEventBytes.
var ErrSSEEventTooLarge = errors.New("model: SSE event exceeds maximum allowed bytes")

var (
	ssePrefixData  = []byte("data:")
	ssePrefixEvent = []byte("event:")
	ssePrefixID    = []byte("id:")
)

var sseBufioPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, defaultSSEReaderSize)
	},
}

// SSEConfig configures an SSEReader. Zero values select safe defaults.
type SSEConfig struct {
	MaxEventBytes int
}

// SSEEvent is an owned SSE frame safe to retain across iterations.
type SSEEvent struct {
	Type string
	ID   string
	Data []byte
}

// SSEEventView exposes an SSE frame whose Data slice aliases SSEReader's
// internal scratch buffer and is valid only during a Scan callback.
type SSEEventView struct {
	Type string
	ID   string
	Data []byte
}

// SSEReader incrementally decodes Server-Sent Events using a pooled
// bufio.Reader and ReadSlice line scanning without bufio.Scanner's 64 KiB cap.
type SSEReader struct {
	br       *bufio.Reader
	maxEvent int
	scratch  []byte
	lineBuf  []byte
	closed   bool
}

// NewSSEReader acquires a pooled bufio.Reader wrapped around r.
// Always call Close when done to detach r and return the reader to the pool.
func NewSSEReader(r io.Reader, cfg SSEConfig) *SSEReader {
	maxEvent := cfg.MaxEventBytes
	if maxEvent <= 0 {
		maxEvent = defaultMaxSSEEventBytes
	}
	br := sseBufioPool.Get().(*bufio.Reader)
	br.Reset(r)
	return &SSEReader{
		br:       br,
		maxEvent: maxEvent,
		scratch:  make([]byte, 0, 4<<10),
	}
}

// Reset rebinds SSEReader to src without allocating a new bufio.Reader.
func (r *SSEReader) Reset(src io.Reader) {
	if r.br == nil {
		r.br = sseBufioPool.Get().(*bufio.Reader)
	}
	r.br.Reset(src)
	r.scratch = r.scratch[:0]
	r.lineBuf = r.lineBuf[:0]
	r.closed = false
}

// Close detaches the underlying io.Reader and returns the bufio.Reader to the pool.
func (r *SSEReader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	if r.br != nil {
		r.br.Reset(nil)
		sseBufioPool.Put(r.br)
		r.br = nil
	}
	if cap(r.scratch) > maxPooledSSEScratchCap {
		r.scratch = nil
	}
	if cap(r.lineBuf) > maxPooledSSEScratchCap {
		r.lineBuf = nil
	}
	return nil
}

// Next returns the next owned SSEEvent or io.EOF at stream end.
func (r *SSEReader) Next() (SSEEvent, error) {
	var out SSEEvent
	var got bool
	err := r.nextFrame(func(ev SSEEventView) error {
		out = SSEEvent{
			Type: ev.Type,
			ID:   ev.ID,
			Data: bytes.Clone(ev.Data),
		}
		got = true
		return nil
	})
	if err != nil {
		return SSEEvent{}, err
	}
	if !got {
		return SSEEvent{}, io.EOF
	}
	return out, nil
}

// Scan streams all events to fn without copying Data per frame.
func (r *SSEReader) Scan(fn func(SSEEventView) error) error {
	for {
		var dispatched bool
		err := r.nextFrame(func(ev SSEEventView) error {
			dispatched = true
			return fn(ev)
		})
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if !dispatched {
			return nil
		}
	}
}

func (r *SSEReader) nextFrame(emit func(SSEEventView) error) error {
	if r.closed || r.br == nil {
		return io.EOF
	}
	r.scratch = r.scratch[:0]
	var (
		eventType string
		eventID   string
		hasData   bool
		hasEvent  bool
		hasID     bool
	)

	for {
		line, err := r.readLine()
		if err != nil && err != io.EOF {
			return err
		}

		if len(line) == 0 {
			if err == io.EOF {
				return io.EOF
			}
			if hasData || hasEvent || hasID {
				return emit(SSEEventView{
					Type: eventType,
					ID:   eventID,
					Data: r.scratch,
				})
			}
			continue
		}

		if line[0] == ':' {
			if err == io.EOF {
				return io.EOF
			}
			continue
		}

		if val, ok := cutSSEField(line, ssePrefixData); ok {
			if hasData {
				if len(r.scratch)+1+len(val) > r.maxEvent {
					return ErrSSEEventTooLarge
				}
				r.scratch = append(r.scratch, '\n')
			} else if len(val) > r.maxEvent {
				return ErrSSEEventTooLarge
			}
			r.scratch = append(r.scratch, val...)
			hasData = true
		} else if val, ok := cutSSEField(line, ssePrefixEvent); ok {
			eventType = internSSEEventName(val)
			hasEvent = true
		} else if val, ok := cutSSEField(line, ssePrefixID); ok {
			if !bytes.ContainsRune(val, 0) {
				eventID = string(val)
				hasID = true
			}
		}

		if err == io.EOF {
			return io.EOF
		}
	}
}

func (r *SSEReader) readLine() ([]byte, error) {
	frag, err := r.br.ReadSlice('\n')
	if err == nil {
		if len(frag) > r.maxEvent {
			return nil, ErrSSEEventTooLarge
		}
		return trimSSECRLF(frag), nil
	}
	if err != bufio.ErrBufferFull {
		if err == io.EOF {
			if len(frag) > r.maxEvent {
				return nil, ErrSSEEventTooLarge
			}
			return trimSSECRLF(frag), io.EOF
		}
		return nil, err
	}

	r.lineBuf = append(r.lineBuf[:0], frag...)
	for err == bufio.ErrBufferFull {
		if len(r.lineBuf) > r.maxEvent {
			return nil, ErrSSEEventTooLarge
		}
		frag, err = r.br.ReadSlice('\n')
		r.lineBuf = append(r.lineBuf, frag...)
	}
	if len(r.lineBuf) > r.maxEvent {
		return nil, ErrSSEEventTooLarge
	}
	if err != nil && err != io.EOF {
		return nil, err
	}
	return trimSSECRLF(r.lineBuf), err
}

func cutSSEField(line, prefix []byte) ([]byte, bool) {
	rest, ok := bytes.CutPrefix(line, prefix)
	if !ok {
		return nil, false
	}
	if len(rest) > 0 && rest[0] == ' ' {
		rest = rest[1:]
	}
	return rest, true
}

func trimSSECRLF(b []byte) []byte {
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	if len(b) > 0 && b[len(b)-1] == '\r' {
		b = b[:len(b)-1]
	}
	return b
}

func internSSEEventName(b []byte) string {
	switch string(b) {
	case "content_block_delta":
		return "content_block_delta"
	case "content_block_start":
		return "content_block_start"
	case "content_block_stop":
		return "content_block_stop"
	case "message_start":
		return "message_start"
	case "message_delta":
		return "message_delta"
	case "message_stop":
		return "message_stop"
	case "ping":
		return "ping"
	case "error":
		return "error"
	case "response.created":
		return "response.created"
	case "response.output_text.delta":
		return "response.output_text.delta"
	case "response.function_call_arguments.delta":
		return "response.function_call_arguments.delta"
	case "response.completed":
		return "response.completed"
	default:
		return string(b)
	}
}
