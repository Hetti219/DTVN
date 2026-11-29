package gossip

import (
	"container/list"
	"hash/fnv"
	"math"
	"sync"
)

// MessageCache implements an LRU cache with bloom filter for message deduplication
type MessageCache struct {
	capacity int
	cache    map[string]*list.Element
	lru      *list.List
	mu       sync.RWMutex
	bloom    *BloomFilter
}

// cacheEntry represents a cache entry
type cacheEntry struct {
	key     string
	message *Message
}

// NewMessageCache creates a new message cache
func NewMessageCache(capacity int) *MessageCache {
	return &MessageCache{
		capacity: capacity,
		cache:    make(map[string]*list.Element),
		lru:      list.New(),
		bloom:    NewBloomFilter(capacity, BloomFilterFPRate),
	}
}

// Add adds a message to the cache
func (mc *MessageCache) Add(msg *Message) {
	mc.mu.Lock()
	defer mc.mu.Unlock()

	// Check if already exists
	if elem, exists := mc.cache[msg.ID]; exists {
		mc.lru.MoveToFront(elem)
		if entry, ok := elem.Value.(*cacheEntry); ok {
			entry.message = msg
		}
		return
	}

	// Add to bloom filter
	mc.bloom.Add(msg.ID)

	// Create new entry
	entry := &cacheEntry{
		key:     msg.ID,
		message: msg,
	}

	// Add to front of LRU
	elem := mc.lru.PushFront(entry)
	mc.cache[msg.ID] = elem

	// Evict if over capacity
	if mc.lru.Len() > mc.capacity {
		mc.evict()
	}
}

// Contains checks if a message ID is in the cache
func (mc *MessageCache) Contains(msgID string) bool {
	mc.mu.RLock()
	defer mc.mu.RUnlock()

	// Quick check with bloom filter
	if !mc.bloom.Contains(msgID) {
		return false
	}

	// Verify with actual cache
	_, exists := mc.cache[msgID]
	return exists
}

// Get retrieves a message from the cache
func (mc *MessageCache) Get(msgID string) (*Message, bool) {
	mc.mu.Lock()
	defer mc.mu.Unlock()

	if elem, exists := mc.cache[msgID]; exists {
		mc.lru.MoveToFront(elem)
		if entry, ok := elem.Value.(*cacheEntry); ok {
			return entry.message, true
		}
	}

	return nil, false
}

// GetDigests returns a list of all message IDs in the cache
func (mc *MessageCache) GetDigests() []string {
	mc.mu.RLock()
	defer mc.mu.RUnlock()

	digests := make([]string, 0, len(mc.cache))
	for key := range mc.cache {
		digests = append(digests, key)
	}
	return digests
}

// Size returns the number of messages in the cache
func (mc *MessageCache) Size() int {
	mc.mu.RLock()
	defer mc.mu.RUnlock()
	return mc.lru.Len()
}

// evict removes the least recently used item
func (mc *MessageCache) evict() {
	elem := mc.lru.Back()
	if elem != nil {
		mc.lru.Remove(elem)
		if entry, ok := elem.Value.(*cacheEntry); ok {
			delete(mc.cache, entry.key)
		}
	}

	// The bloom filter still carries bits for evicted keys. Once it has more
	// insertions than live entries, rebuild it from the surviving keys so the
	// false-positive rate stays bounded.
	if mc.bloom.Count() > mc.lru.Len() {
		mc.rebuildBloom()
	}
}

// rebuildBloom replaces the bloom filter with one built from the live cache.
// The caller must hold mc.mu.
func (mc *MessageCache) rebuildBloom() {
	mc.bloom = NewBloomFilter(mc.capacity, BloomFilterFPRate)
	for key := range mc.cache {
		mc.bloom.Add(key)
	}
}

// Clear removes all items from the cache
func (mc *MessageCache) Clear() {
	mc.mu.Lock()
	defer mc.mu.Unlock()

	mc.cache = make(map[string]*list.Element)
	mc.lru = list.New()
	mc.bloom = NewBloomFilter(mc.capacity, BloomFilterFPRate)
}

// BloomFilter implements a simple bloom filter
type BloomFilter struct {
	bits      []bool
	size      int
	hashCount int
	count     int
	mtx       sync.RWMutex
}

// NewBloomFilter creates a new bloom filter sized for capacity elements at the
// requested false-positive rate.
func NewBloomFilter(capacity int, fpRate float64) *BloomFilter {
	if capacity <= 0 {
		capacity = 1
	}
	if fpRate <= 0 || fpRate >= 1 {
		fpRate = 0.01
	}

	// m = -n*ln(p) / (ln(2)^2), k = (m/n)*ln(2)
	m := int(math.Ceil(-float64(capacity) * math.Log(fpRate) / (math.Ln2 * math.Ln2)))
	if m < 8 {
		m = 8
	}
	k := int(math.Round(float64(m) / float64(capacity) * math.Ln2))
	if k < 1 {
		k = 1
	}

	return &BloomFilter{
		bits:      make([]bool, m),
		size:      m,
		hashCount: k,
	}
}

// Add adds an element to the bloom filter
func (bf *BloomFilter) Add(key string) {
	bf.mtx.Lock()
	defer bf.mtx.Unlock()

	hashes := bf.getHashes(key)
	for _, h := range hashes {
		bf.bits[h%bf.size] = true
	}
	bf.count++
}

// Contains checks if an element might be in the set
func (bf *BloomFilter) Contains(key string) bool {
	bf.mtx.RLock()
	defer bf.mtx.RUnlock()

	hashes := bf.getHashes(key)
	for _, h := range hashes {
		if !bf.bits[h%bf.size] {
			return false
		}
	}
	return true
}

// Count returns the number of keys added since the filter was created.
func (bf *BloomFilter) Count() int {
	bf.mtx.RLock()
	defer bf.mtx.RUnlock()
	return bf.count
}

// getHashes generates multiple hash values for a key using FNV-1a.
// Uses double hashing (h1 + i*h2) to derive k hashes from two base hashes,
// which provides much better distribution than the previous hash*31 approach.
func (bf *BloomFilter) getHashes(key string) []int {
	// Primary hash: FNV-1a 64-bit
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	sum := h.Sum64()

	// Split into two 32-bit hashes for double hashing
	h1 := int(sum & 0xffffffff)
	h2 := int(sum >> 32)
	if h2 == 0 {
		h2 = 1 // Avoid degenerate case
	}

	hashes := make([]int, bf.hashCount)
	for i := range hashes {
		hashes[i] = (h1 + i*h2) & 0x7fffffff // Keep positive
	}

	return hashes
}
