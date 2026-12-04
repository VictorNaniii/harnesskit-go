package prompt

import (
	"sync"
	"unicode/utf8"

	"github.com/VictorNaniii/harnesskit-go/model"
)

// TokenEstimator provides a calibrated zero-dependency token estimate across
// ASCII prose, syntax-dense code/JSON, and non-ASCII runes, refined via EWMA
// against provider-reported InputTokens.
type TokenEstimator struct {
	mu    sync.RWMutex
	scale float64
}

// NewTokenEstimator constructs a TokenEstimator initialized at scale 1.0.
func NewTokenEstimator() *TokenEstimator {
	return &TokenEstimator{scale: 1.0}
}

// ObserveUsage updates the EWMA calibration multiplier from real provider usage,
// clamped to [0.5, 2.0] to prevent single-turn anomalies from skewing estimates.
func (e *TokenEstimator) ObserveUsage(estimatedTokens, actualInputTokens int) {
	if e == nil || estimatedTokens <= 0 || actualInputTokens <= 0 {
		return
	}
	ratio := max(0.5, min(2.0, float64(actualInputTokens)/float64(estimatedTokens)))

	e.mu.Lock()
	defer e.mu.Unlock()
	e.scale = max(0.5, min(2.0, 0.7*e.scale+0.3*ratio))
}

// Scale returns the active EWMA calibration multiplier.
func (e *TokenEstimator) Scale() float64 {
	if e == nil {
		return 1.0
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.scale
}

// EstimateText estimates tokens for s using character-class weights.
func (e *TokenEstimator) EstimateText(s string) int {
	if s == "" {
		return 0
	}
	var units float64
	for i := 0; i < len(s); {
		b := s[i]
		if b < 0x80 {
			switch b {
			case '{', '}', '[', ']', ':', ',', '"', '\\', '=', ';', '(', ')', '<', '>':
				units += 0.42
			case '\n', '\t':
				units += 0.35
			default:
				units += 0.25
			}
			i++
			continue
		}
		_, width := utf8.DecodeRuneInString(s[i:])
		if width <= 0 {
			width = 1
		}
		units += 1.25
		i += width
	}
	n := int(units*e.Scale() + 0.999999)
	if n < 1 {
		return 1
	}
	return n
}

// EstimatePart estimates tokens for a single model.Part.
func (e *TokenEstimator) EstimatePart(p model.Part) int {
	tokens := 4
	tokens += e.EstimateText(p.Text)
	if p.Thinking != nil {
		tokens += e.EstimateText(p.Thinking.Text)
	}
	if len(p.ToolInput) > 0 {
		tokens += e.EstimateText(string(p.ToolInput))
	}
	if p.ToolName != "" {
		tokens += e.EstimateText(p.ToolName)
	}
	return tokens
}

// EstimateMessages sums token estimates across msgs.
func (e *TokenEstimator) EstimateMessages(msgs []model.Message) int {
	total := 0
	for _, m := range msgs {
		total += 4
		for _, p := range m.Parts {
			total += e.EstimatePart(p)
		}
	}
	return total
}
