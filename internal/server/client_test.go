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
	h := clientHandler(filepath.Join(t.TempDir(), "does-not-exist"))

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
		if rec.Code != tc.want {
			t.Fatalf("GET %s: status %d, want %d", tc.path, rec.Code, tc.want)
		}
		if tc.body != "" && rec.Body.String() != tc.body {
			t.Fatalf("GET %s: body %q, want %q", tc.path, rec.Body.String(), tc.body)
		}
	}

	// Existing disk directory overrides embedded UI.
	dir := t.TempDir()
	testassert.NoError(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>disk</html>"), 0o600))
	rec := httptest.NewRecorder()
	clientHandler(dir).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "<html>disk</html>" {
		t.Fatalf("disk override: status %d body %q", rec.Code, rec.Body.String())
	}

	// Nil embedded FS + nonexistent root serves 404.
	webui.FS = nil
	rec = httptest.NewRecorder()
	clientHandler("").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("empty clientHandler: status %d, want 404", rec.Code)
	}
}
