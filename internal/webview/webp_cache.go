package webview

import (
	"crypto/sha256"
	"slices"
	"sync"
	"time"

	"github.com/Eurekaimer/TOUKO/internal/domain"
)

const (
	webpMaxEntries = 16
	webpMaxBytes   = 64 << 20
	webpMaxOutput  = 32 << 20
	webpTTL        = 5 * time.Minute
)

type webpKey struct {
	hash    [sha256.Size]byte
	quality int
}

type webpEntry struct {
	key          webpKey
	data         []byte // immutable, shared by concurrent uploads
	object       domain.ContentObject
	originalSize int64
	createdAt    time.Time
}

// With at most 16 entries a FIFO slice also serves as the lookup index.
type webpCache struct {
	mu      sync.Mutex
	entries []webpEntry
	bytes   int
}

func (c *webpCache) remove(i int) {
	c.bytes -= len(c.entries[i].data)
	c.entries = slices.Delete(c.entries, i, i+1)
}

func (c *webpCache) get(key webpKey) (webpEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for len(c.entries) > 0 && now.Sub(c.entries[0].createdAt) >= webpTTL {
		c.remove(0)
	}
	for i := range c.entries {
		if c.entries[i].key == key {
			return c.entries[i], true
		}
	}
	return webpEntry{}, false
}

func (c *webpCache) put(entry webpEntry) {
	if len(entry.data) > webpMaxOutput {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.entries {
		if c.entries[i].key == entry.key {
			c.remove(i)
			break
		}
	}
	for len(c.entries) >= webpMaxEntries || c.bytes+len(entry.data) > webpMaxBytes {
		c.remove(0)
	}
	entry.createdAt = time.Now()
	c.entries = append(c.entries, entry)
	c.bytes += len(entry.data)
}
