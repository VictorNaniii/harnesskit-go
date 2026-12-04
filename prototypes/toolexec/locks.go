package toolexec

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// CanonicalFileKey normalizes rawPath relative to workspaceRoot into a canonical
// hierarchical lock key ("fs:/abs/path" or "fs:/abs/dir/").
//
// Resolving the deepest existing ancestor via filepath.EvalSymlinks eliminates
// symlink aliasing (including /var -> /private/var on macOS) even when the leaf
// file does not exist yet.
func CanonicalFileKey(workspaceRoot, rawPath string) string {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "*"
	}
	hadTrailingSlash := strings.HasSuffix(p, "/") || strings.HasSuffix(p, string(filepath.Separator))

	if !filepath.IsAbs(p) && workspaceRoot != "" {
		p = filepath.Join(workspaceRoot, p)
	}
	abs, err := filepath.Abs(filepath.Clean(p))
	if err != nil {
		abs = filepath.Clean(p)
	}

	resolved := resolveDeepestSymlink(abs)
	slash := filepath.ToSlash(resolved)
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		slash = strings.ToLower(slash)
	}

	if info, err := os.Stat(resolved); (err == nil && info.IsDir()) || hadTrailingSlash {
		if !strings.HasSuffix(slash, "/") {
			slash += "/"
		}
	}
	return "fs:" + slash
}

func resolveDeepestSymlink(abs string) string {
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r
	}
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		base := filepath.Base(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, base)
		if r, err := filepath.EvalSymlinks(parent); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return r
		}
		cur = parent
	}
}

// KeyConflicts reports whether two hierarchical resource keys overlap.
// "*" acts as a global barrier conflicting with every key. Trailing "/" marks
// a directory prefix that conflicts with all descendants.
func KeyConflicts(a, b string) bool {
	if a == "*" || b == "*" || a == b {
		return true
	}
	if strings.HasSuffix(a, "/") && strings.HasPrefix(b, a) {
		return true
	}
	if strings.HasSuffix(b, "/") && strings.HasPrefix(a, b) {
		return true
	}
	// Handle directory key compared without trailing slash against descendant if needed:
	if !strings.HasSuffix(a, "/") && strings.HasPrefix(b, a+"/") {
		return true
	}
	if !strings.HasSuffix(b, "/") && strings.HasPrefix(a, b+"/") {
		return true
	}
	return false
}

// Conflicts reports whether two tool calls have any RAW, WAR, or WAW hazard.
func Conflicts(aReads, aWrites, bReads, bWrites []string) bool {
	if anyKeyOverlap(aWrites, bReads) { // RAW
		return true
	}
	if anyKeyOverlap(aReads, bWrites) { // WAR
		return true
	}
	if anyKeyOverlap(aWrites, bWrites) { // WAW
		return true
	}
	return false
}

func anyKeyOverlap(xs, ys []string) bool {
	for _, x := range xs {
		for _, y := range ys {
			if KeyConflicts(x, y) {
				return true
			}
		}
	}
	return false
}
