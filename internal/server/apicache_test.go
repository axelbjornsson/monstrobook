package server

import (
	"net/http"
	"net/http/httptest"
	"strconv"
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
		"/api/me/listening-stats",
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

func TestAPICacheSelectiveWriteInvalidation(t *testing.T) {
	cache := newAPICache()
	var calls atomic.Int32
	h := cache.Middleware(httpx.Handler(func(w http.ResponseWriter, r *http.Request) error {
		return httpx.JSON(w, r, map[string]any{"n": calls.Add(1)})
	}))

	hit := func(path string) int32 {
		before := calls.Load()
		h.ServeHTTP(httptest.NewRecorder(), authedReq(http.MethodGet, path, "u1"))
		return calls.Load() - before
	}

	grid := "/api/libraries/lib-1/items?limit=48&collapseseries=1"
	pers := "/api/libraries/lib-1/personalized"
	progFilter := "/api/libraries/lib-1/items?filter=progress.in-progress"
	seriesOne := "/api/libraries/lib-1/series/ser-1?include=progress"

	// Prime all four.
	for _, p := range []string{grid, pers, progFilter, seriesOne} {
		if hit(p) != 1 {
			t.Fatalf("expected miss for %s", p)
		}
	}

	// High-churn non-library writes & users.lastSeen-only must NOT invalidate anything.
	cache.OnDBWrite("sessions", "UPDATE sessions SET refreshToken = ?")
	cache.OnDBWrite("devices", "INSERT INTO devices (id) VALUES (?)")
	cache.OnDBWrite("playbacksessions", "UPDATE playbackSessions SET currentTime = ?")
	cache.OnDBWrite("apikeys", "UPDATE apiKeys SET isActive = 0")
	cache.OnDBWrite("users", "UPDATE users SET lastSeen = ?, updatedAt = ? WHERE id = ?")
	for _, p := range []string{grid, pers, progFilter, seriesOne} {
		if hit(p) != 0 {
			t.Fatalf("high-churn write unexpectedly cleared %s", p)
		}
	}

	// mediaProgresses write clears only progress-dependent slices; normal grid stays warm!
	cache.OnDBWrite("mediaprogresses", "UPDATE mediaProgresses SET currentTime = ?")
	if hit(grid) != 0 {
		t.Fatal("mediaProgresses write should not clear normal library grid")
	}
	for _, p := range []string{pers, progFilter, seriesOne} {
		if hit(p) != 1 {
			t.Fatalf("mediaProgresses write did not clear %s", p)
		}
	}

	// Real users permission update or library/book write clears everything.
	cache.OnDBWrite("users", "UPDATE users SET permissions = ? WHERE id = ?")
	if hit(grid) != 1 {
		t.Fatal("users permission update did not clear grid")
	}
	cache.OnDBWrite("books", "UPDATE books SET title = ?")
	if hit(grid) != 1 {
		t.Fatal("books write did not clear grid")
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
			cache.OnDBWrite("books", "UPDATE books SET title = 'new'")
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
