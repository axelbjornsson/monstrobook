package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"monstrobook/internal/testassert"
	"monstrobook/internal/webui"
)

func TestClientHandlerFallbackAndOverride(t *testing.T) {
	orig := webui.FS
	t.Cleanup(func() { webui.FS = orig })

	webui.FS = fstest.MapFS{
		"index.html": {Data: []byte("<html>embedded</html>")},
		"app.js":     {Data: []byte("console.log('embedded')")},
	}

	// Nonexistent disk root falls back to embedded UI.
	h := clientHandler(filepath.Join(t.TempDir(), "does-not-exist"), "")

	for _, tc := range []struct {
		path string
		want int
		body string
	}{
		{"/", http.StatusOK, "<html>embedded</html>"},
		{"/library/abc", http.StatusOK, "<html>embedded</html>"},
		{"/app.js", http.StatusOK, "console.log('embedded')"},
		{"/missing.js", http.StatusNotFound, ""},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		testassert.RequireStatus(t, rec, tc.want, "GET %s", tc.path)
		if tc.body != "" && rec.Body.String() != tc.body {
			t.Fatalf("GET %s: body %q, want %q", tc.path, rec.Body.String(), tc.body)
		}
	}

	// Existing disk directory overrides embedded UI.
	dir := t.TempDir()
	testassert.NoError(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>disk</html>"), 0o600))
	rec := httptest.NewRecorder()
	clientHandler(dir, "").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "<html>disk</html>" {
		t.Fatalf("disk override: status %d body %q", rec.Code, rec.Body.String())
	}

	// Nil embedded FS + nonexistent root serves 404.
	webui.FS = nil
	rec = httptest.NewRecorder()
	clientHandler("", "").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	testassert.RequireStatus(t, rec, http.StatusNotFound, "empty clientHandler")
}

func TestClientHandlerLegacyV3FeedLinks(t *testing.T) {
	files := fstest.MapFS{
		"index.html": {Data: []byte("<html>vue</html>")},
	}
	direct := clientHandlerFS(files, "")
	withBase := basePath("/audiobookshelf")(cleanPath(clientHandlerFS(files, "/audiobookshelf")))

	for _, tc := range []struct {
		name     string
		handler  http.Handler
		method   string
		path     string
		wantCode int
		wantLoc  string
	}{
		{"item without base", direct, http.MethodGet, "/library/lib-1/item/item-1", http.StatusFound, "/item/item-1"},
		{"item HEAD without base", direct, http.MethodHead, "/library/lib-1/item/item-1", http.StatusFound, "/item/item-1"},
		{"collection without base", direct, http.MethodGet, "/library/lib-1/collection/col-1", http.StatusFound, "/collection/col-1"},
		{"item with base", withBase, http.MethodGet, "/audiobookshelf/library/lib-1/item/item-1", http.StatusFound, "/audiobookshelf/item/item-1"},
		{"item with base trailing slash and query", withBase, http.MethodGet, "/audiobookshelf/library/lib-1/item/item-1/?t=10", http.StatusFound, "/audiobookshelf/item/item-1?t=10"},
		{"collection with base", withBase, http.MethodGet, "/audiobookshelf/library/lib-1/collection/col-1", http.StatusFound, "/audiobookshelf/collection/col-1"},
		{"item without base on base-enabled router", withBase, http.MethodGet, "/library/lib-1/item/item-1", http.StatusFound, "/item/item-1"},
		{"bookshelf untouched", withBase, http.MethodGet, "/audiobookshelf/library/lib-1/bookshelf", http.StatusOK, ""},
		{"series untouched", withBase, http.MethodGet, "/audiobookshelf/library/lib-1/series/ser-1", http.StatusOK, ""},
		{"vue item untouched", withBase, http.MethodGet, "/audiobookshelf/item/item-1", http.StatusOK, ""},
		{"POST not redirected", direct, http.MethodPost, "/library/lib-1/item/item-1", http.StatusNotFound, ""},
		{"encoded query and fragment in id", direct, http.MethodGet, "/library/lib-1/item/id%3Ffoo%23bar", http.StatusFound, "/item/id%3Ffoo%23bar"},
		{"protocol-relative path no open redirect (direct)", direct, http.MethodGet, "//evil.com/library/lib-1/item/item-1", http.StatusOK, ""},
		{"protocol-relative path no open redirect (withBase)", withBase, http.MethodGet, "//evil.com/library/lib-1/item/item-1", http.StatusNotFound, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			tc.handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			testassert.RequireStatus(t, rec, tc.wantCode, "%s %s", tc.method, tc.path)
			if tc.wantLoc != "" {
				if got := rec.Header().Get("Location"); got != tc.wantLoc {
					t.Fatalf("Location = %q, want %q", got, tc.wantLoc)
				}
			} else if loc := rec.Header().Get("Location"); loc != "" {
				t.Fatalf("unexpected Location = %q", loc)
			}
		})
	}
}

func TestClientProxyPreservesForwardedProto(t *testing.T) {
	var gotProto, gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProto = r.Header.Get("X-Forwarded-Proto")
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	h := clientProxyHandler(upstream.URL, "/audiobookshelf", "")

	req := httptest.NewRequest(http.MethodGet, "/login", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	testassert.RequireStatus(t, rec, http.StatusOK, "https forwarded")
	if gotProto != "https" || gotPath != "/audiobookshelf/login" {
		t.Fatalf("forwarded proto=%q path=%q, want https /audiobookshelf/login", gotProto, gotPath)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	testassert.RequireStatus(t, rec2, http.StatusOK, "default http")
	if gotProto != "http" || gotPath != "/audiobookshelf" {
		t.Fatalf("default proto=%q path=%q, want http /audiobookshelf", gotProto, gotPath)
	}
}

func TestClientProxyServesNextStaticDirectly(t *testing.T) {
	proxyHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	staticDir := t.TempDir()
	chunkDir := filepath.Join(staticDir, "chunks")
	testassert.NoError(t, os.MkdirAll(chunkDir, 0o755))
	testassert.NoError(t, os.WriteFile(filepath.Join(chunkDir, "app.js"), []byte("console.log('static')"), 0o600))

	h := clientProxyHandler(upstream.URL, "", staticDir)

	// Existing /_next/static asset is served directly by Go with immutable caching.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_next/static/chunks/app.js", nil))
	testassert.RequireStatus(t, rec, http.StatusOK, "direct static chunk")
	if proxyHits != 0 || rec.Body.String() != "console.log('static')" {
		t.Fatalf("direct static failed: proxyHits=%d body=%q", proxyHits, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
		t.Fatalf("Cache-Control = %q", cc)
	}

	// Non-static route still proxies to Next.js.
	recPage := httptest.NewRecorder()
	h.ServeHTTP(recPage, httptest.NewRequest(http.MethodGet, "/login", nil))
	testassert.RequireStatus(t, recPage, http.StatusOK, "proxied page")
	if proxyHits != 1 {
		t.Fatalf("proxyHits = %d, want 1", proxyHits)
	}
}
