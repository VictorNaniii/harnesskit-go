package session

import (
	"time"

	"github.com/VictorNaniii/harnesskit-go/model"
)

// TurnGroup is an atomic conversation unit (such as an assistant tool-call turn
// paired with all corresponding tool results) that must never be split during
// compaction or window eviction.
type TurnGroup struct {
	ID       string          `json:"id"`
	Messages []model.Message `json:"messages"`
}

// MaskEntry records a single deterministic recoverable observation replacement.
type MaskEntry struct {
	GroupID    string `json:"group_id"`
	MsgIndex   int    `json:"msg_index"`
	PartIndex  int    `json:"part_index"`
	ArtifactID string `json:"artifact_id"`
	Tombstone  string `json:"tombstone"`
}

// MaskManifest is an immutable masking checkpoint persisted inside a session
// so process restarts and forks reproduce byte-identical prompt prefixes.
type MaskManifest struct {
	Epoch          int         `json:"epoch"`
	MaskedUpToID   string      `json:"masked_up_to_id,omitempty"`
	Entries        []MaskEntry `json:"entries,omitempty"`
	Offloads       []MaskEntry `json:"offloads,omitempty"`
	OffloadedCount int         `json:"offloaded_count,omitempty"`
}

// Lookup returns a matching MaskEntry if (groupID, msgIdx, partIdx) was masked.
func (m MaskManifest) Lookup(groupID string, msgIdx, partIdx int) (MaskEntry, bool) {
	for _, e := range m.Entries {
		if e.GroupID == groupID && e.MsgIndex == msgIdx && e.PartIndex == partIdx {
			return e, true
		}
	}
	return MaskEntry{}, false
}

// LookupOffload returns a cached ingest offload entry if (groupID, msgIdx, partIdx)
// was already spilled to ArtifactStore.
func (m MaskManifest) LookupOffload(groupID string, msgIdx, partIdx int) (MaskEntry, bool) {
	for _, e := range m.Offloads {
		if e.GroupID == groupID && e.MsgIndex == msgIdx && e.PartIndex == partIdx {
			return e, true
		}
	}
	return MaskEntry{}, false
}

// Clone returns an independent deep copy of m.
func (m MaskManifest) Clone() MaskManifest {
	out := m
	if len(m.Entries) > 0 {
		out.Entries = make([]MaskEntry, len(m.Entries))
		copy(out.Entries, m.Entries)
	}
	if len(m.Offloads) > 0 {
		out.Offloads = make([]MaskEntry, len(m.Offloads))
		copy(out.Offloads, m.Offloads)
	}
	return out
}

// Steer represents a durable asynchronous guidance message queued for a branch.
type Steer struct {
	ID        string    `json:"id"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"created_at"`
}

// EntryKind classifies one append-only JSONL record in a session log.
type EntryKind string

const (
	KindTurnGroup    EntryKind = "turn_group"
	KindFork         EntryKind = "fork"
	KindPhase        EntryKind = "phase"
	KindMaskManifest EntryKind = "mask_manifest"
	KindSteerEnqueue EntryKind = "steer_enqueue"
	KindSteerAck     EntryKind = "steer_ack"
	KindCheckpoint   EntryKind = "checkpoint"
)

// Entry is one persisted line in a session JSONL log.
type Entry struct {
	Seq        int           `json:"seq"`
	ID         string        `json:"id,omitempty"`
	Branch     string        `json:"branch"`
	ParentID   string        `json:"parent_id,omitempty"`
	Kind       EntryKind     `json:"kind"`
	Timestamp  time.Time     `json:"timestamp"`
	Group      *TurnGroup    `json:"group,omitempty"`
	Phase      string        `json:"phase,omitempty"`
	Manifest   *MaskManifest `json:"manifest,omitempty"`
	Steer      *Steer        `json:"steer,omitempty"`
	SteerID    string        `json:"steer_id,omitempty"`
	Checkpoint string        `json:"checkpoint,omitempty"`
}
