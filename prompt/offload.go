package prompt

import (
	"bytes"
	"encoding/json"

	"github.com/VictorNaniii/harnesskit-go/session"
)

var (
	patDashFail   = []byte("--- FAIL:")
	patFail       = []byte("FAIL")
	patPanic      = []byte("panic:")
	patGoFile     = []byte(".go:")
	patExpected   = []byte("expected")
	patErrorWord  = []byte("error")
	patUndefined  = []byte("undefined")
)

// ExtractGoTestSummary scans raw in a single byte-oriented pass and converts
// only matching failure/panic/compiler diagnostic lines (up to 8) to strings.
func ExtractGoTestSummary(raw []byte) []string {
	var hits []string
	for line := range bytes.Lines(raw) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		isFail := bytes.HasPrefix(trimmed, patDashFail) ||
			bytes.HasPrefix(trimmed, patFail) ||
			bytes.Contains(trimmed, patPanic) ||
			(bytes.Contains(trimmed, patGoFile) &&
				(bytes.Contains(trimmed, patExpected) || bytes.Contains(trimmed, patErrorWord) || bytes.Contains(trimmed, patUndefined)))
		if isFail {
			hits = append(hits, string(trimmed))
			if len(hits) >= 8 {
				break
			}
		}
	}
	return hits
}

// headLines extracts at most the first n lines without splitting the entire payload.
func headLines(data []byte, n int) string {
	if len(data) == 0 || n <= 0 {
		return ""
	}
	pos := 0
	for range n {
		idx := bytes.IndexByte(data[pos:], '\n')
		if idx < 0 {
			return truncateBytes(data, 320)
		}
		pos += idx + 1
	}
	if pos > 0 && data[pos-1] == '\n' {
		pos--
	}
	return truncateBytes(data[:pos], 320)
}

// tailLines extracts at most the last n non-empty lines by scanning backward.
func tailLines(data []byte, n int) string {
	if len(data) == 0 || n <= 0 {
		return ""
	}
	end := len(data)
	for end > 0 && data[end-1] == '\n' {
		end--
	}
	if end == 0 {
		return ""
	}
	pos := end
	for range n {
		idx := bytes.LastIndexByte(data[:pos], '\n')
		if idx < 0 {
			return truncateBytes(data[:end], 320)
		}
		pos = idx
	}
	start := pos + 1
	if start >= end {
		return ""
	}
	return truncateBytes(data[start:end], 320)
}

func truncateBytes(b []byte, maxBytes int) string {
	if len(b) <= maxBytes {
		return string(b)
	}
	return string(b[:maxBytes]) + "..."
}

type offloadStub struct {
	ArtifactID      string   `json:"artifact_id"`
	Bytes           int      `json:"bytes"`
	Lines           int      `json:"lines"`
	PreviewHead     string   `json:"preview_head"`
	PreviewTail     string   `json:"preview_tail"`
	ExtractedErrors []string `json:"extracted_errors,omitempty"`
	RetrievalHint   string   `json:"retrieval_hint"`
}

// FormatOffloadStub renders a compact JSON reference preserving head/tail
// context and deterministic error matches for an offloaded artifact.
func FormatOffloadStub(meta session.ArtifactMeta, data []byte, headCount, tailCount int) string {
	if headCount <= 0 {
		headCount = 4
	}
	if tailCount <= 0 {
		tailCount = 4
	}
	stub := offloadStub{
		ArtifactID:      meta.ID,
		Bytes:           meta.Bytes,
		Lines:           meta.Lines,
		PreviewHead:     headLines(data, headCount),
		PreviewTail:     tailLines(data, tailCount),
		ExtractedErrors: ExtractGoTestSummary(data),
		RetrievalHint:   "Use artifact_slice or artifact_grep with artifact_id to inspect full payload.",
	}
	b, _ := json.Marshal(stub)
	return string(b)
}
