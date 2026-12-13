package server

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"monstrobook/internal/db/dbtest"
	"monstrobook/internal/logging"
	"monstrobook/internal/settings"
)

func TestMiddlewarePanicLogsAccessAndCORSSetsVaryOrigin(t *testing.T) {
	d := dbtest.New(t)
	st, err := settings.NewStore(t.Context(), d, func(string) string { return "" }, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateServer(t.Context(), func(s *settings.Server) error {
		s.AllowedOrigins = []string{"https://app.example"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if st.AllowIframe() {
		t.Fatal("expected AllowIframe false")
	}
	if got := st.AllowedOrigins(); !slices.Equal(got, []string{"https://app.example"}) {
		t.Fatalf("AllowedOrigins = %v", got)
	}

	// Verify CORS reflects Origin with Vary: Origin.
	h := chain(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), corsPolicy(false, st))
	req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	req.Header.Set("Origin", "https://app.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Access-Control-Allow-Origin") != "https://app.example" {
		t.Fatalf("ACAO = %q", rec.Header().Get("Access-Control-Allow-Origin"))
	}
	if !slices.Contains(rec.Header().Values("Vary"), "Origin") {
		t.Fatalf("Vary = %v, want Origin", rec.Header().Values("Vary"))
	}

	// Verify panic 500 writes through recorder so logAccess records it at DEBUG.
	prevLevel := logging.Default().Level()
	logging.Default().SetLevel(logging.LevelDebug)
	t.Cleanup(func() { logging.Default().SetLevel(prevLevel) })

	before := len(logging.Default().Entries())
	ph := recoverPanics(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}))
	prec := httptest.NewRecorder()
	ph.ServeHTTP(prec, httptest.NewRequest(http.MethodGet, "/panic-test", nil))
	if prec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", prec.Code)
	}
	entries := logging.Default().Entries()[before:]
	found := false
	for _, e := range entries {
		if e.Level == int(logging.LevelDebug) && strings.Contains(e.Message, "[HTTP]") && strings.Contains(e.Message, "/panic-test") && strings.Contains(e.Message, "500") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected DEBUG [HTTP] 500 access log for panicked request, got %+v", entries)
	}
}
