package server

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/httpx"
)

func principalWithID(id string) *auth.Principal {
	name := id
	kind := "user"
	return auth.NewPrincipal(db.User{ID: id, Username: &name, Type: &kind, IsActive: db.Bool(true)})
}

func authedReq(method, target, userID string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	return r.WithContext(auth.WithUser(r.Context(), principalWithID(userID)))
}

func ctxWithUser(userID string) context.Context {
	return auth.WithUser(context.Background(), principalWithID(userID))
}

func TestAPICacheHitMissPerUserAndETag(t *testing.T) {
	cache := newAPICache()
	var calls atomic.Int32
	h := cache.Middleware(httpx.Handler(func(w http.ResponseWriter, r *http.Request) error {
		n := calls.Add(1)
		u := auth.User(r.Context())
		return httpx.JSON(w, r, map[string]any{"user": u.ID, "call": n})
	}))

	// Miss then hit for user-a.
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, authedReq(http.MethodGet, "/api/libraries/lib-1/items?limit=48", "user-a"))
	if rec1.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("first call: status=%d calls=%d", rec1.Code, calls.Load())
	}
	etag := rec1.Header().Get("ETag")
	if etag == "" {
		t.Fatal("expected ETag on first response")
	}

	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, authedReq(http.MethodGet, "/api/libraries/lib-1/items?limit=48", "user-a"))
	if rec2.Code != http.StatusOK || calls.Load() != 1 || rec2.Body.String() != rec1.Body.String() {
		t.Fatalf("cache hit failed: status=%d calls=%d body=%q", rec2.Code, calls.Load(), rec2.Body.String())
	}

	// Matching If-None-Match gets 304 straight from cache.
	req304 := authedReq(http.MethodGet, "/api/libraries/lib-1/items?limit=48", "user-a")
	req304.Header.Set("If-None-Match", etag)
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req304)
	if rec3.Code != http.StatusNotModified || rec3.Body.Len() != 0 || calls.Load() != 1 {
		t.Fatalf("304 from cache failed: status=%d len=%d calls=%d", rec3.Code, rec3.Body.Len(), calls.Load())
	}

	// Different user must not see user-a's cached payload.
	recB := httptest.NewRecorder()
	h.ServeHTTP(recB, authedReq(http.MethodGet, "/api/libraries/lib-1/items?limit=48", "user-b"))
	if recB.Code != http.StatusOK || calls.Load() != 2 || recB.Body.String() == rec1.Body.String() {
		t.Fatalf("per-user isolation failed: calls=%d body=%q", calls.Load(), recB.Body.String())
	}
}

func TestAPICacheSkipsUncacheableRoutes(t *testing.T) {
	cache := newAPICache()
	var calls atomic.Int32
	h := cache.Middleware(httpx.Handler(func(w http.ResponseWriter, r *http.Request) error {
		return httpx.JSON(w, r, map[string]any{"n": calls.Add(1)})
	}))

	skipPaths := []string{
		"/api/libraries/lib-1/items?sort=random",
		"/api/libraries/lib-1/matchall",
		"/api/libraries/lib-1/download?ids=a",
		"/api/libraries/lib-1/episode-downloads",
		"/api/libraries/lib-1/opml",
		"/api/me",
	}
	for _, p := range skipPaths {
		before := calls.Load()
		h.ServeHTTP(httptest.NewRecorder(), authedReq(http.MethodGet, p, "u1"))
		h.ServeHTTP(httptest.NewRecorder(), authedReq(http.MethodGet, p, "u1"))
		if got := calls.Load() - before; got != 2 {
			t.Errorf("%s: calls = %d, want 2 (must not be cached)", p, got)
		}
	}
}

func TestAPICachePerUserAndSelectiveWriteInvalidation(t *testing.T) {
	cache := newAPICache()
	var calls atomic.Int32
	h := cache.Middleware(httpx.Handler(func(w http.ResponseWriter, r *http.Request) error {
		return httpx.JSON(w, r, map[string]any{"n": calls.Add(1)})
	}))

	hit := func(userID, path string) int32 {
		before := calls.Load()
		h.ServeHTTP(httptest.NewRecorder(), authedReq(http.MethodGet, path, userID))
		return calls.Load() - before
	}

	grid := "/api/libraries/lib-1/items?limit=48&collapseseries=1"
	pers := "/api/libraries/lib-1/personalized"
	progFilter := "/api/libraries/lib-1/items?filter=progress.in-progress"
	seriesOne := "/api/libraries/lib-1/series/ser-1?include=progress"
	meInProg := "/api/me/items-in-progress"
	meStats := "/api/me/listening-stats"

	// Prime u1 and u2.
	for _, p := range []string{grid, pers, progFilter, seriesOne, meInProg, meStats} {
		if hit("u1", p) != 1 {
			t.Fatalf("expected miss for u1 %s", p)
		}
	}
	for _, p := range []string{pers, meStats} {
		if hit("u2", p) != 1 {
			t.Fatalf("expected miss for u2 %s", p)
		}
	}

	// High-churn non-library writes & users.lastSeen-only must NOT invalidate anything.
	bg := context.Background()
	cache.OnDBWrite(bg, "sessions", "UPDATE sessions SET refreshToken = ?")
	cache.OnDBWrite(bg, "devices", "INSERT INTO devices (id) VALUES (?)")
	cache.OnDBWrite(bg, "apikeys", "UPDATE apiKeys SET isActive = 0")
	cache.OnDBWrite(bg, "users", "UPDATE users SET lastSeen = ?, updatedAt = ? WHERE id = ?")
	for _, p := range []string{grid, pers, progFilter, seriesOne, meInProg, meStats} {
		if hit("u1", p) != 0 {
			t.Fatalf("high-churn write unexpectedly cleared u1 %s", p)
		}
	}

	// Single-user playbackSessions write clears ONLY u1's listening-stats; u2's stats and u1's grid/personalized stay warm!
	cache.OnDBWrite(ctxWithUser("u1"), "playbacksessions", "UPDATE `playbackSessions` SET `currentTime` = ? WHERE `id` = ?")
	if hit("u1", meStats) != 1 {
		t.Fatal("u1 playbackSessions write did not clear u1 listening-stats")
	}
	if hit("u2", meStats) != 0 {
		t.Fatal("u1 playbackSessions write should not clear u2 listening-stats")
	}
	if hit("u1", grid) != 0 || hit("u1", pers) != 0 || hit("u1", meInProg) != 0 {
		t.Fatal("u1 playbackSessions write should not clear grid, personalized, or items-in-progress")
	}

	// Single-user mediaProgresses write clears ONLY u1's progress/stats slices; u2's personalized and u1's grid stay warm!
	cache.OnDBWrite(ctxWithUser("u1"), "mediaprogresses", "UPDATE `mediaProgresses` SET `currentTime` = ? WHERE `id` = ?")
	if hit("u1", grid) != 0 {
		t.Fatal("u1 mediaProgresses write should not clear normal library grid")
	}
	if hit("u2", pers) != 0 {
		t.Fatal("u1 mediaProgresses write should not clear u2's personalized cache")
	}
	for _, p := range []string{pers, progFilter, seriesOne, meInProg, meStats} {
		if hit("u1", p) != 1 {
			t.Fatalf("u1 mediaProgresses write did not clear u1 %s", p)
		}
	}

	// Multi-user mediaProgresses delete (no userId clause) clears progress slices for all users.
	cache.OnDBWrite(ctxWithUser("u1"), "mediaprogresses", "DELETE FROM mediaProgresses WHERE mediaItemId IN (?)")
	if hit("u2", pers) != 1 {
		t.Fatal("multi-user mediaProgresses delete did not clear u2 personalized")
	}
	if hit("u1", grid) != 0 {
		t.Fatal("mediaProgresses delete should not clear normal grid")
	}

	// Real users permission update or library/book write clears everything.
	cache.OnDBWrite(bg, "users", "UPDATE users SET permissions = ? WHERE id = ?")
	if hit("u1", grid) != 1 {
		t.Fatal("users permission update did not clear grid")
	}
	cache.OnDBWrite(bg, "books", "UPDATE books SET title = ?")
	if hit("u1", grid) != 1 {
		t.Fatal("books write did not clear grid")
	}
}

func TestAPICachePreGzippedAndGzipJSONMiddleware(t *testing.T) {
	cache := newAPICache()
	var calls atomic.Int32
	big := strings.Repeat("audiobookshelf-item-", 200) // ~4 KB, compresses very well
	h := gzipJSON(cache.Middleware(httpx.Handler(func(w http.ResponseWriter, r *http.Request) error {
		return httpx.JSON(w, r, map[string]any{"n": calls.Add(1), "blob": big})
	})))

	gunzip := func(t *testing.T, b []byte) string {
		t.Helper()
		gr, err := gzip.NewReader(strings.NewReader(string(b)))
		if err != nil {
			t.Fatalf("gzip.NewReader: %v", err)
		}
		defer func() { _ = gr.Close() }()
		out, err := io.ReadAll(gr)
		if err != nil {
			t.Fatalf("gunzip: %v", err)
		}
		return string(out)
	}

	// 1. Cache miss without gzip -> plain JSON response, stored pre-gzipped in cache.
	recPlain := httptest.NewRecorder()
	h.ServeHTTP(recPlain, authedReq(http.MethodGet, "/api/libraries/lib-1/items", "u1"))
	if recPlain.Code != http.StatusOK || recPlain.Header().Get("Content-Encoding") != "" {
		t.Fatalf("plain miss: status=%d ce=%q", recPlain.Code, recPlain.Header().Get("Content-Encoding"))
	}
	wantBody := recPlain.Body.String()

	// 2. Cache hit WITH Accept-Encoding: gzip -> served directly as gzipped bytes.
	reqGz := authedReq(http.MethodGet, "/api/libraries/lib-1/items", "u1")
	reqGz.Header.Set("Accept-Encoding", "gzip, deflate")
	recGz := httptest.NewRecorder()
	h.ServeHTTP(recGz, reqGz)
	if recGz.Code != http.StatusOK || calls.Load() != 1 || recGz.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip hit: status=%d calls=%d ce=%q", recGz.Code, calls.Load(), recGz.Header().Get("Content-Encoding"))
	}
	if recGz.Body.Len() >= len(wantBody)/2 {
		t.Fatalf("expected strong compression, got %d vs raw %d", recGz.Body.Len(), len(wantBody))
	}
	if got := gunzip(t, recGz.Body.Bytes()); got != wantBody {
		t.Fatalf("gunzipped cache hit mismatch")
	}

	// 3. Cache hit WITHOUT Accept-Encoding: gzip -> transparently gunzipped.
	recPlainHit := httptest.NewRecorder()
	h.ServeHTTP(recPlainHit, authedReq(http.MethodGet, "/api/libraries/lib-1/items", "u1"))
	if recPlainHit.Code != http.StatusOK || calls.Load() != 1 || recPlainHit.Header().Get("Content-Encoding") != "" || recPlainHit.Body.String() != wantBody {
		t.Fatalf("plain hit after gzip store failed: status=%d calls=%d ce=%q", recPlainHit.Code, calls.Load(), recPlainHit.Header().Get("Content-Encoding"))
	}

	// 4. Uncached route (/api/me) with Accept-Encoding: gzip -> compressed by gzipJSON.
	reqUncached := authedReq(http.MethodGet, "/api/me", "u1")
	reqUncached.Header.Set("Accept-Encoding", "gzip")
	recUncached := httptest.NewRecorder()
	h.ServeHTTP(recUncached, reqUncached)
	if recUncached.Code != http.StatusOK || recUncached.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("uncached gzip failed: status=%d ce=%q", recUncached.Code, recUncached.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(gunzip(t, recUncached.Body.Bytes()), big) {
		t.Fatal("uncached gunzipped body mismatch")
	}
}

func TestAPICacheInFlightInvalidationAndTTLEviction(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cache := newAPICache()
	cache.now = func() time.Time { return now }
	cache.maxBytes = 200

	// Concurrent write during an in-flight miss must prevent stale caching.
	var calls atomic.Int32
	invalidateOnMiss := true
	h := cache.Middleware(httpx.Handler(func(w http.ResponseWriter, r *http.Request) error {
		n := calls.Add(1)
		if invalidateOnMiss && n == 1 {
			invalidateOnMiss = false
			cache.OnDBWrite(context.Background(), "books", "UPDATE books SET title = 'new'")
		}
		return httpx.JSON(w, r, map[string]any{"n": n})
	}))
	h.ServeHTTP(httptest.NewRecorder(), authedReq(http.MethodGet, "/api/libraries/lib-1/items", "u1"))
	h.ServeHTTP(httptest.NewRecorder(), authedReq(http.MethodGet, "/api/libraries/lib-1/items", "u1"))
	if calls.Load() != 2 {
		t.Fatalf("stale in-flight response was cached: calls=%d, want 2", calls.Load())
	}

	// Personalized TTL expires after 30 minutes.
	calls.Store(0)
	h.ServeHTTP(httptest.NewRecorder(), authedReq(http.MethodGet, "/api/libraries/lib-1/personalized", "u1"))
	h.ServeHTTP(httptest.NewRecorder(), authedReq(http.MethodGet, "/api/libraries/lib-1/personalized", "u1"))
	if calls.Load() != 1 {
		t.Fatalf("expected hit before TTL: calls=%d", calls.Load())
	}
	now = now.Add(apiCachePersonalizedTTL + time.Second)
	h.ServeHTTP(httptest.NewRecorder(), authedReq(http.MethodGet, "/api/libraries/lib-1/personalized", "u1"))
	if calls.Load() != 2 {
		t.Fatalf("expected miss after TTL: calls=%d", calls.Load())
	}

	// LRU byte cap evicts old entries.
	for i := range 10 {
		h.ServeHTTP(httptest.NewRecorder(), authedReq(http.MethodGet, "/api/libraries/lib-1/items?p="+strconv.Itoa(i), "u1"))
	}
	cache.mu.Lock()
	total := cache.totalBytes
	cache.mu.Unlock()
	if total > cache.maxBytes {
		t.Fatalf("cache totalBytes=%d exceeds maxBytes=%d", total, cache.maxBytes)
	}
}
