package gateway

import (
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"sync"
	"time"
)

// SessionCacheTracker tracks warm provider prompt caches per (agent, session)
// so naive per-turn tier switching never destroys 90% cached-input discounts.
type SessionCacheTracker interface {
	Lookup(cacheKey string, prefixHash [32]byte, pool []ModelConfig, estInputToks int, cheapCandidate ModelConfig, marginUSD float64) (modelID string, savedUSD float64, ok bool)
	Record(cacheKey string, prefixHash [32]byte, modelID string, cachedToks int, ttl time.Duration)
	Evict(cacheKey string)
}

type cacheEntry struct {
	key        string
	prefixHash [32]byte
	modelID    string
	cachedToks int
	expiresAt  time.Time
}

// MemoryCacheTracker is a bounded LRU+TTL in-memory SessionCacheTracker.
type MemoryCacheTracker struct {
	mu      sync.Mutex
	maxSize int
	entries map[string]*list.Element
	order   *list.List
	nowFunc func() time.Time
}

func NewMemoryCacheTracker(maxSize int) *MemoryCacheTracker {
	if maxSize <= 0 {
		maxSize = 4096
	}
	return &MemoryCacheTracker{
		maxSize: maxSize,
		entries: make(map[string]*list.Element, maxSize),
		order:   list.New(),
		nowFunc: time.Now,
	}
}

// BuildSessionCacheKey isolates warm pins by tenant/agent, subject, session, and taint state.
func BuildSessionCacheKey(p *Principal) string {
	if p == nil || p.SessionID == "" {
		return ""
	}
	return p.AgentID + "\x00" + p.Subject + "\x00" + p.SessionID + "\x00" + p.Taint.String()
}

func (t *MemoryCacheTracker) Lookup(cacheKey string, prefixHash [32]byte, pool []ModelConfig, estInputToks int, cheapCandidate ModelConfig, marginUSD float64) (string, float64, bool) {
	if cacheKey == "" || prefixHash == ([32]byte{}) {
		return "", 0, false
	}

	t.mu.Lock()
	elem, exists := t.entries[cacheKey]
	if !exists {
		t.mu.Unlock()
		return "", 0, false
	}
	entry := elem.Value.(*cacheEntry)
	if t.nowFunc().After(entry.expiresAt) {
		t.order.Remove(elem)
		delete(t.entries, cacheKey)
		t.mu.Unlock()
		return "", 0, false
	}
	if entry.prefixHash != prefixHash {
		t.mu.Unlock()
		return "", 0, false
	}
	warmID := entry.modelID
	cachedToks := entry.cachedToks
	t.order.MoveToFront(elem)

	var warmModel *ModelConfig
	for i := range pool {
		if pool[i].ID == warmID {
			warmModel = &pool[i]
			break
		}
	}
	// Conditional eviction under lock: warm model left allowed security/taint pool.
	if warmModel == nil {
		t.order.Remove(elem)
		delete(t.entries, cacheKey)
		t.mu.Unlock()
		return "", 0, false
	}
	t.mu.Unlock()

	if cachedToks <= 0 || cachedToks > estInputToks {
		cachedToks = estInputToks
	}
	uncachedToks := estInputToks - cachedToks
	coldCheap := cheapCandidate.EstimateInputCost(estInputToks, false)
	warmCost := warmModel.EstimateInputCost(cachedToks, true) + warmModel.EstimateInputCost(uncachedToks, false)
	if coldCheap >= warmCost-marginUSD {
		saved := warmModel.EstimateInputCost(estInputToks, false) - warmCost
		if saved < 0 {
			saved = 0
		}
		return warmModel.ID, saved, true
	}
	return "", 0, false
}

func (t *MemoryCacheTracker) Record(cacheKey string, prefixHash [32]byte, modelID string, cachedToks int, ttl time.Duration) {
	if cacheKey == "" || modelID == "" || prefixHash == ([32]byte{}) {
		return
	}
	if ttl <= 0 {
		ttl = DefaultCacheTTLSeconds * time.Second
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if elem, exists := t.entries[cacheKey]; exists {
		e := elem.Value.(*cacheEntry)
		e.prefixHash = prefixHash
		e.modelID = modelID
		e.cachedToks = cachedToks
		e.expiresAt = t.nowFunc().Add(ttl)
		t.order.MoveToFront(elem)
		return
	}

	if t.order.Len() >= t.maxSize {
		oldest := t.order.Back()
		if oldest != nil {
			e := oldest.Value.(*cacheEntry)
			t.order.Remove(oldest)
			delete(t.entries, e.key)
		}
	}

	e := &cacheEntry{
		key:        cacheKey,
		prefixHash: prefixHash,
		modelID:    modelID,
		cachedToks: cachedToks,
		expiresAt:  t.nowFunc().Add(ttl),
	}
	t.entries[cacheKey] = t.order.PushFront(e)
}

func (t *MemoryCacheTracker) Evict(cacheKey string) {
	if cacheKey == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if elem, exists := t.entries[cacheKey]; exists {
		t.order.Remove(elem)
		delete(t.entries, cacheKey)
	}
}

func writeLP(h interface{ Write([]byte) (int, error) }, data []byte) {
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(data)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write(data)
}

// ComputePrefixHash hashes tool definitions, response_format, and prior turns
// with length-prefixed framing. Returns zero hash for single-turn tool-less requests
// so unrelated single-turn requests never falsely collide.
func ComputePrefixHash(req ChatRequest) [32]byte {
	cutoff := len(req.Messages) - 1
	if cutoff <= 0 && len(req.Tools) == 0 {
		return [32]byte{}
	}
	h := sha256.New()
	if len(req.Tools) > 0 {
		if b, err := json.Marshal(req.Tools); err == nil {
			writeLP(h, []byte("tools"))
			writeLP(h, b)
		}
	}
	if len(req.ResponseFormat) > 0 {
		writeLP(h, []byte("response_format"))
		writeLP(h, req.ResponseFormat)
	}
	for i := 0; i < cutoff; i++ {
		m := req.Messages[i]
		writeLP(h, []byte(m.Role))
		writeLP(h, []byte(m.Name))
		writeLP(h, []byte(m.ToolCallID))
		writeLP(h, m.Content)
		if len(m.ToolCalls) > 0 {
			if b, err := json.Marshal(m.ToolCalls); err == nil {
				writeLP(h, b)
			}
		}
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}
