package sse

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"sync"
)

const (
	defaultReaderSize    = 8 << 10  // 8 KiB pooled bufio.Reader
	defaultMaxEventBytes = 4 << 20  // 4 MiB DoS cap per event
	maxPooledScratchCap  = 64 << 10 // drop oversized scratch buffers on Close
)

// ErrEventTooLarge indicates a single SSE line or assembled event exceeded MaxEventBytes.
var ErrEventTooLarge = errors.New("sse: event exceeds maximum allowed bytes")

var (
	prefixData  = []byte("data:")
	prefixEvent = []byte("event:")
	prefixID    = []byte("id:")
)

var bufioReaderPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, defaultReaderSize)
	},
}

// Config configures an SSE Reader. Zero values select safe defaults.
type Config struct {
	MaxEventBytes int
}

// Event is an owned SSE frame safe to retain across iterations.
type Event struct {
	Type string
	ID   string
	Data []byte
}

// EventView exposes an SSE frame whose Data slice aliases the Reader's internal
// scratch buffer and is valid only until the callback returns.
type EventView struct {
	Type string
	ID   string
	Data []byte
}

// Reader incrementally decodes SSE frames from an io.Reader.
type Reader struct {
	br       *bufio.Reader
	maxEvent int
	scratch  []byte
	lineBuf  []byte
	closed   bool
}

// NewReader acquires a pooled bufio.Reader wrapped around r.
// Call Close when finished to release the reader back to the pool.
func NewReader(r io.Reader, cfg Config) *Reader {
	maxEvent := cfg.MaxEventBytes
	if maxEvent <= 0 {
		maxEvent = defaultMaxEventBytes
	}
	br := bufioReaderPool.Get().(*bufio.Reader)
	br.Reset(r)
	return &Reader{
		br:       br,
		maxEvent: maxEvent,
		scratch:  make([]byte, 0, 4<<10),
	}
}

// Reset rebinds the Reader to a new underlying stream without allocating a new
// bufio.Reader or scratch slice.
func (r *Reader) Reset(src io.Reader) {
	if r.br == nil {
		r.br = bufioReaderPool.Get().(*bufio.Reader)
	}
	r.br.Reset(src)
	r.scratch = r.scratch[:0]
	r.lineBuf = r.lineBuf[:0]
	r.closed = false
}

// Close detaches the underlying io.Reader and returns the bufio.Reader to the pool.
func (r *Reader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	if r.br != nil {
		r.br.Reset(nil)
		bufioReaderPool.Put(r.br)
		r.br = nil
	}
	if cap(r.scratch) > maxPooledScratchCap {
		r.scratch = nil
	}
	if cap(r.lineBuf) > maxPooledScratchCap {
		r.lineBuf = nil
	}
	return nil
}

// Next returns the next owned Event from the stream or io.EOF at stream end.
func (r *Reader) Next() (Event, error) {
	var out Event
	var got bool
	err := r.nextFrame(func(ev EventView) error {
		out = Event{
			Type: ev.Type,
			ID:   ev.ID,
			Data: bytes.Clone(ev.Data),
		}
		got = true
		return nil
	})
	if err != nil {
		return Event{}, err
	}
	if !got {
		return Event{}, io.EOF
	}
	return out, nil
}

// Scan streams all events to fn without cloning Data per frame.
// Callers must decode or clone ev.Data before fn returns.
func (r *Reader) Scan(fn func(EventView) error) error {
	for {
		var dispatched bool
		err := r.nextFrame(func(ev EventView) error {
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

func (r *Reader) nextFrame(emit func(EventView) error) error {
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
				// EOF immediately after a single newline is not a blank-line terminator.
				return io.EOF
			}
			if hasData || hasEvent || hasID {
				view := EventView{
					Type: eventType,
					ID:   eventID,
					Data: r.scratch,
				}
				return emit(view)
			}
			continue
		}

		if line[0] == ':' {
			if err == io.EOF {
				return io.EOF
			}
			continue
		}

		if val, ok := cutField(line, prefixData); ok {
			if hasData {
				if len(r.scratch)+1+len(val) > r.maxEvent {
					return ErrEventTooLarge
				}
				r.scratch = append(r.scratch, '\n')
			} else if len(val) > r.maxEvent {
				return ErrEventTooLarge
			}
			r.scratch = append(r.scratch, val...)
			hasData = true
		} else if val, ok := cutField(line, prefixEvent); ok {
			eventType = internEventName(val)
			hasEvent = true
		} else if val, ok := cutField(line, prefixID); ok {
			if !bytes.ContainsRune(val, 0) {
				eventID = string(val)
				hasID = true
			}
		}

		if err == io.EOF {
			// Standard SSE does not dispatch an incomplete event lacking a trailing
			// blank line; drop partial trailing data on EOF.
			return io.EOF
		}
	}
}

func (r *Reader) readLine() ([]byte, error) {
	frag, err := r.br.ReadSlice('\n')
	if err == nil {
		if len(frag) > r.maxEvent {
			return nil, ErrEventTooLarge
		}
		return trimCRLF(frag), nil
	}
	if err != bufio.ErrBufferFull {
		if err == io.EOF {
			if len(frag) > r.maxEvent {
				return nil, ErrEventTooLarge
			}
			return trimCRLF(frag), io.EOF
		}
		return nil, err
	}

	r.lineBuf = append(r.lineBuf[:0], frag...)
	for err == bufio.ErrBufferFull {
		if len(r.lineBuf) > r.maxEvent {
			return nil, ErrEventTooLarge
		}
		frag, err = r.br.ReadSlice('\n')
		r.lineBuf = append(r.lineBuf, frag...)
	}
	if len(r.lineBuf) > r.maxEvent {
		return nil, ErrEventTooLarge
	}
	if err != nil && err != io.EOF {
		return nil, err
	}
	return trimCRLF(r.lineBuf), err
}

func cutField(line, prefix []byte) ([]byte, bool) {
	rest, ok := bytes.CutPrefix(line, prefix)
	if !ok {
		return nil, false
	}
	if len(rest) > 0 && rest[0] == ' ' {
		rest = rest[1:]
	}
	return rest, true
}

func trimCRLF(b []byte) []byte {
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	if len(b) > 0 && b[len(b)-1] == '\r' {
		b = b[:len(b)-1]
	}
	return b
}

// internEventName avoids per-frame string allocations for common Anthropic and
// OpenAI SSE event types without holding locks or growing a global table.
func internEventName(b []byte) string {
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
