package prompt

import (
	"math"
	"sync"
	"unicode/utf8"
)

// TokenEstimator provides a calibrated zero-dependency token estimate that
// accounts for code/JSON punctuation density and non-ASCII/CJK text, refined
// via EWMA against real provider-reported InputTokens.
type TokenEstimator struct {
	mu    sync.RWMutex
	scale float64
}

// NewTokenEstimator constructs a TokenEstimator starting at scale 1.0.
func NewTokenEstimator() *TokenEstimator {
	return &TokenEstimator{scale: 1.0}
}

// ObserveUsage updates the EWMA calibration multiplier using real provider usage.
func (e *TokenEstimator) ObserveUsage(estimatedTokens, actualInputTokens int) {
	if e == nil || estimatedTokens <= 0 || actualInputTokens <= 0 {
		return
	}
	ratio := max(0.5, min(2.0, float64(actualInputTokens)/float64(estimatedTokens)))

	e.mu.Lock()
	defer e.mu.Unlock()
	e.scale = max(0.5, min(2.0, 0.7*e.scale+0.3*ratio))
}

// Scale returns the current EWMA calibration factor.
func (e *TokenEstimator) Scale() float64 {
	if e == nil {
		return 1.0
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.scale
}

// EstimateText estimates token count for s using script and syntax class weights.
func (e *TokenEstimator) EstimateText(s string) int {
	if s == "" {
		return 0
	}
	var proseUnits float64
	for i := 0; i < len(s); {
		b := s[i]
		if b < 0x80 {
			switch b {
			case '{', '}', '[', ']', ':', ',', '"', '\\', '=', ';', '(', ')', '<', '>':
				proseUnits += 0.42 // dense syntax punctuation splits into more BPE tokens
			case '\n', '\t':
				proseUnits += 0.35
			default:
				proseUnits += 0.25 // ~4 chars/token ASCII prose baseline
			}
			i++
			continue
		}
		_, width := utf8.DecodeRuneInString(s[i:])
		if width <= 0 {
			width = 1
		}
		proseUnits += 1.25 // non-ASCII / CJK / emoji frequently consume >= 1 token per rune
		i += width
	}
	tokens := int(math.Ceil(proseUnits * e.Scale()))
	if tokens < 1 {
		return 1
	}
	return tokens
}

// EstimatePart estimates token count for a Part including tool-call metadata.
func (e *TokenEstimator) EstimatePart(p Part) int {
	tokens := 4 // structural envelope overhead
	tokens += e.EstimateText(p.Text)
	if len(p.ToolInput) > 0 {
		tokens += e.EstimateText(string(p.ToolInput))
	}
	if p.ToolName != "" {
		tokens += e.EstimateText(p.ToolName)
	}
	return tokens
}

// EstimateMessages sums token estimates across a slice of Messages.
func (e *TokenEstimator) EstimateMessages(msgs []Message) int {
	total := 0
	for _, m := range msgs {
		total += 4
		for _, p := range m.Parts {
			total += e.EstimatePart(p)
		}
	}
	return total
}
