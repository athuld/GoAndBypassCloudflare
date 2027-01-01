package goandbypasscloudflare

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// CacheEntry is the on-disk shape of a cached Cloudflare clearance.
type CacheEntry struct {
	Key           string            `json:"key"`
	Hostname      string            `json:"hostname,omitempty"`
	Cookies       map[string]string `json:"cookies"`
	UserAgent     string            `json:"user_agent"`
	ClientHints   *ClientHints      `json:"client_hints,omitempty"`
	Timestamp     string            `json:"timestamp"`
	ExpiresAt     string            `json:"expires_at"`
	ExitIP        *string           `json:"exit_ip"`
	CookieDetails []CookieInfo      `json:"cookie_details,omitempty"`
	AllCookies    []CookieInfo      `json:"all_cookies,omitempty"`

	created time.Time
	expires time.Time
}

// IsExpired reports whether the entry has passed its expiry time.
func (e *CacheEntry) IsExpired() bool {
	return !time.Now().Before(e.expires)
}

// CacheStats summarises the cache for /cache/stats.
type CacheStats struct {
	CachedEntries  int      `json:"cached_entries"`
	TotalHostnames int      `json:"total_hostnames"`
	Hostnames      []string `json:"hostnames"`
}

// CookieCache is a thread-safe, optionally persisted cache of browser cookies.
type CookieCache struct {
	mu      sync.Mutex
	entries map[string]*CacheEntry
	file    string
	enabled bool
	ttl     time.Duration
	logger  *slog.Logger
}

// NewCookieCache creates a cache. When disabled it never touches the disk.
func NewCookieCache(file string, enabled bool, ttl ...time.Duration) *CookieCache {
	if file == "" {
		file = DEFAULT_CACHE_FILE
	}
	d := 29 * time.Minute
	if len(ttl) > 0 && ttl[0] > 0 {
		d = ttl[0]
	}
	c := &CookieCache{entries: map[string]*CacheEntry{}, file: file, enabled: enabled, ttl: d, logger: slog.Default()}
	if enabled {
		c.load()
	}
	return c
}

func (c *CookieCache) logError(msg string, err error) {
	logger := c.logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Error(msg, "cache_file", c.file, "error", safeErrorForLog(err))
}

func pyISOTime(t time.Time) string {
	return t.Format("2006-01-02T15:04:05.999999")
}

func parseTime(s string) (time.Time, error) {
	if t, err := time.ParseInLocation("2006-01-02T15:04:05.999999999", s, time.Local); err == nil {
		return t, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02T15:04:05", s)
}

func (c *CookieCache) load() {
	raw, err := os.ReadFile(c.file)
	if err != nil {
		if !os.IsNotExist(err) {
			c.logError("cache load failed", err)
		}
		return
	}
	var disk map[string]*CacheEntry
	if err := json.Unmarshal(raw, &disk); err != nil {
		c.logError("cache file invalid", err)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, e := range disk {
		if e == nil {
			continue
		}
		ts, err1 := parseTime(e.Timestamp)
		exp, err2 := parseTime(e.ExpiresAt)
		if err1 != nil || err2 != nil {
			continue
		}
		e.created, e.expires = ts, exp
		if e.Key == "" {
			e.Key = k
		}
		c.entries[k] = e
	}
}

func (c *CookieCache) saveLocked() {
	if !c.enabled {
		return
	}
	data, err := json.MarshalIndent(c.entries, "", "  ")
	if err != nil {
		c.logError("cache encode failed", err)
		return
	}
	dir := filepath.Dir(c.file)
	if abs, err := filepath.Abs(c.file); err == nil {
		dir = filepath.Dir(abs)
	}
	tmp, err := os.CreateTemp(dir, ".cf_cache.*.tmp")
	if err != nil {
		c.logError("cache save failed", err)
		return
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		c.logError("cache save failed", err)
		return
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		c.logError("cache save failed", err)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		c.logError("cache save failed", err)
		return
	}
	if err := os.Rename(tmpName, c.file); err != nil {
		os.Remove(tmpName)
		c.logError("cache save failed", err)
	}
}

// Enabled reports whether persistence is active.
func (c *CookieCache) Enabled() bool { return c != nil && c.enabled }

// Get returns a live entry, removing expired ones.
func (c *CookieCache) Get(key string) *CacheEntry {
	if c == nil || !c.enabled {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return nil
	}
	if e.IsExpired() {
		delete(c.entries, key)
		c.saveLocked()
		return nil
	}
	return e.clone()
}

func (e *CacheEntry) clone() *CacheEntry {
	cp := *e
	cp.Cookies = make(map[string]string, len(e.Cookies))
	for k, v := range e.Cookies {
		cp.Cookies[k] = v
	}
	if e.ExitIP != nil {
		ip := *e.ExitIP
		cp.ExitIP = &ip
	}
	if e.ClientHints != nil {
		h := *e.ClientHints
		cp.ClientHints = &h
	}
	if e.CookieDetails != nil {
		cp.CookieDetails = append([]CookieInfo(nil), e.CookieDetails...)
	}
	if e.AllCookies != nil {
		cp.AllCookies = append([]CookieInfo(nil), e.AllCookies...)
	}
	return &cp
}

// Set stores cookies under key with the supplied TTL and optional exit IP.
func (c *CookieCache) Set(key string, cookies map[string]string, userAgent string, ttl time.Duration, exitIP *string) {
	c.SetDetailed(key, cookies, userAgent, ttl, exitIP, nil, nil)
}

// SetWithHostname stores cookies under key and records the target hostname
// so /cache/stats can report real cached domains instead of hashed keys.
func (c *CookieCache) SetWithHostname(hostname, key string, cookies map[string]string, userAgent string, ttl time.Duration, exitIP *string) {
	c.setDetailed(hostname, key, cookies, userAgent, ttl, exitIP, nil, nil, nil)
}

// SetWithHostnameAndHints is SetWithHostname that also records the solving
// browser's client hints.
func (c *CookieCache) SetWithHostnameAndHints(hostname, key string, cookies map[string]string, userAgent string, hints *ClientHints, ttl time.Duration, exitIP *string) {
	c.setDetailed(hostname, key, cookies, userAgent, ttl, exitIP, nil, nil, hints)
}

// SetDetailed also stores browser cookie metadata for fast-path responses.
func (c *CookieCache) SetDetailed(key string, cookies map[string]string, userAgent string, ttl time.Duration, exitIP *string, details, all []CookieInfo) {
	c.setDetailed("", key, cookies, userAgent, ttl, exitIP, details, all, nil)
}

// SetDetailedForHostname stores browser cookie metadata and the target hostname.
func (c *CookieCache) SetDetailedForHostname(hostname, key string, cookies map[string]string, userAgent string, ttl time.Duration, exitIP *string, details, all []CookieInfo) {
	c.setDetailed(hostname, key, cookies, userAgent, ttl, exitIP, details, all, nil)
}

// SetDetailedForHostnameAndHints is SetDetailedForHostname that also records
// the solving browser's client hints.
func (c *CookieCache) SetDetailedForHostnameAndHints(hostname, key string, cookies map[string]string, userAgent string, hints *ClientHints, ttl time.Duration, exitIP *string, details, all []CookieInfo) {
	c.setDetailed(hostname, key, cookies, userAgent, ttl, exitIP, details, all, hints)
}

func (c *CookieCache) setDetailed(hostname, key string, cookies map[string]string, userAgent string, ttl time.Duration, exitIP *string, details, all []CookieInfo, hints *ClientHints) {
	if c == nil || !c.enabled {
		return
	}
	if ttl <= 0 {
		ttl = c.ttl
	}
	now := time.Now()
	cp := make(map[string]string, len(cookies))
	for k, v := range cookies {
		cp[k] = v
	}
	e := &CacheEntry{Key: key, Hostname: strings.ToLower(strings.TrimSpace(hostname)), Cookies: cp, UserAgent: userAgent, ExitIP: exitIP,
		Timestamp: pyISOTime(now), ExpiresAt: pyISOTime(now.Add(ttl)), created: now, expires: now.Add(ttl)}
	if hints.valid() {
		h := *hints
		e.ClientHints = &h
	}
	if len(details) > 0 {
		e.CookieDetails = append([]CookieInfo(nil), details...)
	}
	if len(all) > 0 {
		e.AllCookies = append([]CookieInfo(nil), all...)
	}
	c.mu.Lock()
	c.entries[key] = e
	c.saveLocked()
	c.mu.Unlock()
}

// ClearExpired removes expired entries.
func (c *CookieCache) ClearExpired() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	changed := false
	for k, e := range c.entries {
		if e.IsExpired() {
			delete(c.entries, k)
			changed = true
		}
	}
	if changed {
		c.saveLocked()
	}
}

// Invalidate removes one entry.
func (c *CookieCache) Invalidate(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[key]; ok {
		delete(c.entries, key)
		c.saveLocked()
	}
}

// ClearAll removes every entry, expired or not.
func (c *CookieCache) ClearAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = map[string]*CacheEntry{}
	c.saveLocked()
}

// Len returns the total number of stored entries, including expired ones.
func (c *CookieCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Stats reports active entry count and cached hostnames. Older entries without
// a stored hostname fall back to their cache key. It is safe on a nil cache.
func (c *CookieCache) Stats() CacheStats {
	if c == nil {
		return CacheStats{Hostnames: []string{}}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := CacheStats{CachedEntries: 0, TotalHostnames: len(c.entries), Hostnames: make([]string, 0, len(c.entries))}
	for k, e := range c.entries {
		hostname := strings.TrimSpace(e.Hostname)
		if hostname == "" {
			hostname = k
		}
		st.Hostnames = append(st.Hostnames, hostname)
		if !e.IsExpired() {
			st.CachedEntries++
		}
	}
	sort.Strings(st.Hostnames)
	return st
}

func md5Hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}
