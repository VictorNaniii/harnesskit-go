package session

// StateKey provides compile-time type-safe access to branch-local transient state
// on a Tree without unchecked string-key casts.
type StateKey[T any] struct {
	name string
}

// NewStateKey constructs a typed StateKey identified by name.
func NewStateKey[T any](name string) StateKey[T] {
	return StateKey[T]{name: name}
}

// GetState retrieves the typed value associated with key on branch.
func GetState[T any](t *Tree, branch string, key StateKey[T]) (T, bool) {
	var zero T
	if t == nil {
		return zero, false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	bm, ok := t.state[branch]
	if !ok {
		return zero, false
	}
	raw, ok := bm[key.name]
	if !ok {
		return zero, false
	}
	v, ok := raw.(T)
	if !ok {
		return zero, false
	}
	return v, true
}

// SetState stores val under key scoped strictly to branch.
func SetState[T any](t *Tree, branch string, key StateKey[T], val T) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	bm, ok := t.state[branch]
	if !ok {
		bm = make(map[string]any)
		t.state[branch] = bm
	}
	bm[key.name] = val
}
