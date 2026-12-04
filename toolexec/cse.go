package toolexec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"sync"

	"github.com/VictorNaniii/harnesskit-go/tool"
)

// CachePolicy configures opt-in Common Subexpression Elimination for pure reads.
type CachePolicy uint8

const (
	CacheNever CachePolicy = iota // Default: never cache tool outputs
	CacheIntraBatch
	CacheValidated
)

// FreshnessFn returns an opaque resource version token (e.g. stat mtime/size
// or HTTP ETag) used to validate cross-turn cached read entries.
type FreshnessFn func(context.Context) (string, error)

type cacheEntry struct {
	result         Result
	readKeys       []string
	freshnessToken string
	epochAtStore   uint64
}

// EpochCache provides scoped, epoch-invalidated, freshness-checked read
// deduplication safe for concurrent multi-agent sharing.
type EpochCache struct {
	mu          sync.RWMutex
	globalEpoch uint64
	entries     map[[32]byte]cacheEntry
}

// NewEpochCache creates an empty EpochCache initialized at epoch 1.
func NewEpochCache() *EpochCache {
	return &EpochCache{
		globalEpoch: 1,
		entries:     make(map[[32]byte]cacheEntry),
	}
}

// Epoch returns the current global state epoch.
func (c *EpochCache) Epoch() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.globalEpoch
}

// NewHumanTurn bumps the global epoch and clears cached entries so external
// user edits between turns never produce silent stale reads.
func (c *EpochCache) NewHumanTurn() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.globalEpoch++
	clear(c.entries)
}

// InvalidateWrites removes cached reads whose keys overlap writeKeys and bumps
// the global state epoch.
func (c *EpochCache) InvalidateWrites(writeKeys []string) {
	if len(writeKeys) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.globalEpoch++
	for _, wk := range writeKeys {
		if wk == "*" {
			clear(c.entries)
			return
		}
	}
	for k, e := range c.entries {
		if anyKeyOverlap(e.readKeys, writeKeys) {
			delete(c.entries, k)
		}
	}
}

// Lookup returns a cached result only when scopeID, canonical args, and any
// required FreshnessFn check all match.
func (c *EpochCache) Lookup(
	ctx context.Context,
	scopeID, toolName string,
	rawArgs json.RawMessage,
	policy CachePolicy,
	freshFn FreshnessFn,
) (Result, bool) {
	if policy == CacheNever {
		return Result{}, false
	}
	if policy == CacheValidated && freshFn == nil {
		return Result{}, false
	}

	key := computeCacheKey(scopeID, toolName, rawArgs)
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return Result{}, false
	}

	if policy == CacheValidated {
		tok, err := freshFn(ctx)
		if err != nil || tok != entry.freshnessToken {
			c.mu.Lock()
			delete(c.entries, key)
			c.mu.Unlock()
			return Result{}, false
		}
	}

	out := entry.result
	out.FromCache = true
	return out, true
}

// Store records a successful pure-read result keyed by scopeID and canonical args.
func (c *EpochCache) Store(
	ctx context.Context,
	scopeID, toolName string,
	rawArgs json.RawMessage,
	readKeys []string,
	policy CachePolicy,
	freshFn FreshnessFn,
	res Result,
) {
	if policy == CacheNever || res.Result.IsError || res.Err != nil {
		return
	}
	var token string
	if policy == CacheValidated {
		if freshFn == nil {
			return
		}
		var err error
		token, err = freshFn(ctx)
		if err != nil {
			return
		}
	}
	key := computeCacheKey(scopeID, toolName, rawArgs)
	rkCopy := append([]string(nil), readKeys...)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = cacheEntry{
		result:         res,
		readKeys:       rkCopy,
		freshnessToken: token,
		epochAtStore:   c.globalEpoch,
	}
}

func computeCacheKey(scopeID, toolName string, rawArgs json.RawMessage) [32]byte {
	canon, err := tool.CanonicalJSON(rawArgs)
	if err != nil {
		canon = bytes.TrimSpace(rawArgs)
	}
	h := sha256.New()
	var lenBuf [8]byte
	writePart := func(b []byte) {
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(b)))
		h.Write(lenBuf[:])
		h.Write(b)
	}
	writePart([]byte(scopeID))
	writePart([]byte(toolName))
	writePart(canon)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}
