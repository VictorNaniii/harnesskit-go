package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/VictorNaniii/harnesskit-go/model"
)

// Store appends and reloads immutable session log Entries.
type Store interface {
	Append(ctx context.Context, e Entry) error
	Load(ctx context.Context) ([]Entry, error)
}

// JSONLStore persists session Entries as newline-delimited JSON records.
type JSONLStore struct {
	mu   sync.Mutex
	path string
	file *os.File
}

// OpenJSONLStore opens or creates path for append-only JSONL persistence.
func OpenJSONLStore(path string) (*JSONLStore, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	return &JSONLStore{path: path, file: f}, nil
}

// Close closes the underlying append file handle.
func (s *JSONLStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

// Append writes e as a single JSON line and fsyncs the file.
func (s *JSONLStore) Append(ctx context.Context, e Entry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	b = append(b, '\n')

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return errors.New("session: store is closed")
	}
	if _, err := s.file.Write(b); err != nil {
		return err
	}
	return s.file.Sync()
}

// Load reads all complete newline-terminated JSONL entries from disk,
// ignoring an incomplete trailing fragment left by an unclean crash.
func (s *JSONLStore) Load(ctx context.Context) ([]Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	path := s.path
	s.mu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 8<<10)
	var entries []Entry
	for {
		line, rerr := br.ReadBytes('\n')
		if rerr != nil && rerr != io.EOF {
			return nil, rerr
		}
		if rerr == io.EOF {
			if !bytes.HasSuffix(line, []byte{'\n'}) {
				// Ignore incomplete trailing line without newline delimiter.
				break
			}
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var e Entry
			if uerr := json.Unmarshal(trimmed, &e); uerr != nil {
				return nil, fmt.Errorf("session: corrupt JSONL entry: %w", uerr)
			}
			entries = append(entries, e)
		}
		if rerr == io.EOF {
			break
		}
	}
	return entries, nil
}

type treeNode struct {
	ID       string
	ParentID string
	Branch   string
	Group    TurnGroup
}

// TreeOption configures a session Tree.
type TreeOption func(*Tree)

// WithStore attaches durable JSONL persistence to the Tree.
func WithStore(s Store) TreeOption {
	return func(t *Tree) {
		t.store = s
	}
}

// WithClock overrides the timestamp source (useful for deterministic tests).
func WithClock(fn func() time.Time) TreeOption {
	return func(t *Tree) {
		t.clock = fn
	}
}

// Tree manages a branchable session DAG with durable steers, phase metadata,
// persisted MaskManifests, and branch-scoped typed state.
type Tree struct {
	mu          sync.RWMutex
	store       Store
	clock       func() time.Time
	seq         int
	steerSeq    int
	nodes       map[string]treeNode
	heads       map[string]string
	phases      map[string]string
	manifests   map[string]MaskManifest
	checkpoints map[string]string
	steers      map[string][]Steer
	state       map[string]map[string]any
}

// NewTree constructs an empty session Tree initialized with mainBranch.
func NewTree(mainBranch, initialPhase string, opts ...TreeOption) *Tree {
	if mainBranch == "" {
		mainBranch = "main"
	}
	t := &Tree{
		clock:       time.Now,
		nodes:       make(map[string]treeNode),
		heads:       map[string]string{mainBranch: ""},
		phases:      map[string]string{mainBranch: initialPhase},
		manifests:   make(map[string]MaskManifest),
		checkpoints: make(map[string]string),
		steers:      make(map[string][]Steer),
		state:       make(map[string]map[string]any),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(t)
		}
	}
	return t
}

// LoadTree reconstructs a Tree by replaying persisted Entries from store.
func LoadTree(ctx context.Context, store Store, opts ...TreeOption) (*Tree, error) {
	allOpts := append([]TreeOption{WithStore(store)}, opts...)
	t := NewTree("main", "", allOpts...)
	if store == nil {
		return t, nil
	}
	entries, err := store.Load(ctx)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		t.applyEntryLocked(e)
	}
	return t, nil
}

func (t *Tree) applyEntryLocked(e Entry) {
	if e.Seq > t.seq {
		t.seq = e.Seq
	}
	switch e.Kind {
	case KindTurnGroup:
		if e.Group != nil {
			t.nodes[e.ID] = treeNode{
				ID:       e.ID,
				ParentID: e.ParentID,
				Branch:   e.Branch,
				Group:    *e.Group,
			}
			t.heads[e.Branch] = e.ID
		}
	case KindFork:
		t.heads[e.Branch] = e.ParentID
		if e.Phase != "" {
			t.phases[e.Branch] = e.Phase
		}
		if e.Manifest != nil {
			t.manifests[e.Branch] = e.Manifest.Clone()
		}
	case KindPhase:
		t.phases[e.Branch] = e.Phase
	case KindMaskManifest:
		if e.Manifest != nil {
			t.manifests[e.Branch] = e.Manifest.Clone()
		}
	case KindCheckpoint:
		t.checkpoints[e.Branch] = e.Checkpoint
	case KindSteerEnqueue:
		if e.Steer != nil {
			t.steerSeq++
			t.steers[e.Branch] = append(t.steers[e.Branch], *e.Steer)
		}
	case KindSteerAck:
		cur := t.steers[e.Branch]
		filtered := cur[:0]
		for _, st := range cur {
			if st.ID != e.SteerID {
				filtered = append(filtered, st)
			}
		}
		t.steers[e.Branch] = filtered
	}
}

func (t *Tree) appendEntry(ctx context.Context, e Entry) error {
	if t.store != nil {
		if err := t.store.Append(ctx, e); err != nil {
			return err
		}
	}
	t.applyEntryLocked(e)
	return nil
}

// AppendGroup appends g to branch and returns the assigned node ID.
func (t *Tree) AppendGroup(ctx context.Context, branch string, g TurnGroup) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	nextSeq := t.seq + 1
	id := fmt.Sprintf("node_%04d", nextSeq)
	parent := t.heads[branch]
	gCopy := g
	gCopy.Messages = append([]model.Message(nil), g.Messages...)
	e := Entry{
		Seq:       nextSeq,
		ID:        id,
		Branch:    branch,
		ParentID:  parent,
		Kind:      KindTurnGroup,
		Timestamp: t.clock().UTC(),
		Group:     &gCopy,
	}
	if err := t.appendEntry(ctx, e); err != nil {
		return "", err
	}
	return id, nil
}

// Fork creates newBranch anchored at ancestorID without mutating parent history.
func (t *Tree) Fork(ctx context.Context, newBranch, ancestorID, phase string) error {
	if newBranch == "" {
		return errors.New("session: empty fork branch name")
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if _, exists := t.heads[newBranch]; exists {
		return fmt.Errorf("session: branch %q already exists", newBranch)
	}
	var manifestPtr *MaskManifest
	if ancestorID != "" {
		n, ok := t.nodes[ancestorID]
		if !ok {
			return fmt.Errorf("session: unknown ancestor node %q", ancestorID)
		}
		if phase == "" {
			phase = t.phases[n.Branch]
		}
		if m, has := t.manifests[n.Branch]; has {
			mc := m.Clone()
			manifestPtr = &mc
		}
	}
	nextSeq := t.seq + 1
	e := Entry{
		Seq:       nextSeq,
		Branch:    newBranch,
		ParentID:  ancestorID,
		Kind:      KindFork,
		Timestamp: t.clock().UTC(),
		Phase:     phase,
		Manifest:  manifestPtr,
	}
	return t.appendEntry(ctx, e)
}

// SetPhase records a deterministic phase change on branch.
func (t *Tree) SetPhase(ctx context.Context, branch, phase string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	nextSeq := t.seq + 1
	return t.appendEntry(ctx, Entry{
		Seq:       nextSeq,
		Branch:    branch,
		Kind:      KindPhase,
		Timestamp: t.clock().UTC(),
		Phase:     phase,
	})
}

// Phase returns the active phase for branch.
func (t *Tree) Phase(branch string) string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.phases[branch]
}

// CommitManifest persists an immutable MaskManifest for branch.
func (t *Tree) CommitManifest(ctx context.Context, branch string, m MaskManifest) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	nextSeq := t.seq + 1
	mc := m.Clone()
	return t.appendEntry(ctx, Entry{
		Seq:       nextSeq,
		Branch:    branch,
		Kind:      KindMaskManifest,
		Timestamp: t.clock().UTC(),
		Manifest:  &mc,
	})
}

// Manifest returns a copy of branch's latest persisted MaskManifest.
func (t *Tree) Manifest(branch string) MaskManifest {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.manifests[branch].Clone()
}

// CommitCheckpoint persists a branch compaction checkpoint summary.
func (t *Tree) CommitCheckpoint(ctx context.Context, branch, summary string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	nextSeq := t.seq + 1
	return t.appendEntry(ctx, Entry{
		Seq:        nextSeq,
		Branch:     branch,
		Kind:       KindCheckpoint,
		Timestamp:  t.clock().UTC(),
		Checkpoint: summary,
	})
}

// Checkpoint returns branch's latest checkpoint summary.
func (t *Tree) Checkpoint(branch string) string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.checkpoints[branch]
}

// EnqueueSteer persists a pending steer delivery obligation on branch.
func (t *Tree) EnqueueSteer(ctx context.Context, branch, text string) (Steer, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	nextSeq := t.seq + 1
	st := Steer{
		ID:        fmt.Sprintf("steer_%04d", nextSeq),
		Text:      text,
		CreatedAt: t.clock().UTC(),
	}
	if err := t.appendEntry(ctx, Entry{
		Seq:       nextSeq,
		Branch:    branch,
		Kind:      KindSteerEnqueue,
		Timestamp: st.CreatedAt,
		Steer:     &st,
	}); err != nil {
		return Steer{}, err
	}
	return st, nil
}

// PendingSteers returns a copy of unacknowledged steers queued for branch.
func (t *Tree) PendingSteers(branch string) []Steer {
	t.mu.RLock()
	defer t.mu.RUnlock()
	src := t.steers[branch]
	if len(src) == 0 {
		return nil
	}
	out := make([]Steer, len(src))
	copy(out, src)
	return out
}

// AckSteer marks steerID as delivered and removes it from PendingSteers.
func (t *Tree) AckSteer(ctx context.Context, branch, steerID string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	nextSeq := t.seq + 1
	return t.appendEntry(ctx, Entry{
		Seq:       nextSeq,
		Branch:    branch,
		Kind:      KindSteerAck,
		Timestamp: t.clock().UTC(),
		SteerID:   steerID,
	})
}

// Head returns the head node ID for branch.
func (t *Tree) Head(branch string) string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.heads[branch]
}

// Groups returns the ordered TurnGroup history along branch from root to head.
func (t *Tree) Groups(branch string) []TurnGroup {
	t.mu.RLock()
	defer t.mu.RUnlock()

	var rev []TurnGroup
	cur := t.heads[branch]
	for cur != "" {
		n, ok := t.nodes[cur]
		if !ok {
			break
		}
		rev = append(rev, n.Group)
		cur = n.ParentID
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}
