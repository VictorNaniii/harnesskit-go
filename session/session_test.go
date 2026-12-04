package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VictorNaniii/harnesskit-go/model"
)

func TestJSONLTreeRecoveryForkAndSteers(t *testing.T) {
	ctx := context.Background()
	logPath := filepath.Join(t.TempDir(), "session.jsonl")
	store, err := OpenJSONLStore(logPath)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	tree := NewTree("main", "prober", WithStore(store), WithClock(func() time.Time { return now }))

	id1, err := tree.AppendGroup(ctx, "main", TurnGroup{
		ID:       "g1",
		Messages: []model.Message{{Role: model.RoleUser, Parts: []model.Part{{Kind: model.PartText, Text: "Explain Go maps"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tree.SetPhase(ctx, "main", "teacher"); err != nil {
		t.Fatal(err)
	}
	if err := tree.CommitManifest(ctx, "main", MaskManifest{
		Epoch:        1,
		MaskedUpToID: "g1",
		Entries:      []MaskEntry{{GroupID: "g1", MsgIndex: 0, PartIndex: 0, ArtifactID: "art_0123456789ab", Tombstone: "[masked]"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := tree.CommitCheckpoint(ctx, "main", "Discussed Swiss tables"); err != nil {
		t.Fatal(err)
	}
	st1, err := tree.EnqueueSteer(ctx, "main", "visual ready")
	if err != nil {
		t.Fatal(err)
	}
	st2, err := tree.EnqueueSteer(ctx, "main", "quiz reminder")
	if err != nil {
		t.Fatal(err)
	}
	if err := tree.AckSteer(ctx, "main", st1.ID); err != nil {
		t.Fatal(err)
	}

	if err := tree.Fork(ctx, "side-chat", id1, "tangent"); err != nil {
		t.Fatal(err)
	}
	if _, err := tree.AppendGroup(ctx, "side-chat", TurnGroup{
		ID:       "side_1",
		Messages: []model.Message{{Role: model.RoleUser, Parts: []model.Part{{Kind: model.PartText, Text: "What about load factor?"}}}},
	}); err != nil {
		t.Fatal(err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate partial crash write lacking trailing newline; LoadTree must ignore it.
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"seq":999,"kind":"truncated"`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	reopened, err := OpenJSONLStore(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	loaded, err := LoadTree(ctx, reopened)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Phase("main") != "teacher" || loaded.Phase("side-chat") != "tangent" {
		t.Fatalf("unexpected loaded phases: main=%q side=%q", loaded.Phase("main"), loaded.Phase("side-chat"))
	}
	if len(loaded.Groups("main")) != 1 || len(loaded.Groups("side-chat")) != 2 {
		t.Fatalf("unexpected branch group counts: main=%d side=%d", len(loaded.Groups("main")), len(loaded.Groups("side-chat")))
	}
	if loaded.Checkpoint("main") != "Discussed Swiss tables" {
		t.Fatalf("checkpoint lost on reload: %q", loaded.Checkpoint("main"))
	}
	if m := loaded.Manifest("main"); m.Epoch != 1 || len(m.Entries) != 1 {
		t.Fatalf("manifest lost on reload: %+v", m)
	}
	if sm := loaded.Manifest("side-chat"); sm.Epoch != 1 {
		t.Fatalf("fork did not inherit parent manifest: %+v", sm)
	}
	steers := loaded.PendingSteers("main")
	if len(steers) != 1 || steers[0].ID != st2.ID {
		t.Fatalf("unexpected pending steers after AckSteer + reload: %+v", steers)
	}
}

func TestDiskArtifactStoreAndSlicing(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "artifacts")
	ds, err := OpenDiskArtifactStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer ds.Close()

	payload := []byte("alpha\nbeta\n--- FAIL: TestRace\ngamma\n")
	meta, err := ds.Put(ctx, payload)
	if err != nil {
		t.Fatal(err)
	}
	// Idempotent re-put returns identical meta.
	meta2, err := ds.Put(ctx, payload)
	if err != nil || meta != meta2 {
		t.Fatalf("idempotent put mismatch: %+v vs %+v (err=%v)", meta, meta2, err)
	}

	got, err := ds.Get(ctx, meta.ID)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("Get mismatch: %q err=%v", got, err)
	}
	st, err := ds.Stat(ctx, meta.ID)
	if err != nil || st.Lines != 4 || st.Bytes != len(payload) {
		t.Fatalf("Stat mismatch: %+v err=%v", st, err)
	}

	// Reject traversal / invalid IDs strictly.
	if _, err := ds.Get(ctx, "../secret"); !errors.Is(err, ErrInvalidArtifactID) {
		t.Fatalf("expected ErrInvalidArtifactID, got %v", err)
	}
	if _, err := ds.Get(ctx, "art_000000000000"); !errors.Is(err, ErrArtifactNotFound) {
		t.Fatalf("expected ErrArtifactNotFound, got %v", err)
	}

	sliced, err := SliceArtifact(ctx, ds, meta.ID, 2, 3)
	if err != nil || !strings.Contains(sliced, "3: --- FAIL: TestRace") {
		t.Fatalf("SliceArtifact failed: %q err=%v", sliced, err)
	}
	grepped, err := GrepArtifact(ctx, ds, meta.ID, "FAIL", 1)
	if err != nil || !strings.Contains(grepped, "2: beta") || !strings.Contains(grepped, "4: gamma") {
		t.Fatalf("GrepArtifact failed: %q err=%v", grepped, err)
	}
}

func TestStateKeyBranchIsolationAndConcurrency(t *testing.T) {
	ctx := context.Background()
	tree := NewTree("main", "code")
	kCount := NewStateKey[int]("retry_count")

	var wg sync.WaitGroup
	for i := range 8 {
		branch := "worker"
		if i%2 == 0 {
			branch = "main"
		}
		wg.Go(func() {
			for n := range 20 {
				SetState(tree, branch, kCount, n)
				_, _ = GetState(tree, branch, kCount)
				_, _ = tree.AppendGroup(ctx, branch, TurnGroup{ID: "g"})
			}
		})
	}
	wg.Wait()

	SetState(tree, "main", kCount, 42)
	SetState(tree, "worker", kCount, 7)
	vMain, okM := GetState(tree, "main", kCount)
	vWork, okW := GetState(tree, "worker", kCount)
	if !okM || !okW || vMain != 42 || vWork != 7 {
		t.Fatalf("state branch isolation broken: main=%d(%v) worker=%d(%v)", vMain, okM, vWork, okW)
	}
}

type failingAppendStore struct {
	fail bool
	logs []Entry
}

func (s *failingAppendStore) Append(_ context.Context, e Entry) error {
	if s.fail {
		return errors.New("disk full")
	}
	s.logs = append(s.logs, e)
	return nil
}

func (s *failingAppendStore) Load(_ context.Context) ([]Entry, error) {
	return append([]Entry(nil), s.logs...), nil
}

func TestFailedAppendPreservesSeqAndConcurrentDiskPut(t *testing.T) {
	ctx := context.Background()
	st := &failingAppendStore{fail: true}
	tree := NewTree("main", "code", WithStore(st))

	if _, err := tree.AppendGroup(ctx, "main", TurnGroup{ID: "g1"}); err == nil {
		t.Fatalf("expected failingAppendStore error")
	}
	if tree.Head("main") != "" || len(tree.Groups("main")) != 0 {
		t.Fatalf("failed append mutated tree state")
	}

	st.fail = false
	id, err := tree.AppendGroup(ctx, "main", TurnGroup{ID: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	if id != "node_0001" {
		t.Fatalf("failed append leaked seq: expected node_0001, got %s", id)
	}

	artDir := filepath.Join(t.TempDir(), "concurrent_art")
	ds, err := OpenDiskArtifactStore(artDir)
	if err != nil {
		t.Fatal(err)
	}
	defer ds.Close()

	blob := []byte(strings.Repeat("atomic-payload-", 200))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			m, putErr := ds.Put(ctx, blob)
			if putErr != nil {
				t.Errorf("concurrent Put failed: %v", putErr)
				return
			}
			got, getErr := ds.Get(ctx, m.ID)
			if getErr != nil || string(got) != string(blob) {
				t.Errorf("concurrent Get mismatch: err=%v len=%d", getErr, len(got))
			}
		})
	}
	wg.Wait()

	entries, err := os.ReadDir(artDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".tmp_") {
			t.Fatalf("leftover temp file in artifact store: %s", ent.Name())
		}
	}
}
