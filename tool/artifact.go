package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	defaultArtifactMaxBytes   = 16 << 10
	defaultArtifactMaxMatches = 50
	maxArtifactContextLines   = 5
)

// ArtifactReader reads stored artifact payloads by ID.
// session.ArtifactStore satisfies this interface cleanly without coupling tool
// to session.
type ArtifactReader interface {
	Get(ctx context.Context, id string) ([]byte, error)
}

// ArtifactSliceArgs configures a bounded 1-indexed line slice from an artifact.
type ArtifactSliceArgs struct {
	ArtifactID string `json:"artifact_id" schema:"desc=Artifact ID from offload stub"`
	StartLine  int    `json:"start_line,omitempty" schema:"desc=1-indexed first line to return;min=1"`
	EndLine    int    `json:"end_line,omitempty" schema:"desc=1-indexed inclusive last line to return;min=1"`
}

// ArtifactGrepArgs configures regular-expression line search inside an artifact.
type ArtifactGrepArgs struct {
	ArtifactID      string `json:"artifact_id" schema:"desc=Artifact ID from offload stub"`
	Pattern         string `json:"pattern" schema:"desc=Regular expression pattern to match"`
	CaseInsensitive bool   `json:"case_insensitive,omitempty" schema:"desc=Match case-insensitively"`
	ContextLines    int    `json:"context_lines,omitempty" schema:"desc=Surrounding context lines per match;min=0;max=5"`
}

// NewArtifactSliceTool constructs the read-only artifact_slice recovery tool.
func NewArtifactSliceTool(store ArtifactReader, maxBytes int) (*Entry, error) {
	if store == nil {
		return nil, errors.New("tool: nil artifact reader")
	}
	if maxBytes <= 0 {
		maxBytes = defaultArtifactMaxBytes
	}

	return New("artifact_slice", "Read a bounded 1-indexed line range from a stored artifact",
		func(ctx context.Context, in ArtifactSliceArgs) (string, error) {
			id := strings.TrimSpace(in.ArtifactID)
			if id == "" {
				return "", errors.New("artifact_id is required")
			}
			raw, err := store.Get(ctx, id)
			if err != nil {
				return "", err
			}
			lines := splitArtifactLines(raw)
			if len(lines) == 0 {
				return fmt.Sprintf("artifact %s is empty (0 lines)", id), nil
			}

			start := in.StartLine
			if start <= 0 {
				start = 1
			}
			end := in.EndLine
			if end <= 0 {
				end = start + 199
			}
			if end < start {
				return "", fmt.Errorf("end_line (%d) must be >= start_line (%d)", end, start)
			}
			if start > len(lines) {
				return fmt.Sprintf("artifact %s has %d lines; start_line %d is past end", id, len(lines), start), nil
			}
			end = min(end, len(lines))

			var buf strings.Builder
			header := fmt.Sprintf("artifact %s (lines %d-%d of %d):\n", id, start, end, len(lines))
			if maxBytes <= len(header) {
				return truncateUTF8Prefix(header, maxBytes), nil
			}
			buf.WriteString(header)

			var lineEnds []int
			truncated := false
			for ln := start; ln <= end; ln++ {
				entry := fmt.Sprintf("%d: %s\n", ln, lines[ln-1])
				if buf.Len()+len(entry) > maxBytes {
					truncated = true
					break
				}
				buf.WriteString(entry)
				lineEnds = append(lineEnds, buf.Len())
			}
			if !truncated {
				return strings.TrimRight(buf.String(), "\n"), nil
			}

			if len(lineEnds) == 0 {
				note := fmt.Sprintf("[truncated at max_bytes=%d; last_line=%d]", maxBytes, start)
				if len(header)+len(note) > maxBytes {
					if len(header)+len("[truncated]") <= maxBytes {
						return header + "[truncated]", nil
					}
					return strings.TrimRight(header, "\n"), nil
				}
				linePrefix := fmt.Sprintf("%d: %s", start, lines[start-1])
				avail := maxBytes - len(header) - len(note) - 1
				if avail > 0 {
					trimmed := truncateUTF8Prefix(linePrefix, avail)
					return header + trimmed + "\n" + note, nil
				}
				return header + note, nil
			}

			lastLine := start + len(lineEnds) - 1
			note := fmt.Sprintf("[truncated at max_bytes=%d; last_line=%d]", maxBytes, lastLine)
			for len(lineEnds) > 0 && lineEnds[len(lineEnds)-1]+len(note) > maxBytes {
				lineEnds = lineEnds[:len(lineEnds)-1]
				if len(lineEnds) > 0 {
					lastLine = start + len(lineEnds) - 1
					note = fmt.Sprintf("[truncated at max_bytes=%d; last_line=%d]", maxBytes, lastLine)
				}
			}
			if len(lineEnds) == 0 {
				note = fmt.Sprintf("[truncated at max_bytes=%d; last_line=%d]", maxBytes, start)
				if len(header)+len(note) <= maxBytes {
					return header + note, nil
				}
				return strings.TrimRight(header, "\n"), nil
			}
			return buf.String()[:lineEnds[len(lineEnds)-1]] + note, nil
		},
		WithEffects(EffectSpec{
			Kind:  EffectRead,
			Reads: artifactReadKeys,
		}),
		WithReplay(ReplaySafe),
	)
}

// NewArtifactGrepTool constructs the read-only artifact_grep recovery tool.
func NewArtifactGrepTool(store ArtifactReader, maxMatches int) (*Entry, error) {
	if store == nil {
		return nil, errors.New("tool: nil artifact reader")
	}
	if maxMatches <= 0 {
		maxMatches = defaultArtifactMaxMatches
	}

	return New("artifact_grep", "Search lines in a stored artifact by regular expression",
		func(ctx context.Context, in ArtifactGrepArgs) (string, error) {
			id := strings.TrimSpace(in.ArtifactID)
			if id == "" {
				return "", errors.New("artifact_id is required")
			}
			if in.Pattern == "" {
				return "", errors.New("pattern is required")
			}

			pat := in.Pattern
			if in.CaseInsensitive && !strings.HasPrefix(pat, "(?i)") {
				pat = "(?i)" + pat
			}
			re, err := regexp.Compile(pat)
			if err != nil {
				return "", fmt.Errorf("invalid regexp %q: %w", in.Pattern, err)
			}

			raw, err := store.Get(ctx, id)
			if err != nil {
				return "", err
			}
			lines := splitArtifactLines(raw)
			if len(lines) == 0 {
				return fmt.Sprintf("artifact %s: 0 matches (0 lines scanned)", id), nil
			}

			ctxLines := max(0, min(maxArtifactContextLines, in.ContextLines))
			matched := make([]int, 0, min(maxMatches, 16))
			matchSet := make(map[int]bool)
			capped := false
			for i, line := range lines {
				if re.MatchString(line) {
					if len(matched) >= maxMatches {
						capped = true
						break
					}
					matched = append(matched, i)
					matchSet[i] = true
				}
			}
			if len(matched) == 0 {
				return fmt.Sprintf("artifact %s: 0 matches for %q (%d lines scanned)", id, in.Pattern, len(lines)), nil
			}

			type lineWindow struct {
				lo int
				hi int
			}
			var windows []lineWindow
			for _, idx := range matched {
				lo := max(0, idx-ctxLines)
				hi := min(len(lines)-1, idx+ctxLines)
				if len(windows) > 0 && lo <= windows[len(windows)-1].hi+1 {
					windows[len(windows)-1].hi = max(windows[len(windows)-1].hi, hi)
				} else {
					windows = append(windows, lineWindow{lo: lo, hi: hi})
				}
			}

			var buf strings.Builder
			fmt.Fprintf(&buf, "artifact %s matches (%d", id, len(matched))
			if capped {
				fmt.Fprintf(&buf, "+ capped at %d", maxMatches)
			}
			fmt.Fprintf(&buf, "):\n")
			for wi, w := range windows {
				if wi > 0 {
					buf.WriteString("--\n")
				}
				for idx := w.lo; idx <= w.hi; idx++ {
					sep := "- "
					if matchSet[idx] {
						sep = ": "
					}
					fmt.Fprintf(&buf, "%d%s%s\n", idx+1, sep, lines[idx])
				}
			}
			if capped {
				fmt.Fprintf(&buf, "[truncated at max_matches=%d]", maxMatches)
			}
			return strings.TrimRight(buf.String(), "\n"), nil
		},
		WithEffects(EffectSpec{
			Kind:  EffectRead,
			Reads: artifactReadKeys,
		}),
		WithReplay(ReplaySafe),
	)
}

// RegisterArtifactTools registers artifact_slice and artifact_grep on reg.
func RegisterArtifactTools(reg *Registry, store ArtifactReader) error {
	if reg == nil {
		return errors.New("tool: nil registry")
	}
	sliceTool, err := NewArtifactSliceTool(store, 0)
	if err != nil {
		return err
	}
	grepTool, err := NewArtifactGrepTool(store, 0)
	if err != nil {
		return err
	}
	reg.Register(sliceTool)
	reg.Register(grepTool)
	return nil
}

func artifactReadKeys(raw json.RawMessage) []string {
	var idOnly struct {
		ArtifactID string `json:"artifact_id"`
	}
	if err := json.Unmarshal(raw, &idOnly); err == nil && strings.TrimSpace(idOnly.ArtifactID) != "" {
		return []string{"artifact:" + strings.TrimSpace(idOnly.ArtifactID)}
	}
	return []string{"artifact:*"}
}

func splitArtifactLines(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var lines []string
	for line := range bytes.Lines(raw) {
		lines = append(lines, strings.TrimRight(string(line), "\r\n"))
	}
	return lines
}

func truncateUTF8Prefix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && maxBytes-n < 4 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
