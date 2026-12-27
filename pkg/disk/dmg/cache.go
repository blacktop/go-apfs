package dmg

import (
	"math"
	"sync"

	"github.com/hashicorp/golang-lru/v2/simplelru"
)

// DefaultCacheBytes is the size of a cache of decoded chunks when none is set:
// 32 of the 1 MiB chunks that hdiutil writes.
const DefaultCacheBytes = 32 << 20

// chunkCache keeps the most recently used decoded chunks, by index, within a
// budget of bytes. It never keeps a chunk larger than the budget. A nil
// chunkCache keeps nothing.
type chunkCache struct {
	mu     sync.Mutex
	chunks *simplelru.LRU[int, []byte]
	used   int64
	budget int64
}

func newChunkCache(budget int64) *chunkCache {
	if budget <= 0 {
		budget = DefaultCacheBytes
	}
	// The budget is the only limit; the LRU allocates entries as they come.
	chunks, _ := simplelru.NewLRU[int, []byte](math.MaxInt, nil)
	return &chunkCache{chunks: chunks, budget: budget}
}

func (c *chunkCache) get(index int) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.chunks.Get(index)
}

// fits reports whether add would keep a chunk of size bytes.
func (c *chunkCache) fits(size uint64) bool {
	return c != nil && size <= uint64(c.budget)
}

func (c *chunkCache) add(index int, data []byte) {
	if !c.fits(uint64(len(data))) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.chunks.Contains(index) {
		return // a concurrent read decoded it too
	}
	c.chunks.Add(index, data)
	c.used += int64(len(data))
	for c.used > c.budget {
		_, evicted, _ := c.chunks.RemoveOldest()
		c.used -= int64(len(evicted))
	}
}

// Len returns the number of chunks held.
func (c *chunkCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.chunks.Len()
}
