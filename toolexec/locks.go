package toolexec

import "strings"

// KeyConflicts reports whether two hierarchical resource keys overlap.
// "*" acts as a global barrier conflicting with every key. A trailing "/"
// marks a directory/prefix lock conflicting with all descendants.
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
