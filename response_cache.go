package goandbypasscloudflare

import (
	"container/list"
	"sync"
	"time"
)

type responseCacheEntry struct {
	key     string
	value   *BrowserData
	expires time.Time
	size    int64
}

// ResponseCache stores completed HTML and fetch responses in a bounded LRU.
type ResponseCache struct {
	mu         sync.Mutex
	order      *list.List
	items      map[string]*list.Element
	ttl        time.Duration
	maxEntries int
	maxBytes   int64
	bytes      int64
}

// NewResponseCache creates an in-memory response cache.
func NewResponseCache(ttl time.Duration, maxEntries int, maxBytes int64) *ResponseCache {
	if ttl <= 0 {
		ttl = 29 * time.Minute
	}
	if maxEntries <= 0 {
		maxEntries = 512
	}
	if maxBytes <= 0 {
		maxBytes = 64 << 20
	}
	return &ResponseCache{
		order:      list.New(),
		items:      make(map[string]*list.Element),
		ttl:        ttl,
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
	}
}

func responseDataSize(d *BrowserData) int64 {
	if d == nil {
		return 0
	}
	size := int64(len(d.HTML) + len(d.Body) + len(d.UserAgent) + len(d.URL) + len(d.ContentType))
	if h := d.ClientHints; h != nil {
		size += int64(len(h.Brands) + len(h.Mobile) + len(h.Platform))
	}
	for k, v := range d.Cookies {
		size += int64(len(k) + len(v) + 8)
	}
	return size
}

func cloneBrowserData(d *BrowserData) *BrowserData {
	if d == nil {
		return nil
	}
	cp := *d
	if d.Cookies != nil {
		cp.Cookies = make(map[string]string, len(d.Cookies))
		for k, v := range d.Cookies {
			cp.Cookies[k] = v
		}
	}
	if d.Body != nil {
		cp.Body = append([]byte(nil), d.Body...)
	}
	cp.ClientHints = d.ClientHints.clone()
	return &cp
}

func (c *ResponseCache) removeLocked(el *list.Element) {
	entry := el.Value.(*responseCacheEntry)
	delete(c.items, entry.key)
	c.order.Remove(el)
	c.bytes -= entry.size
}

// Get returns a cloned response for key if it is still fresh.
func (c *ResponseCache) Get(key string) *BrowserData {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil
	}
	entry := el.Value.(*responseCacheEntry)
	if !time.Now().Before(entry.expires) {
		c.removeLocked(el)
		return nil
	}
	c.order.MoveToFront(el)
	return cloneBrowserData(entry.value)
}

// Set stores a cloned response under key, evicting old entries as needed.
func (c *ResponseCache) Set(key string, value *BrowserData, ttl time.Duration) {
	if c == nil || value == nil {
		return
	}
	if ttl <= 0 {
		ttl = c.ttl
	}
	cp := cloneBrowserData(value)
	size := responseDataSize(cp)
	if size > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.items[key]; ok {
		c.removeLocked(existing)
	}
	entry := &responseCacheEntry{key: key, value: cp, expires: time.Now().Add(ttl), size: size}
	c.items[key] = c.order.PushFront(entry)
	c.bytes += size
	for c.order.Len() > c.maxEntries || c.bytes > c.maxBytes {
		back := c.order.Back()
		if back == nil {
			break
		}
		c.removeLocked(back)
	}
}

// Delete removes one key.
func (c *ResponseCache) Delete(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.removeLocked(el)
	}
}

// ClearExpired drops expired entries.
func (c *ResponseCache) ClearExpired() {
	if c == nil {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, el := range c.items {
		entry := el.Value.(*responseCacheEntry)
		if !now.Before(entry.expires) {
			c.removeLocked(el)
		}
	}
}

// Clear removes every cached response.
func (c *ResponseCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.order.Init()
	c.items = make(map[string]*list.Element)
	c.bytes = 0
}

// Len returns the number of cached responses.
func (c *ResponseCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}
