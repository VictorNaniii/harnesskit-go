package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
)

// ErrArtifactNotFound indicates no artifact exists for the requested ID.
var ErrArtifactNotFound = errors.New("session: artifact not found")

// ErrInvalidArtifactID indicates an artifact ID failed canonical format checks.
var ErrInvalidArtifactID = errors.New("session: invalid artifact id")

// ArtifactMeta describes an offloaded payload stored outside prompt history.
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

func makeArtifactID(data []byte) string {
	sum := sha256.Sum256(data)
	return "art_" + hex.EncodeToString(sum[:6])
}

func isValidArtifactID(id string) bool {
	if len(id) != 16 || !strings.HasPrefix(id, "art_") {
		return false
	}
	for i := 4; i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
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

// MemArtifactStore is a concurrency-safe in-memory content-addressed ArtifactStore.
type MemArtifactStore struct {
	mu    sync.RWMutex
	blobs map[string][]byte
	meta  map[string]ArtifactMeta
}

// NewMemArtifactStore creates an empty MemArtifactStore.
func NewMemArtifactStore() *MemArtifactStore {
	return &MemArtifactStore{
		blobs: make(map[string][]byte),
		meta:  make(map[string]ArtifactMeta),
	}
}

// Put hashes data with SHA-256 and stores an immutable copy under art_<hash>.
func (s *MemArtifactStore) Put(_ context.Context, data []byte) (ArtifactMeta, error) {
	id := makeArtifactID(data)
	m := ArtifactMeta{ID: id, Bytes: len(data), Lines: countLines(data)}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.blobs[id]; !exists {
		s.blobs[id] = bytes.Clone(data)
		s.meta[id] = m
	}
	return m, nil
}

// Get returns a defensive copy of the payload for id.
func (s *MemArtifactStore) Get(_ context.Context, id string) ([]byte, error) {
	if !isValidArtifactID(id) {
		return nil, ErrInvalidArtifactID
	}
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
	if !isValidArtifactID(id) {
		return ArtifactMeta{}, ErrInvalidArtifactID
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.meta[id]
	if !ok {
		return ArtifactMeta{}, ErrArtifactNotFound
	}
	return m, nil
}

// DiskArtifactStore is a content-addressed ArtifactStore confined to a
// workspace directory via Go 1.24+ os.OpenRoot.
type DiskArtifactStore struct {
	root   *os.Root
	tmpSeq atomic.Uint64
}

// OpenDiskArtifactStore creates dir if needed and confines all artifact I/O to dir.
func OpenDiskArtifactStore(dir string) (*DiskArtifactStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &DiskArtifactStore{root: root}, nil
}

// Close closes the underlying os.Root directory handle.
func (s *DiskArtifactStore) Close() error {
	if s == nil || s.root == nil {
		return nil
	}
	return s.root.Close()
}

// Put writes data atomically via a unique temp file, Sync, Close, and
// os.Root.Rename under its content-addressed ID.
func (s *DiskArtifactStore) Put(ctx context.Context, data []byte) (ArtifactMeta, error) {
	if err := ctx.Err(); err != nil {
		return ArtifactMeta{}, err
	}
	id := makeArtifactID(data)
	meta := ArtifactMeta{ID: id, Bytes: len(data), Lines: countLines(data)}

	if _, err := s.root.Stat(id); err == nil {
		return meta, nil
	}

	tmp := fmt.Sprintf(".tmp_%s_%d", id, s.tmpSeq.Add(1))
	f, err := s.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return ArtifactMeta{}, err
	}
	cleanupTmp := func() {
		_ = f.Close()
		_ = s.root.Remove(tmp)
	}
	if _, werr := f.Write(data); werr != nil {
		cleanupTmp()
		return ArtifactMeta{}, werr
	}
	if serr := f.Sync(); serr != nil {
		cleanupTmp()
		return ArtifactMeta{}, serr
	}
	if cerr := f.Close(); cerr != nil {
		_ = s.root.Remove(tmp)
		return ArtifactMeta{}, cerr
	}
	if rerr := s.root.Rename(tmp, id); rerr != nil {
		_ = s.root.Remove(tmp)
		if _, serr := s.root.Stat(id); serr == nil {
			return meta, nil
		}
		return ArtifactMeta{}, rerr
	}
	return meta, nil
}

// Get reads the raw bytes for id from the confined root directory.
func (s *DiskArtifactStore) Get(ctx context.Context, id string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !isValidArtifactID(id) {
		return nil, ErrInvalidArtifactID
	}
	b, err := s.root.ReadFile(id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrArtifactNotFound
		}
		return nil, err
	}
	return b, nil
}

// Stat returns size and line metadata for id.
func (s *DiskArtifactStore) Stat(ctx context.Context, id string) (ArtifactMeta, error) {
	b, err := s.Get(ctx, id)
	if err != nil {
		return ArtifactMeta{}, err
	}
	return ArtifactMeta{ID: id, Bytes: len(b), Lines: countLines(b)}, nil
}

// SliceArtifact returns 1-indexed inclusive lines [startLine, endLine] from id.
func SliceArtifact(ctx context.Context, store ArtifactStore, id string, startLine, endLine int) (string, error) {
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

// GrepArtifact searches id line-by-line for pattern and returns matches with
// contextLines of surrounding lines.
func GrepArtifact(ctx context.Context, store ArtifactStore, id, pattern string, contextLines int) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("session: invalid grep pattern: %w", err)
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
