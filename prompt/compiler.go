package prompt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/VictorNaniii/harnesskit-go/model"
	"github.com/VictorNaniii/harnesskit-go/session"
)

// ErrOrphanedToolCall indicates a TurnGroup violated tool_use/tool_result pairing.
var ErrOrphanedToolCall = errors.New("prompt: turn group has unpaired tool_use or tool_result")

// CompactionPolicy selects the prompt management strategy.
type CompactionPolicy uint8

const (
	PolicyUnmanaged CompactionPolicy = iota
	PolicyNaiveSlidingWindow
	PolicyWatermarkMasking
	PolicyIngestOffloadWatermarkMasking
)

// String returns a human-readable policy label.
func (p CompactionPolicy) String() string {
	switch p {
	case PolicyUnmanaged:
		return "Unmanaged"
	case PolicyNaiveSlidingWindow:
		return "NaiveSlidingWindow"
	case PolicyWatermarkMasking:
		return "WatermarkMasking"
	case PolicyIngestOffloadWatermarkMasking:
		return "IngestOffload+WatermarkMasking"
	default:
		return "Unknown"
	}
}

// Config configures the 4-stage deterministic context Compiler.
type Config struct {
	Policy                 CompactionPolicy
	TargetProvider         model.ProviderID
	TargetModel            string
	OffloadThresholdBytes  int
	WindowTokens           int
	HighWaterRatio         float64
	LowWaterRatio          float64
	HardCeilingRatio       float64
	KeepRecentGroups       int
	CacheWriteMult         float64
	CacheReadMult          float64
	ExpectedRemainingTurns int
}

func (c Config) withDefaults() Config {
	if c.TargetProvider == "" {
		c.TargetProvider = model.ProviderAnthropic
	}
	if c.OffloadThresholdBytes <= 0 {
		c.OffloadThresholdBytes = 16 << 10
	}
	if c.WindowTokens <= 0 {
		c.WindowTokens = 32000
	}
	if c.HighWaterRatio <= 0 {
		c.HighWaterRatio = 0.75
	}
	if c.LowWaterRatio <= 0 {
		c.LowWaterRatio = 0.35
	}
	if c.HardCeilingRatio <= 0 {
		c.HardCeilingRatio = 0.90
	}
	if c.KeepRecentGroups <= 0 {
		c.KeepRecentGroups = 4
	}
	if c.CacheWriteMult <= 0 {
		c.CacheWriteMult = 1.25
	}
	if c.CacheReadMult <= 0 {
		c.CacheReadMult = 0.10
	}
	if c.ExpectedRemainingTurns <= 0 {
		c.ExpectedRemainingTurns = 8
	}
	return c
}

// CompileInput provides all inputs for a single turn's prompt projection.
type CompileInput struct {
	StaticPrefix     []model.Message
	Checkpoint       []model.Message
	TurnGroups       []session.TurnGroup
	VolatileTail     []model.Message
	ExistingManifest session.MaskManifest
}

// CompiledRequest is the pure projected prompt payload ready for a model.Provider.
type CompiledRequest struct {
	Messages       []model.Message
	Breakpoints    []int       // up to 4 cache_control message indices
	PrefixHashes   [4][32]byte // [0]=Static, [1]=+Checkpoint, [2]=+ActiveTail, [3]=Full
	Manifest       session.MaskManifest
	TierTokenCount [4]int
	TotalTokens    int
	OffloadedCount int
	OffloadedNow   bool
	MaskedCount    int
	CompactedNow   bool
}

// Compiler projects session history through 4 deterministic stages.
type Compiler struct {
	cfg   Config
	store session.ArtifactStore
	est   *TokenEstimator
}

// NewCompiler creates a Compiler backed by store and est.
func NewCompiler(cfg Config, store session.ArtifactStore, est *TokenEstimator) *Compiler {
	if store == nil {
		store = session.NewMemArtifactStore()
	}
	if est == nil {
		est = NewTokenEstimator()
	}
	return &Compiler{
		cfg:   cfg.withDefaults(),
		store: store,
		est:   est,
	}
}

// BreakEvenTurns computes the minimum cached turns required to amortize
// rewriting an invalidated suffix of size suffixAfter compacted from suffixBefore.
func BreakEvenTurns(w, r float64, suffixBefore, suffixAfter int) float64 {
	delta := suffixBefore - suffixAfter
	if delta <= 0 || r <= 0 || w <= r {
		return math.Inf(1)
	}
	if suffixAfter <= 0 {
		return 0
	}
	return ((w - r) * float64(suffixAfter)) / (r * float64(delta))
}

// CompileBranch projects branch from tree and persists any newly triggered
// MaskManifest back into tree so future restarts stay byte-identical.
func (c *Compiler) CompileBranch(
	ctx context.Context,
	tree *session.Tree,
	branch string,
	staticPrefix []model.Message,
	volatileTail []model.Message,
) (*CompiledRequest, error) {
	if tree == nil {
		return nil, errors.New("prompt: nil session tree")
	}
	var ckpt []model.Message
	if summary := tree.Checkpoint(branch); summary != "" {
		ckpt = []model.Message{{
			Role:  model.RoleUser,
			Parts: []model.Part{{Kind: model.PartText, Text: "[session checkpoint] " + summary}},
		}}
	}
	res, err := c.Compile(ctx, CompileInput{
		StaticPrefix:     staticPrefix,
		Checkpoint:       ckpt,
		TurnGroups:       tree.Groups(branch),
		VolatileTail:     volatileTail,
		ExistingManifest: tree.Manifest(branch),
	})
	if err != nil {
		return nil, err
	}
	if res.CompactedNow || res.OffloadedNow {
		if err := tree.CommitManifest(ctx, branch, res.Manifest); err != nil {
			return nil, err
		}
	}
	return res, nil
}

// Compile executes the 4-stage deterministic projection:
//
//  1. Atomic TurnGroup validation and foreign ThinkingPart stripping.
//  2. Ingest-time artifact offloading (when the policy enables it).
//  3. Re-application of the persisted MaskManifest and watermark/sliding
//     compaction.
//  4. Tier layout, SHA-256 PrefixHashes, and breakpoint placement.
func (c *Compiler) Compile(ctx context.Context, in CompileInput) (*CompiledRequest, error) {
	groups := make([]session.TurnGroup, len(in.TurnGroups))
	for i, g := range in.TurnGroups {
		projected, err := projectGroup(g, c.cfg.TargetProvider, c.cfg.TargetModel)
		if err != nil {
			return nil, fmt.Errorf("group %s: %w", g.ID, err)
		}
		groups[i] = projected
	}
	staticMsgs := cloneMessages(in.StaticPrefix)
	checkpointMsgs := cloneMessages(in.Checkpoint)
	volatileMsgs := cloneMessages(in.VolatileTail)

	manifest := in.ExistingManifest.Clone()

	// Apply persisted mask tombstones and cached offload stubs BEFORE Stage 2
	// so previously processed oversized tool outputs never re-hash or re-write.
	maskedCount := 0
	offloaded := 0
	for gi := range groups {
		for mi := range groups[gi].Messages {
			for pi := range groups[gi].Messages[mi].Parts {
				p := &groups[gi].Messages[mi].Parts[pi]
				if entry, ok := manifest.Lookup(groups[gi].ID, mi, pi); ok {
					p.ArtifactID = entry.ArtifactID
					p.Text = entry.Tombstone
					maskedCount++
					continue
				}
				if off, ok := manifest.LookupOffload(groups[gi].ID, mi, pi); ok {
					p.ArtifactID = off.ArtifactID
					p.Text = off.Tombstone
					offloaded++
				}
			}
		}
	}

	offloadedNow := false
	if c.cfg.Policy == PolicyIngestOffloadWatermarkMasking {
		for gi := range groups {
			for mi := range groups[gi].Messages {
				for pi := range groups[gi].Messages[mi].Parts {
					p := &groups[gi].Messages[mi].Parts[pi]
					if p.Kind != model.PartToolResult || p.ArtifactID != "" {
						continue
					}
					if len(p.Text) > c.cfg.OffloadThresholdBytes {
						raw := []byte(p.Text)
						meta, err := c.store.Put(ctx, raw)
						if err != nil {
							return nil, err
						}
						stub := FormatOffloadStub(meta, raw, 4, 4)
						p.ArtifactID = meta.ID
						p.Text = stub
						manifest.Offloads = append(manifest.Offloads, session.MaskEntry{
							GroupID:    groups[gi].ID,
							MsgIndex:   mi,
							PartIndex:  pi,
							ArtifactID: meta.ID,
							Tombstone:  stub,
						})
						offloaded++
						offloadedNow = true
					}
				}
			}
		}
	}
	manifest.OffloadedCount = offloaded

	staticTok := c.est.EstimateMessages(staticMsgs)
	ckptTok := c.est.EstimateMessages(checkpointMsgs)
	volatileTok := c.est.EstimateMessages(volatileMsgs)
	groupTok := make([]int, len(groups))
	tailTok := 0
	for i, g := range groups {
		groupTok[i] = c.est.EstimateMessages(g.Messages)
		tailTok += groupTok[i]
	}

	totalTok := staticTok + ckptTok + tailTok + volatileTok
	highWater := int(float64(c.cfg.WindowTokens) * c.cfg.HighWaterRatio)
	lowWater := int(float64(c.cfg.WindowTokens) * c.cfg.LowWaterRatio)
	hardCeiling := int(float64(c.cfg.WindowTokens) * c.cfg.HardCeilingRatio)

	compactedNow := false
	switch c.cfg.Policy {
	case PolicyNaiveSlidingWindow:
		for len(groups) > c.cfg.KeepRecentGroups && totalTok > lowWater {
			totalTok -= groupTok[0]
			tailTok -= groupTok[0]
			groups = groups[1:]
			groupTok = groupTok[1:]
			compactedNow = true
		}

	case PolicyWatermarkMasking, PolicyIngestOffloadWatermarkMasking:
		if totalTok >= highWater && len(groups) > c.cfg.KeepRecentGroups {
			cutoff := len(groups) - c.cfg.KeepRecentGroups
			var candidates []session.MaskEntry
			saved := 0
			for gi := range cutoff {
				for mi := range groups[gi].Messages {
					for pi := range groups[gi].Messages[mi].Parts {
						p := &groups[gi].Messages[mi].Parts[pi]
						if p.Kind != model.PartToolResult || p.Protected {
							continue
						}
						if _, already := manifest.Lookup(groups[gi].ID, mi, pi); already {
							continue
						}
						raw := []byte(p.Text)
						artID := p.ArtifactID
						if artID == "" {
							meta, err := c.store.Put(ctx, raw)
							if err != nil {
								return nil, err
							}
							artID = meta.ID
						}
						tombstone := fmt.Sprintf("[observation masked: %s (%d bytes); use artifact_slice or artifact_grep]", artID, len(raw))
						delta := c.est.EstimateText(p.Text) - c.est.EstimateText(tombstone)
						if delta <= 0 {
							continue
						}
						candidates = append(candidates, session.MaskEntry{
							GroupID:    groups[gi].ID,
							MsgIndex:   mi,
							PartIndex:  pi,
							ArtifactID: artID,
							Tombstone:  tombstone,
						})
						saved += delta
						if totalTok-saved <= lowWater {
							break
						}
					}
					if totalTok-saved <= lowWater {
						break
					}
				}
				if totalTok-saved <= lowWater {
					break
				}
			}

			if len(candidates) > 0 {
				suffixBefore := ckptTok + tailTok
				suffixAfter := max(0, suffixBefore-saved)
				k := BreakEvenTurns(c.cfg.CacheWriteMult, c.cfg.CacheReadMult, suffixBefore, suffixAfter)
				if totalTok >= hardCeiling || k <= float64(c.cfg.ExpectedRemainingTurns) {
					manifest.Epoch++
					manifest.MaskedUpToID = groups[cutoff-1].ID
					manifest.Entries = append(manifest.Entries, candidates...)
					for _, e := range candidates {
						for gi := range cutoff {
							if groups[gi].ID == e.GroupID {
								p := &groups[gi].Messages[e.MsgIndex].Parts[e.PartIndex]
								p.ArtifactID = e.ArtifactID
								p.Text = e.Tombstone
								maskedCount++
							}
						}
					}
					tailTok = 0
					for _, g := range groups {
						tailTok += c.est.EstimateMessages(g.Messages)
					}
					totalTok = staticTok + ckptTok + tailTok + volatileTok
					compactedNow = true
				}
			}
		}
	}

	outMsgs := make([]model.Message, 0, len(staticMsgs)+len(checkpointMsgs)+len(groups)*2+len(volatileMsgs))
	outMsgs = append(outMsgs, staticMsgs...)
	bounds := [4]int{len(outMsgs), 0, 0, 0}

	outMsgs = append(outMsgs, checkpointMsgs...)
	bounds[1] = len(outMsgs)

	for _, g := range groups {
		outMsgs = append(outMsgs, g.Messages...)
	}
	bounds[2] = len(outMsgs)

	outMsgs = append(outMsgs, volatileMsgs...)
	bounds[3] = len(outMsgs)

	hashes := computeTierPrefixHashes(outMsgs, bounds)
	bps := placeBreakpoints(bounds, manifest, groups)

	return &CompiledRequest{
		Messages:       outMsgs,
		Breakpoints:    bps,
		PrefixHashes:   hashes,
		Manifest:       manifest,
		TierTokenCount: [4]int{staticTok, ckptTok, tailTok, volatileTok},
		TotalTokens:    totalTok,
		OffloadedCount: offloaded,
		OffloadedNow:   offloadedNow,
		MaskedCount:    maskedCount,
		CompactedNow:   compactedNow,
	}, nil
}

func projectGroup(g session.TurnGroup, targetProv model.ProviderID, targetModel string) (session.TurnGroup, error) {
	openToolCalls := make(map[string]bool)
	var msgs []model.Message

	for _, m := range g.Messages {
		var parts []model.Part
		for _, p := range m.Parts {
			switch p.Kind {
			case model.PartThinking:
				if p.Thinking == nil {
					continue
				}
				if p.Thinking.Provider != targetProv || (targetModel != "" && p.Thinking.Model != targetModel) {
					continue
				}
				tp := *p.Thinking
				p.Thinking = &tp
				parts = append(parts, p)
			case model.PartToolUse:
				if p.ToolCallID == "" {
					return session.TurnGroup{}, ErrOrphanedToolCall
				}
				openToolCalls[p.ToolCallID] = true
				parts = append(parts, p)
			case model.PartToolResult:
				if p.ToolCallID == "" || !openToolCalls[p.ToolCallID] {
					return session.TurnGroup{}, ErrOrphanedToolCall
				}
				delete(openToolCalls, p.ToolCallID)
				parts = append(parts, p)
			default:
				parts = append(parts, p)
			}
		}
		if len(parts) > 0 {
			msgs = append(msgs, model.Message{Role: m.Role, Parts: parts})
		}
	}
	if len(openToolCalls) > 0 {
		return session.TurnGroup{}, ErrOrphanedToolCall
	}
	return session.TurnGroup{ID: g.ID, Messages: msgs}, nil
}

func cloneMessages(in []model.Message) []model.Message {
	if len(in) == 0 {
		return nil
	}
	out := make([]model.Message, len(in))
	for i, m := range in {
		parts := make([]model.Part, len(m.Parts))
		for pi, p := range m.Parts {
			if p.Thinking != nil {
				tp := *p.Thinking
				p.Thinking = &tp
			}
			parts[pi] = p
		}
		out[i] = model.Message{Role: m.Role, Parts: parts}
	}
	return out
}

func computeTierPrefixHashes(msgs []model.Message, bounds [4]int) [4][32]byte {
	var hashes [4][32]byte
	h := sha256.New()
	var buf bytes.Buffer
	prev := 0
	for tier := range 4 {
		end := bounds[tier]
		for i := prev; i < end; i++ {
			buf.Reset()
			buf.Write(hashableMessageJSON(msgs[i]))
			buf.WriteByte('\n')
			h.Write(buf.Bytes())
		}
		copy(hashes[tier][:], h.Sum(nil))
		prev = end
	}
	return hashes
}

// hashableMessageJSON returns a deterministic JSON encoding of m for prefix
// hashing. json.Marshal rejects invalid json.RawMessage values, which occur
// when a model emits truncated or malformed tool arguments; in that case each
// invalid ToolInput is re-encoded as a JSON string so the message still
// contributes its full content to the hash instead of silently hashing as empty.
func hashableMessageJSON(m model.Message) []byte {
	if raw, err := json.Marshal(m); err == nil {
		return raw
	}
	c := model.Message{Role: m.Role, Parts: make([]model.Part, len(m.Parts))}
	copy(c.Parts, m.Parts)
	for i := range c.Parts {
		in := c.Parts[i].ToolInput
		if len(in) > 0 && !json.Valid(in) {
			quoted, _ := json.Marshal(string(in))
			c.Parts[i].ToolInput = quoted
		}
	}
	raw, _ := json.Marshal(c) // all RawMessage fields are now valid JSON
	return raw
}

func placeBreakpoints(bounds [4]int, manifest session.MaskManifest, groups []session.TurnGroup) []int {
	var bps []int
	add := func(idx int) {
		if idx < 0 || len(bps) >= 4 {
			return
		}
		if len(bps) > 0 && bps[len(bps)-1] == idx {
			return
		}
		bps = append(bps, idx)
	}
	if bounds[0] > 0 {
		add(bounds[0] - 1)
	}
	if bounds[1] > bounds[0] {
		add(bounds[1] - 1)
	} else if manifest.MaskedUpToID != "" {
		msgIdx := bounds[1]
		for _, g := range groups {
			msgIdx += len(g.Messages)
			if g.ID == manifest.MaskedUpToID {
				add(msgIdx - 1)
				break
			}
		}
	}
	if bounds[2] > bounds[1] {
		add(bounds[2] - 1)
	}
	return bps
}
