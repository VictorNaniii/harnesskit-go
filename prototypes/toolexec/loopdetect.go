package toolexec

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
)

// LoopDecision specifies the detector's policy response before or after a call.
type LoopDecision uint8

const (
	DecisionAllow LoopDecision = iota
	DecisionSoftNudge
	DecisionHardBreak
)

// LoopConfig controls repeat and oscillation thresholds.
type LoopConfig struct {
	MaxRepeats        int // consecutive identical calls before HardBreak (default 3; SoftNudge at MaxRepeats-1)
	OscillationWindow int // trailing calls checked for A-B-A-B cycles (default 6)
}

type callRecord struct {
	actionSig  [32]byte // (tool, canonicalArgs, stateEpoch)
	baseSig    [32]byte // (tool, canonicalArgs) ignoring epoch
	outcomeSig [32]byte // (output, isError)
}

// LoopDetector catches repeated stuck actions and A-B-A-B oscillation cycles
// while allowing legitimate edit -> test -> edit cycles via stateEpoch checks.
type LoopDetector struct {
	cfg     LoopConfig
	history []callRecord
}

// NewLoopDetector creates a LoopDetector with safe defaults.
func NewLoopDetector(cfg LoopConfig) *LoopDetector {
	if cfg.MaxRepeats <= 0 {
		cfg.MaxRepeats = 3
	}
	if cfg.OscillationWindow <= 0 {
		cfg.OscillationWindow = 6
	}
	return &LoopDetector{cfg: cfg}
}

// Check evaluates whether executing toolName with rawArgs at stateEpoch looks
// stuck before dispatching the call.
func (d *LoopDetector) Check(toolName string, rawArgs json.RawMessage, stateEpoch uint64, allowRepeat bool) LoopDecision {
	if allowRepeat {
		return DecisionAllow
	}
	aSig, _ := signatures(toolName, rawArgs, stateEpoch)
	sameEpochRepeats := 0
	for i := len(d.history) - 1; i >= 0; i-- {
		if d.history[i].actionSig == aSig {
			sameEpochRepeats++
		} else {
			break
		}
	}
	upcoming := sameEpochRepeats + 1
	if upcoming >= d.cfg.MaxRepeats {
		return DecisionHardBreak
	}
	if upcoming >= max(2, d.cfg.MaxRepeats-1) {
		return DecisionSoftNudge
	}
	return DecisionAllow
}

// RecordOutcome records an executed call's outcome and checks for A-B-A-B
// oscillation cycles across identical action+outcome pairs.
func (d *LoopDetector) RecordOutcome(toolName string, rawArgs json.RawMessage, stateEpoch uint64, output string, isError bool) LoopDecision {
	aSig, bSig := signatures(toolName, rawArgs, stateEpoch)
	oSig := outcomeSignature(output, isError)
	d.history = append(d.history, callRecord{
		actionSig:  aSig,
		baseSig:    bSig,
		outcomeSig: oSig,
	})

	// Detect alternating A -> B -> A -> B where both A and B repeat identical outcomes.
	if len(d.history) >= 4 {
		n := len(d.history)
		c4 := d.history[n-1]
		c3 := d.history[n-2]
		c2 := d.history[n-3]
		c1 := d.history[n-4]
		if c1.baseSig != c2.baseSig &&
			c1.baseSig == c3.baseSig && c1.outcomeSig == c3.outcomeSig &&
			c2.baseSig == c4.baseSig && c2.outcomeSig == c4.outcomeSig {
			return DecisionHardBreak
		}
	}
	return DecisionAllow
}

func signatures(toolName string, rawArgs json.RawMessage, epoch uint64) (action [32]byte, base [32]byte) {
	var canon []byte
	var v any
	if len(rawArgs) > 0 && json.Unmarshal(rawArgs, &v) == nil {
		if b, err := json.Marshal(v); err == nil {
			canon = b
		}
	} else {
		canon = bytes.TrimSpace(rawArgs)
	}

	hb := sha256.New()
	hb.Write([]byte(toolName))
	hb.Write([]byte{0})
	hb.Write(canon)
	copy(base[:], hb.Sum(nil))

	ha := sha256.New()
	ha.Write(base[:])
	var ebuf [8]byte
	binary.LittleEndian.PutUint64(ebuf[:], epoch)
	ha.Write(ebuf[:])
	copy(action[:], ha.Sum(nil))
	return action, base
}

func outcomeSignature(output string, isError bool) [32]byte {
	h := sha256.New()
	if isError {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	h.Write([]byte(output))
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}
