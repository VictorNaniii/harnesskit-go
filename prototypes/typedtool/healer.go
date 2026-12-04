package typedtool

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"unicode"
)

// HealMode controls whether truncated JSON may be repaired.
type HealMode uint8

const (
	HealReadOnly HealMode = iota
	HealMutating
)

// HealAction identifies a single deterministic repair applied to raw JSON args.
type HealAction string

const (
	HealStripFence        HealAction = "strip_markdown_fence"
	HealStripTrailingComm HealAction = "strip_trailing_comma"
	HealSanitizeUnicode   HealAction = "sanitize_unicode_space"
)

// ErrTruncatedMutatingJSON indicates truncated JSON arrived for a mutating or
// barrier tool. Auto-closing is refused to prevent silent partial writes.
var ErrTruncatedMutatingJSON = errors.New("typedtool: truncated JSON refused for mutating tool")

// ErrInvalidArgs indicates JSON arguments remain syntactically invalid after
// lossless normalization.
var ErrInvalidArgs = errors.New("typedtool: invalid JSON arguments")

// HealArgs performs lossless, non-destructive normalization on raw tool arguments.
// It NEVER auto-closes truncated JSON for HealMutating tools.
func HealArgs(raw []byte, mode HealMode) ([]byte, []HealAction, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []byte("{}"), nil, nil
	}
	if json.Valid(trimmed) {
		return trimmed, nil, nil
	}

	var actions []HealAction
	cur := trimmed

	if unfenced, ok := stripMarkdownFence(cur); ok {
		cur = unfenced
		actions = append(actions, HealStripFence)
		if json.Valid(cur) {
			return cur, actions, nil
		}
	}

	if cleaned, ok := sanitizeUnicodeSpace(cur); ok {
		cur = cleaned
		actions = append(actions, HealSanitizeUnicode)
		if json.Valid(cur) {
			return cur, actions, nil
		}
	}

	if noComma, ok := stripTrailingCommas(cur); ok {
		cur = noComma
		actions = append(actions, HealStripTrailingComm)
		if json.Valid(cur) {
			return cur, actions, nil
		}
	}

	if looksTruncated(cur) && mode == HealMutating {
		return nil, actions, ErrTruncatedMutatingJSON
	}
	return nil, actions, ErrInvalidArgs
}

func stripMarkdownFence(b []byte) ([]byte, bool) {
	if !bytes.HasPrefix(b, []byte("```")) {
		return b, false
	}
	nl := bytes.IndexByte(b, '\n')
	if nl < 0 {
		return b, false
	}
	rest := bytes.TrimSpace(b[nl+1:])
	if idx := bytes.LastIndex(rest, []byte("```")); idx >= 0 {
		rest = bytes.TrimSpace(rest[:idx])
		return rest, true
	}
	return rest, true
}

func sanitizeUnicodeSpace(b []byte) ([]byte, bool) {
	s := string(b)
	changed := false
	var out strings.Builder
	out.Grow(len(s))
	inString := false
	escaped := false

	for _, r := range s {
		if inString {
			out.WriteRune(r)
			if escaped {
				escaped = false
			} else if r == '\\' {
				escaped = true
			} else if r == '"' {
				inString = false
			}
			continue
		}
		if r == '"' {
			inString = true
			out.WriteRune(r)
			continue
		}
		switch r {
		case '\u200B', '\u200C', '\u200D', '\u2060', '\uFEFF':
			changed = true
		case '\u00A0', '\u2007', '\u202F', '\u2028', '\u2029', '\u3000':
			out.WriteByte(' ')
			changed = true
		default:
			if r > 127 && unicode.IsSpace(r) {
				out.WriteByte(' ')
				changed = true
			} else {
				out.WriteRune(r)
			}
		}
	}
	if !changed {
		return b, false
	}
	return []byte(out.String()), true
}

func stripTrailingCommas(b []byte) ([]byte, bool) {
	out := make([]byte, 0, len(b))
	changed := false
	inString := false
	escaped := false

	for i := 0; i < len(b); i++ {
		c := b[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(b) && (b[j] == ' ' || b[j] == '\t' || b[j] == '\n' || b[j] == '\r') {
				j++
			}
			if j < len(b) && (b[j] == '}' || b[j] == ']') {
				changed = true
				continue
			}
		}
		out = append(out, c)
	}
	return out, changed
}

func looksTruncated(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	depth := 0
	inString := false
	escaped := false
	for _, c := range b {
		if inString {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		}
	}
	return inString || depth > 0
}
