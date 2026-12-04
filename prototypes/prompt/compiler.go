package prompt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
)

// ErrOrphanedToolCall indicates a TurnGroup failed protocol pairing validation.
var ErrOrphanedToolCall = errors.New("prompt: turn group has unpaired tool_use or tool_result")

// CompactionPolicy selects the prompt management strategy.
type CompactionPolicy uint8

const (
	PolicyUnmanaged CompactionPolicy = iota
	PolicyNaiveSlidingWindow
	PolicyWatermarkMasking
	PolicyIngestOffloadWatermarkMasking
)

// String returns a human-readable policy name.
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
	TargetProvider         ProviderID
	TargetModel            string
	OffloadThresholdBytes  int     // default 16 KiB
	WindowTokens           int     // target context window
	HighWaterRatio         float64 // default 0.75
	LowWaterRatio          float64 // default 0.35
	HardCeilingRatio       float64 // default 0.90 (overrides break-even check)
	KeepRecentGroups       int     // default 4
	CacheWriteMult         float64 // default 1.25 (Anthropic 5m)
	CacheReadMult          float64 // default 0.10 (Anthropic 5m)
	ExpectedRemainingTurns int     // default 8
}

func (c Config) withDefaults() Config {
	if c.TargetProvider == "" {
		c.TargetProvider = ProviderAnthropic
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

// CompileInput supplies the session state for a single turn's prompt projection.
type CompileInput struct {
	StaticPrefix     []Message
	Checkpoint       []Message
	TurnGroups       []TurnGroup
	VolatileTail     []Message
	ExistingManifest MaskManifest
}

// CompiledRequest is the pure projected output ready for provider lowering.
type CompiledRequest struct {
	Messages       []Message
	Breakpoints    []int       // message indices (max 4) for Anthropic cache_control
	PrefixHashes   [4][32]byte // [0]=Static, [1]=+Checkpoint, [2]=+ActiveTail, [3]=Full
	Manifest       MaskManifest
	TierTokenCount [4]int
	TotalTokens    int
	OffloadedCount int
	MaskedCount    int
	CompactedNow   bool
}

// Compiler projects session TurnGroups through 4 deterministic stages.
type Compiler struct {
	cfg   Config
	store ArtifactStore
	est   *TokenEstimator
}

// NewCompiler creates a Compiler backed by store and est.
func NewCompiler(cfg Config, store ArtifactStore, est *TokenEstimator) *Compiler {
	if store == nil {
		store = NewMemArtifactStore()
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

// BreakEvenTurns returns the minimum subsequent cached turns needed to amortize
// rewriting an invalidated suffix of size suffixAfter (after compacting from
// suffixBefore) under write multiplier w and cache-read multiplier r:
//
//	K = ((w - r) * suffixAfter) / (r * (suffixBefore - suffixAfter))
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

// Compile runs the 4-stage deterministic projection:
// 1. Atomic TurnGroup validation + foreign ThinkingPart stripping
// 2. Ingest-time artifact offloading (when policy enables it)
// 3. Policy compaction (NaiveSlidingWindow or WatermarkMasking)
// 4. Canonical tier assembly + SHA-256 PrefixHashes + breakpoint placement.
func (c *Compiler) Compile(ctx context.Context, in CompileInput) (*CompiledRequest, error) {
	// Stage 1: Validate atomic TurnGroups and strip foreign thinking signatures.
	groups := make([]TurnGroup, len(in.TurnGroups))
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

	// Stage 2: Ingest-time content-addressed artifact offloading.
	offloaded := 0
	if c.cfg.Policy == PolicyIngestOffloadWatermarkMasking {
		for gi := range groups {
			for mi := range groups[gi].Messages {
				for pi := range groups[gi].Messages[mi].Parts {
					p := &groups[gi].Messages[mi].Parts[pi]
					if p.Kind != PartToolResult || p.ArtifactID != "" {
						continue
					}
					if len(p.Text) > c.cfg.OffloadThresholdBytes {
						raw := []byte(p.Text)
						meta, err := c.store.Put(ctx, raw)
						if err != nil {
							return nil, err
						}
						p.ArtifactID = meta.ID
						p.Text = FormatOffloadStub(meta, raw, 4, 4)
						offloaded++
					}
				}
			}
		}
	}

	// Stage 3: Apply persisted MaskManifest so restarts/replays remain cache-identical.
	manifest := MaskManifest{
		Epoch:          in.ExistingManifest.Epoch,
		MaskedUpToID:   in.ExistingManifest.MaskedUpToID,
		Entries:        append([]MaskEntry(nil), in.ExistingManifest.Entries...),
		OffloadedCount: offloaded,
	}
	maskedCount := 0
	for gi := range groups {
		for mi := range groups[gi].Messages {
			for pi := range groups[gi].Messages[mi].Parts {
				if entry, ok := manifest.lookup(groups[gi].ID, mi, pi); ok {
					p := &groups[gi].Messages[mi].Parts[pi]
					p.ArtifactID = entry.ArtifactID
					p.Text = entry.Tombstone
					maskedCount++
				}
			}
		}
	}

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
		// Rolling eviction drops oldest TurnGroup whenever budget exceeds lowWater.
		// Preserves atomic TurnGroups, yet shifts prefix byte alignment every step.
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
			// Estimate savings from masking unmasked tool results in groups[0:cutoff].
			var candidates []MaskEntry
			saved := 0
			for gi := range cutoff {
				for mi := range groups[gi].Messages {
					for pi := range groups[gi].Messages[mi].Parts {
						p := &groups[gi].Messages[mi].Parts[pi]
						if p.Kind != PartToolResult || p.Protected {
							continue
						}
						if _, already := manifest.lookup(groups[gi].ID, mi, pi); already {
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
						candidates = append(candidates, MaskEntry{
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

	// Stage 4: Assemble canonical tiers, compute SHA-256 PrefixHashes, and place
	// at most 4 cache breakpoints cleanly.
	outMsgs := make([]Message, 0, len(staticMsgs)+len(checkpointMsgs)+len(groups)*2+len(volatileMsgs))
	outMsgs = append(outMsgs, staticMsgs...)
	tierBounds := [4]int{len(outMsgs), 0, 0, 0}

	outMsgs = append(outMsgs, checkpointMsgs...)
	tierBounds[1] = len(outMsgs)

	for _, g := range groups {
		outMsgs = append(outMsgs, g.Messages...)
	}
	tierBounds[2] = len(outMsgs)

	outMsgs = append(outMsgs, volatileMsgs...)
	tierBounds[3] = len(outMsgs)

	hashes := computeTierPrefixHashes(outMsgs, tierBounds)
	bps := placeBreakpoints(tierBounds, manifest, groups)

	return &CompiledRequest{
		Messages:       outMsgs,
		Breakpoints:    bps,
		PrefixHashes:   hashes,
		Manifest:       manifest,
		TierTokenCount: [4]int{staticTok, ckptTok, tailTok, volatileTok},
		TotalTokens:    totalTok,
		OffloadedCount: offloaded,
		MaskedCount:    maskedCount,
		CompactedNow:   compactedNow,
	}, nil
}

func projectGroup(g TurnGroup, targetProv ProviderID, targetModel string) (TurnGroup, error) {
	openToolCalls := make(map[string]bool)
	var msgs []Message

	for _, m := range g.Messages {
		var parts []Part
		for _, p := range m.Parts {
			switch p.Kind {
			case PartThinking:
				// Only preserve opaque thinking signatures for the exact same provider & model.
				if p.ThinkingProvider != targetProv || (targetModel != "" && p.ThinkingModel != targetModel) {
					continue
				}
				parts = append(parts, p)
			case PartToolUse:
				if p.ToolCallID == "" {
					return TurnGroup{}, ErrOrphanedToolCall
				}
				openToolCalls[p.ToolCallID] = true
				parts = append(parts, p)
			case PartToolResult:
				if p.ToolCallID == "" || !openToolCalls[p.ToolCallID] {
					return TurnGroup{}, ErrOrphanedToolCall
				}
				delete(openToolCalls, p.ToolCallID)
				parts = append(parts, p)
			default:
				parts = append(parts, p)
			}
		}
		if len(parts) > 0 {
			msgs = append(msgs, Message{Role: m.Role, Parts: parts})
		}
	}
	if len(openToolCalls) > 0 {
		return TurnGroup{}, ErrOrphanedToolCall
	}
	return TurnGroup{ID: g.ID, Messages: msgs}, nil
}

func cloneMessages(in []Message) []Message {
	if len(in) == 0 {
		return nil
	}
	out := make([]Message, len(in))
	for i, m := range in {
		parts := make([]Part, len(m.Parts))
		copy(parts, m.Parts)
		out[i] = Message{Role: m.Role, Parts: parts}
	}
	return out
}

func computeTierPrefixHashes(msgs []Message, bounds [4]int) [4][32]byte {
	var hashes [4][32]byte
	h := sha256.New()
	var buf bytes.Buffer
	prev := 0
	for tier := range 4 {
		end := bounds[tier]
		for i := prev; i < end; i++ {
			buf.Reset()
			raw, _ := json.Marshal(msgs[i])
			buf.Write(raw)
			buf.WriteByte('\n')
			h.Write(buf.Bytes())
		}
		copy(hashes[tier][:], h.Sum(nil))
		prev = end
	}
	return hashes
}

func placeBreakpoints(bounds [4]int, manifest MaskManifest, groups []TurnGroup) []int {
	// Respect Anthropic's hard limit of 4 cache_control breakpoints.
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
		add(bounds[0] - 1) // Tier 0 end: StaticPrefix
	}
	if bounds[1] > bounds[0] {
		add(bounds[1] - 1) // Tier 1 end: Checkpoint
	} else if manifest.MaskedUpToID != "" {
		// Pin a breakpoint right at the end of the compacted masked region so future
		// append-only turns stay incremental without rewriting earlier masks.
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
		add(bounds[2] - 1) // Tier 2 end: ActiveTail
	}
	return bps
}
