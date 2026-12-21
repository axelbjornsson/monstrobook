package server

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"context"
	"io"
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
	// Entries >= apiCacheGzipMinBytes are stored gzip-compressed (~6-8x smaller).
	apiCacheMaxEntries      = 1000
	apiCacheMaxBytes        = 10 << 20
	apiCacheMaxEntryBytes   = 4 << 20
	apiCacheGzipMinBytes    = 1024
	apiCachePersonalizedTTL = 30 * time.Minute
)

type apiCacheKey struct {
	userID string
	uri    string
}

type apiCacheEntry struct {
	key               apiCacheKey
	body              []byte // uncompressed bytes when compressed == false; gzip bytes when compressed == true
	rawLen            int
	compressed        bool
	contentType       string
	etag              string
	size              int
	expiresAt         time.Time
	progressDependent bool
	sessionDependent  bool
}

// apiCache is a bounded in-memory LRU HTTP response cache for GET /api/libraries
// plus /api/me/items-in-progress and /api/me/listening-stats, matching upstream's
// ApiCacheManager semantics with two improvements:
//   - Large responses (>= 1 KiB) are stored pre-gzipped once, cutting cache RAM
//     ~6-8x and serving Accept-Encoding: gzip clients with zero per-hit CPU.
//   - Single-user mediaProgresses / playbackSessions writes invalidate only
//     that user's progress/stats entries, so one listener's syncs never evict
//     another user's Home or stats.
type apiCache struct {
	mu                  sync.Mutex
	entries             map[apiCacheKey]*list.Element
	lru                 *list.List
	totalBytes          int
	maxEntries          int
	maxBytes            int
	maxEntryBytes       int
	globalVersion       uint64
	progressVersionAll  uint64
	sessionVersionAll   uint64
	userProgressVersion map[string]uint64
	userSessionVersion  map[string]uint64
	now                 func() time.Time
}

func newAPICache() *apiCache {
	return &apiCache{
		entries:             make(map[apiCacheKey]*list.Element),
		lru:                 list.New(),
		maxEntries:          apiCacheMaxEntries,
		maxBytes:            apiCacheMaxBytes,
		maxEntryBytes:       apiCacheMaxEntryBytes,
		userProgressVersion: make(map[string]uint64),
		userSessionVersion:  make(map[string]uint64),
		now:                 time.Now,
	}
}

// Middleware serves cached JSON responses for eligible authenticated
// GET /api/libraries requests and populates the cache on 200 OK misses.
func (c *apiCache) Middleware(next http.Handler) http.Handler {
	if c == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		eligible, progressDep, sessionDep, ttl := classifyCacheRequest(r)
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

		startVersion := c.versionFor(user.ID, progressDep, sessionDep)
		capW := &cacheCaptureWriter{
			ResponseWriter: w,
			maxBytes:       c.maxEntryBytes,
		}
		next.ServeHTTP(capW, r)

		if capW.status != http.StatusOK || capW.overflow || w.Header().Get("Content-Encoding") != "" {
			return
		}
		ct := w.Header().Get("Content-Type")
		if !strings.HasPrefix(strings.ToLower(ct), "application/json") {
			return
		}
		raw := capW.buf.Bytes()
		storedBody := append([]byte(nil), raw...)
		compressed := false
		if len(raw) >= apiCacheGzipMinBytes {
			if gz, ok := gzipBytes(raw); ok && len(gz) < len(raw) {
				storedBody = gz
				compressed = true
			}
		}
		var expiresAt time.Time
		if ttl > 0 {
			expiresAt = c.now().Add(ttl)
		}
		c.set(key, apiCacheEntry{
			key:               key,
			body:              storedBody,
			rawLen:            len(raw),
			compressed:        compressed,
			contentType:       ct,
			etag:              w.Header().Get("ETag"),
			size:              len(storedBody) + len(ct) + len(key.userID) + len(key.uri),
			expiresAt:         expiresAt,
			progressDependent: progressDep,
			sessionDependent:  sessionDep,
		}, startVersion)
	})
}

// OnDBWrite invalidates affected cache slices after a committed database write.
func (c *apiCache) OnDBWrite(ctx context.Context, table, query string) {
	switch table {
	case "sessions", "devices", "apikeys":
		return
	case "playbacksessions":
		if u := auth.User(ctx); u != nil && u.ID != "" && isSingleUserRowWrite(query) {
			c.invalidateUserSessions(u.ID)
			return
		}
		c.invalidateAllSessions()
		return
	case "users":
		if isUsersLastSeenOnlyUpdate(query) {
			return
		}
	case "mediaprogresses":
		if u := auth.User(ctx); u != nil && u.ID != "" && isSingleUserRowWrite(query) {
			c.invalidateUserProgress(u.ID)
			return
		}
		c.invalidateAllProgress()
		return
	}
	c.clearAll()
}

func isUsersLastSeenOnlyUpdate(query string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	return strings.HasPrefix(q, "update users set lastseen = ?, updatedat = ? where id = ?")
}

// isSingleUserRowWrite reports whether a mediaProgresses or playbackSessions
// write is scoped to the authenticated caller's row, as opposed to multi-user
// admin or item/library cleanup queries.
func isSingleUserRowWrite(query string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	if strings.HasPrefix(q, "insert") {
		return true
	}
	if strings.HasPrefix(q, "update") {
		return !strings.Contains(q, "set userid = null") && !strings.Contains(q, "set libraryid = null")
	}
	return strings.Contains(q, "userid")
}

func (c *apiCache) versionFor(userID string, progressDep, sessionDep bool) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := c.globalVersion
	if progressDep {
		v += c.progressVersionAll + c.userProgressVersion[userID]
	}
	if sessionDep {
		v += c.sessionVersionAll + c.userSessionVersion[userID]
	}
	return v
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
		curVersion += c.progressVersionAll + c.userProgressVersion[key.userID]
	}
	if entry.sessionDependent {
		curVersion += c.sessionVersionAll + c.userSessionVersion[key.userID]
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

func (c *apiCache) invalidateUserProgress(userID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.userProgressVersion[userID]++
	for el := c.lru.Front(); el != nil; {
		next := el.Next()
		if entry, ok := el.Value.(*apiCacheEntry); ok && entry.progressDependent && entry.key.userID == userID {
			c.removeElementLocked(el)
		}
		el = next
	}
}

func (c *apiCache) invalidateAllProgress() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.progressVersionAll++
	for el := c.lru.Front(); el != nil; {
		next := el.Next()
		if entry, ok := el.Value.(*apiCacheEntry); ok && entry.progressDependent {
			c.removeElementLocked(el)
		}
		el = next
	}
}

func (c *apiCache) invalidateUserSessions(userID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.userSessionVersion[userID]++
	for el := c.lru.Front(); el != nil; {
		next := el.Next()
		if entry, ok := el.Value.(*apiCacheEntry); ok && entry.sessionDependent && entry.key.userID == userID {
			c.removeElementLocked(el)
		}
		el = next
	}
}

func (c *apiCache) invalidateAllSessions() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessionVersionAll++
	for el := c.lru.Front(); el != nil; {
		next := el.Next()
		if entry, ok := el.Value.(*apiCacheEntry); ok && entry.sessionDependent {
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

func classifyCacheRequest(r *http.Request) (eligible, progressDep, sessionDep bool, ttl time.Duration) {
	if r.Method != http.MethodGet {
		return false, false, false, 0
	}
	p := r.URL.Path
	switch p {
	case "/api/me/items-in-progress":
		return true, true, false, 0
	case "/api/me/listening-stats":
		return true, true, true, 0
	}
	if p != "/api/libraries" && !strings.HasPrefix(p, "/api/libraries/") {
		return false, false, false, 0
	}
	if strings.HasSuffix(p, "/matchall") ||
		strings.HasSuffix(p, "/download") ||
		strings.HasSuffix(p, "/episode-downloads") ||
		strings.HasSuffix(p, "/opml") {
		return false, false, false, 0
	}
	if strings.EqualFold(r.URL.Query().Get("sort"), "random") {
		return false, false, false, 0
	}
	if strings.HasSuffix(p, "/personalized") {
		return true, true, false, apiCachePersonalizedTTL
	}
	if strings.HasSuffix(p, "/recent-episodes") {
		return true, true, false, 0
	}
	// /api/libraries/{id}/series/{seriesId} may embed user progress.
	if parts := strings.Split(strings.TrimPrefix(p, "/"), "/"); len(parts) == 5 && parts[3] == "series" {
		return true, true, false, 0
	}
	rawQuery := strings.ToLower(r.URL.RawQuery)
	if strings.Contains(rawQuery, "progress") || strings.Contains(rawQuery, "numepisodesincomplete") {
		return true, true, false, 0
	}
	return true, false, false, 0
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
	if entry.compressed {
		h.Add("Vary", "Accept-Encoding")
		if acceptsGzip(r.Header.Get("Accept-Encoding")) {
			h.Set("Content-Encoding", "gzip")
			h.Set("Content-Length", strconv.Itoa(len(entry.body)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(entry.body)
			return
		}
		raw, err := gunzipBytes(entry.body, entry.rawLen)
		if err == nil {
			h.Set("Content-Length", strconv.Itoa(len(raw)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}
	}
	h.Set("Content-Length", strconv.Itoa(len(entry.body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(entry.body)
}

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

func gzipBytes(raw []byte) ([]byte, bool) {
	var buf bytes.Buffer
	gz, ok := gzipWriterPool.Get().(*gzip.Writer)
	if !ok || gz == nil {
		var err error
		gz, err = gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if err != nil {
			return nil, false
		}
	} else {
		gz.Reset(&buf)
	}
	_, werr := gz.Write(raw)
	cerr := gz.Close()
	gzipWriterPool.Put(gz)
	if werr != nil || cerr != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

func gunzipBytes(compressed []byte, hintLen int) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer func() { _ = gr.Close() }()
	var buf bytes.Buffer
	if hintLen > 0 && hintLen <= apiCacheMaxEntryBytes {
		buf.Grow(hintLen)
	}
	if _, err := io.Copy(&buf, gr); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// acceptsGzip reports whether an Accept-Encoding header accepts gzip (and does
// not explicitly forbid it with q=0).
func acceptsGzip(header string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		enc, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(enc), "gzip") {
			continue
		}
		if params == "" {
			return true
		}
		for _, param := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				if err == nil && q <= 0 {
					return false
				}
			}
		}
		return true
	}
	return false
}

// gzipJSON compresses uncached 200 OK JSON responses >= apiCacheGzipMinBytes
// when the client advertises Accept-Encoding: gzip and the response is not
// already compressed (e.g. from apiCache hits).
func gzipJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !acceptsGzip(r.Header.Get("Accept-Encoding")) {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipJSONWriter{ResponseWriter: w}
		next.ServeHTTP(gw, r)
		gw.finish()
	})
}

type gzipJSONWriter struct {
	http.ResponseWriter
	status      int
	passthrough bool
	buf         bytes.Buffer
}

func (g *gzipJSONWriter) WriteHeader(status int) {
	if g.status != 0 {
		return
	}
	g.status = status
	h := g.ResponseWriter.Header()
	if status != http.StatusOK ||
		h.Get("Content-Encoding") != "" ||
		!strings.HasPrefix(strings.ToLower(h.Get("Content-Type")), "application/json") {
		g.passthrough = true
		g.ResponseWriter.WriteHeader(status)
		return
	}
	// If Content-Length is known and small (or huge), pass through directly.
	if clStr := h.Get("Content-Length"); clStr != "" {
		if cl, err := strconv.Atoi(clStr); err == nil && (cl < apiCacheGzipMinBytes || cl > apiCacheMaxEntryBytes) {
			g.passthrough = true
			g.ResponseWriter.WriteHeader(status)
			return
		}
	}
}

func (g *gzipJSONWriter) Write(p []byte) (int, error) {
	if g.status == 0 {
		g.WriteHeader(http.StatusOK)
	}
	if g.passthrough {
		return g.ResponseWriter.Write(p)
	}
	if g.buf.Len()+len(p) > apiCacheMaxEntryBytes {
		g.flushUncompressed()
		return g.ResponseWriter.Write(p)
	}
	return g.buf.Write(p)
}

func (g *gzipJSONWriter) flushUncompressed() {
	g.passthrough = true
	g.ResponseWriter.WriteHeader(g.status)
	if g.buf.Len() > 0 {
		_, _ = g.ResponseWriter.Write(g.buf.Bytes())
		g.buf.Reset()
	}
}

func (g *gzipJSONWriter) finish() {
	if g.passthrough || g.status == 0 {
		return
	}
	raw := g.buf.Bytes()
	h := g.ResponseWriter.Header()
	if len(raw) >= apiCacheGzipMinBytes {
		if gz, ok := gzipBytes(raw); ok && len(gz) < len(raw) {
			h.Add("Vary", "Accept-Encoding")
			h.Set("Content-Encoding", "gzip")
			h.Set("Content-Length", strconv.Itoa(len(gz)))
			g.ResponseWriter.WriteHeader(http.StatusOK)
			_, _ = g.ResponseWriter.Write(gz)
			return
		}
	}
	h.Set("Content-Length", strconv.Itoa(len(raw)))
	g.ResponseWriter.WriteHeader(http.StatusOK)
	_, _ = g.ResponseWriter.Write(raw)
}

func (g *gzipJSONWriter) Flush() {
	if !g.passthrough && g.status != 0 {
		g.flushUncompressed()
	}
	_ = http.NewResponseController(g.ResponseWriter).Flush()
}

func (g *gzipJSONWriter) Unwrap() http.ResponseWriter {
	return g.ResponseWriter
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
