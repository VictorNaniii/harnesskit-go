package prompt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
)

// ErrArtifactNotFound indicates an artifact ID is missing from the store.
var ErrArtifactNotFound = errors.New("prompt: artifact not found")

// ArtifactMeta describes an offloaded payload stored outside the active prompt.
type ArtifactMeta struct {
	ID    string `json:"id"`
	Bytes int    `json:"bytes"`
	Lines int    `json:"lines"`
}

// ArtifactStore stores and retrieves oversized tool payloads out of band.
type ArtifactStore interface {
	Put(ctx context.Context, data []byte) (ArtifactMeta, error)
	Get(ctx context.Context, id string) ([]byte, error)
	Stat(ctx context.Context, id string) (ArtifactMeta, error)
}

// MemArtifactStore is a concurrency-safe, content-addressed ArtifactStore.
type MemArtifactStore struct {
	mu    sync.RWMutex
	blobs map[string][]byte
	meta  map[string]ArtifactMeta
}

// NewMemArtifactStore constructs an empty in-memory ArtifactStore.
func NewMemArtifactStore() *MemArtifactStore {
	return &MemArtifactStore{
		blobs: make(map[string][]byte),
		meta:  make(map[string]ArtifactMeta),
	}
}

// Put hashes data with SHA-256 and stores an immutable copy under art_<hash>.
func (s *MemArtifactStore) Put(_ context.Context, data []byte) (ArtifactMeta, error) {
	sum := sha256.Sum256(data)
	id := "art_" + hex.EncodeToString(sum[:6])
	lines := countLines(data)
	m := ArtifactMeta{ID: id, Bytes: len(data), Lines: lines}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.blobs[id]; !exists {
		s.blobs[id] = bytes.Clone(data)
		s.meta[id] = m
	}
	return m, nil
}

// Get returns a defensive copy of the stored artifact payload.
func (s *MemArtifactStore) Get(_ context.Context, id string) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.blobs[id]
	if !ok {
		return nil, ErrArtifactNotFound
	}
	return bytes.Clone(b), nil
}

// Stat returns metadata for id without copying its payload.
func (s *MemArtifactStore) Stat(_ context.Context, id string) (ArtifactMeta, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.meta[id]
	if !ok {
		return ArtifactMeta{}, ErrArtifactNotFound
	}
	return m, nil
}

// Slice returns 1-indexed inclusive lines [startLine, endLine] from an artifact.
func Slice(ctx context.Context, store ArtifactStore, id string, startLine, endLine int) (string, error) {
	raw, err := store.Get(ctx, id)
	if err != nil {
		return "", err
	}
	if startLine < 1 {
		startLine = 1
	}
	lines := strings.Split(string(raw), "\n")
	if startLine > len(lines) {
		return "", nil
	}
	if endLine <= 0 || endLine > len(lines) {
		endLine = len(lines)
	}
	if endLine < startLine {
		return "", nil
	}
	var out strings.Builder
	for i := startLine; i <= endLine; i++ {
		fmt.Fprintf(&out, "%d: %s\n", i, lines[i-1])
	}
	return out.String(), nil
}

// Grep searches an artifact line-by-line and returns matching lines with contextLines.
func Grep(ctx context.Context, store ArtifactStore, id, pattern string, contextLines int) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("prompt: invalid grep pattern: %w", err)
	}
	raw, err := store.Get(ctx, id)
	if err != nil {
		return "", err
	}
	if contextLines < 0 {
		contextLines = 0
	}
	lines := strings.Split(string(raw), "\n")
	emit := make([]bool, len(lines))
	for i, line := range lines {
		if re.MatchString(line) {
			lo := max(0, i-contextLines)
			hi := min(len(lines)-1, i+contextLines)
			for j := lo; j <= hi; j++ {
				emit[j] = true
			}
		}
	}
	var out strings.Builder
	for i, ok := range emit {
		if ok {
			fmt.Fprintf(&out, "%d: %s\n", i+1, lines[i])
		}
	}
	return out.String(), nil
}

// ExtractGoTestSummary deterministically extracts failure, panic, and compiler
// diagnostic lines from noisy command output without LLM calls.
func ExtractGoTestSummary(raw []byte) []string {
	var hits []string
	for line := range bytes.Lines(raw) {
		s := strings.TrimSpace(string(line))
		if s == "" {
			continue
		}
		if strings.HasPrefix(s, "--- FAIL:") ||
			strings.HasPrefix(s, "FAIL") ||
			strings.Contains(s, "panic:") ||
			strings.Contains(s, ".go:") && (strings.Contains(s, "expected") || strings.Contains(s, "error") || strings.Contains(s, "undefined")) {
			hits = append(hits, s)
			if len(hits) >= 8 {
				break
			}
		}
	}
	return hits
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

// FormatOffloadStub renders a compact JSON handle preserving head/tail context
// and deterministic error matches.
func FormatOffloadStub(meta ArtifactMeta, data []byte, headLines, tailLines int) string {
	lines := strings.Split(string(data), "\n")
	if headLines <= 0 {
		headLines = 4
	}
	if tailLines <= 0 {
		tailLines = 4
	}
	headEnd := min(len(lines), headLines)
	tailStart := max(headEnd, len(lines)-tailLines)
	stub := offloadStub{
		ArtifactID:      meta.ID,
		Bytes:           meta.Bytes,
		Lines:           meta.Lines,
		PreviewHead:     truncateRunes(strings.Join(lines[:headEnd], "\n"), 320),
		PreviewTail:     truncateRunes(strings.Join(lines[tailStart:], "\n"), 320),
		ExtractedErrors: ExtractGoTestSummary(data),
		RetrievalHint:   "Use artifact_slice or artifact_grep with artifact_id to inspect full payload.",
	}
	b, _ := json.Marshal(stub)
	return string(b)
}

func countLines(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := bytes.Count(b, []byte{'\n'})
	if b[len(b)-1] != '\n' {
		n++
	}
	return n
}

func truncateRunes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "..."
}
