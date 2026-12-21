package server

import (
	"bytes"
	"container/list"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"monstrobook/internal/auth"
)

const (
	// Limits match upstream ApiCacheManager (1,000 entries / 10 MiB total),
	// with a 4 MiB single-entry cap so one huge response cannot flush the cache.
	apiCacheMaxEntries      = 1000
	apiCacheMaxBytes        = 10 << 20
	apiCacheMaxEntryBytes   = 4 << 20
	apiCachePersonalizedTTL = 30 * time.Minute
)

type apiCacheKey struct {
	userID string
	uri    string
}

type apiCacheEntry struct {
	key               apiCacheKey
	body              []byte
	contentType       string
	etag              string
	size              int
	expiresAt         time.Time
	progressDependent bool
}

// apiCache is a bounded in-memory LRU HTTP response cache for GET /api/libraries
// routes, matching upstream's ApiCacheManager semantics:
//   - Keyed by authenticated user ID + exact request URI.
//   - Skips sort=random, side-effecting /matchall, streaming /download,
//     live in-memory /episode-downloads, and /opml exports.
//   - Invalidates progress-dependent responses (/personalized, /recent-episodes,
//     /series/{id}, and progress/incomplete-episode filters/sorts/includes) on
//     mediaProgresses writes, ignores high-churn non-library tables (sessions,
//     devices, playbackSessions, apiKeys, users.lastSeen-only), and clears all
//     entries on any other committed database write.
//   - Snapshots cache version before running a miss so an in-flight GET can
//     never store stale data written before a concurrent commit.
type apiCache struct {
	mu              sync.Mutex
	entries         map[apiCacheKey]*list.Element
	lru             *list.List
	totalBytes      int
	maxEntries      int
	maxBytes        int
	maxEntryBytes   int
	globalVersion   uint64
	progressVersion uint64
	now             func() time.Time
}

func newAPICache() *apiCache {
	return &apiCache{
		entries:       make(map[apiCacheKey]*list.Element),
		lru:           list.New(),
		maxEntries:    apiCacheMaxEntries,
		maxBytes:      apiCacheMaxBytes,
		maxEntryBytes: apiCacheMaxEntryBytes,
		now:           time.Now,
	}
}

// Middleware serves cached JSON responses for eligible authenticated
// GET /api/libraries requests and populates the cache on 200 OK misses.
func (c *apiCache) Middleware(next http.Handler) http.Handler {
	if c == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		eligible, progressDep, ttl := classifyCacheRequest(r)
		if !eligible {
			next.ServeHTTP(w, r)
			return
		}
		user := auth.User(r.Context())
		if user == nil || user.ID == "" {
			next.ServeHTTP(w, r)
			return
		}
		key := apiCacheKey{userID: user.ID, uri: r.URL.RequestURI()}
		if entry, ok := c.get(key); ok {
			serveCachedEntry(w, r, entry)
			return
		}

		startVersion := c.versionFor(progressDep)
		capW := &cacheCaptureWriter{
			ResponseWriter: w,
			maxBytes:       c.maxEntryBytes,
		}
		next.ServeHTTP(capW, r)

		if capW.status != http.StatusOK || capW.overflow {
			return
		}
		ct := w.Header().Get("Content-Type")
		if !strings.HasPrefix(strings.ToLower(ct), "application/json") {
			return
		}
		body := append([]byte(nil), capW.buf.Bytes()...)
		var expiresAt time.Time
		if ttl > 0 {
			expiresAt = c.now().Add(ttl)
		}
		c.set(key, apiCacheEntry{
			key:               key,
			body:              body,
			contentType:       ct,
			etag:              w.Header().Get("ETag"),
			size:              len(body) + len(ct) + len(key.userID) + len(key.uri),
			expiresAt:         expiresAt,
			progressDependent: progressDep,
		}, startVersion)
	})
}

// OnDBWrite invalidates affected cache slices after a committed database write.
func (c *apiCache) OnDBWrite(table, query string) {
	switch table {
	case "sessions", "devices", "playbacksessions", "apikeys":
		return
	case "users":
		if isUsersLastSeenOnlyUpdate(query) {
			return
		}
	case "mediaprogresses":
		c.invalidateProgress()
		return
	}
	c.clearAll()
}

func isUsersLastSeenOnlyUpdate(query string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	return strings.HasPrefix(q, "update users set lastseen = ?, updatedat = ? where id = ?")
}

func (c *apiCache) versionFor(progressDep bool) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if progressDep {
		return c.globalVersion + c.progressVersion
	}
	return c.globalVersion
}

func (c *apiCache) get(key apiCacheKey) (apiCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return apiCacheEntry{}, false
	}
	entry, ok := el.Value.(*apiCacheEntry)
	if !ok {
		c.removeElementLocked(el)
		return apiCacheEntry{}, false
	}
	if !entry.expiresAt.IsZero() && !c.now().Before(entry.expiresAt) {
		c.removeElementLocked(el)
		return apiCacheEntry{}, false
	}
	c.lru.MoveToFront(el)
	return *entry, true
}

func (c *apiCache) set(key apiCacheKey, entry apiCacheEntry, startVersion uint64) {
	if entry.size > c.maxEntryBytes || entry.size > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	curVersion := c.globalVersion
	if entry.progressDependent {
		curVersion += c.progressVersion
	}
	if curVersion != startVersion {
		return
	}
	if existing, ok := c.entries[key]; ok {
		c.removeElementLocked(existing)
	}
	stored := entry
	el := c.lru.PushFront(&stored)
	c.entries[key] = el
	c.totalBytes += stored.size
	for len(c.entries) > c.maxEntries || c.totalBytes > c.maxBytes {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.removeElementLocked(back)
	}
}

func (c *apiCache) invalidateProgress() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.progressVersion++
	for el := c.lru.Front(); el != nil; {
		next := el.Next()
		if entry, ok := el.Value.(*apiCacheEntry); ok && entry.progressDependent {
			c.removeElementLocked(el)
		}
		el = next
	}
}

func (c *apiCache) clearAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.globalVersion++
	clear(c.entries)
	c.lru.Init()
	c.totalBytes = 0
}

func (c *apiCache) removeElementLocked(el *list.Element) {
	if entry, ok := el.Value.(*apiCacheEntry); ok {
		delete(c.entries, entry.key)
		c.totalBytes -= entry.size
	}
	c.lru.Remove(el)
}

func classifyCacheRequest(r *http.Request) (eligible, progressDep bool, ttl time.Duration) {
	if r.Method != http.MethodGet {
		return false, false, 0
	}
	p := r.URL.Path
	if p != "/api/libraries" && !strings.HasPrefix(p, "/api/libraries/") {
		return false, false, 0
	}
	if strings.HasSuffix(p, "/matchall") ||
		strings.HasSuffix(p, "/download") ||
		strings.HasSuffix(p, "/episode-downloads") ||
		strings.HasSuffix(p, "/opml") {
		return false, false, 0
	}
	if strings.EqualFold(r.URL.Query().Get("sort"), "random") {
		return false, false, 0
	}
	if strings.HasSuffix(p, "/personalized") {
		return true, true, apiCachePersonalizedTTL
	}
	if strings.HasSuffix(p, "/recent-episodes") {
		return true, true, 0
	}
	// /api/libraries/{id}/series/{seriesId} may embed user progress.
	if parts := strings.Split(strings.TrimPrefix(p, "/"), "/"); len(parts) == 5 && parts[3] == "series" {
		return true, true, 0
	}
	rawQuery := strings.ToLower(r.URL.RawQuery)
	if strings.Contains(rawQuery, "progress") || strings.Contains(rawQuery, "numepisodesincomplete") {
		return true, true, 0
	}
	return true, false, 0
}

func serveCachedEntry(w http.ResponseWriter, r *http.Request, entry apiCacheEntry) {
	h := w.Header()
	if entry.etag != "" {
		h.Set("ETag", entry.etag)
		if weakETagMatches(r.Header.Get("If-None-Match"), entry.etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	h.Set("Content-Type", entry.contentType)
	h.Set("Content-Length", strconv.Itoa(len(entry.body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(entry.body)
}

func weakETagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	target := strings.TrimPrefix(etag, "W/")
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "*" || strings.TrimPrefix(part, "W/") == target {
			return true
		}
	}
	return false
}

type cacheCaptureWriter struct {
	http.ResponseWriter
	status   int
	buf      bytes.Buffer
	maxBytes int
	overflow bool
}

func (w *cacheCaptureWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *cacheCaptureWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.status == http.StatusOK && !w.overflow {
		if w.buf.Len()+len(p) > w.maxBytes {
			w.overflow = true
			w.buf.Reset()
		} else {
			_, _ = w.buf.Write(p)
		}
	}
	return w.ResponseWriter.Write(p)
}

func (w *cacheCaptureWriter) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *cacheCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
