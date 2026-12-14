package testassert

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type statusSpyTB struct {
	testing.TB
	helperCalled bool
	fatalArgs    []any
	errorArgs    []any
}

func (s *statusSpyTB) Helper() {
	s.helperCalled = true
}

func (s *statusSpyTB) Fatal(args ...any) {
	s.fatalArgs = append(s.fatalArgs, args...)
	runtime.Goexit()
}

func (s *statusSpyTB) Error(args ...any) {
	s.errorArgs = append(s.errorArgs, args...)
}

func newRecorder(code int, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	rec.Code = code
	if body != "" {
		rec.Body = bytes.NewBufferString(body)
	}
	return rec
}

func TestStatusMatch(t *testing.T) {
	rec := newRecorder(http.StatusOK, `{"ok":true}`)
	RequireStatus(t, rec, http.StatusOK)
	CheckStatus(t, rec, http.StatusOK)

	t.Run("RequireStatus", func(t *testing.T) {
		spy := &statusSpyTB{}
		continued := false
		done := make(chan struct{})
		go func() {
			defer close(done)
			RequireStatus(spy, rec, http.StatusOK, "GET /ping")
			continued = true
		}()
		<-done

		if !spy.helperCalled {
			t.Fatal("expected Helper() to be called")
		}
		if len(spy.fatalArgs) != 0 || len(spy.errorArgs) != 0 {
			t.Fatalf("expected no Fatal/Error calls, got fatal=%v error=%v", spy.fatalArgs, spy.errorArgs)
		}
		if !continued {
			t.Fatal("expected execution to continue after RequireStatus match")
		}
	})

	t.Run("CheckStatus", func(t *testing.T) {
		spy := &statusSpyTB{}
		continued := false
		done := make(chan struct{})
		go func() {
			defer close(done)
			CheckStatus(spy, rec, http.StatusOK, "GET /ping")
			continued = true
		}()
		<-done

		if !spy.helperCalled {
			t.Fatal("expected Helper() to be called")
		}
		if len(spy.fatalArgs) != 0 || len(spy.errorArgs) != 0 {
			t.Fatalf("expected no Fatal/Error calls, got fatal=%v error=%v", spy.fatalArgs, spy.errorArgs)
		}
		if !continued {
			t.Fatal("expected execution to continue after CheckStatus match")
		}
	})
}

func TestRequireStatusMismatch(t *testing.T) {
	tests := []struct {
		name       string
		rec        *httptest.ResponseRecorder
		want       int
		msgAndArgs []any
		wantSubstr []string
		noSubstr   []string
	}{
		{
			name:       "with format context and body",
			rec:        newRecorder(http.StatusBadRequest, "  invalid payload \n"),
			want:       http.StatusCreated,
			msgAndArgs: []any{"POST %s", "/api/libraries"},
			wantSubstr: []string{"POST /api/libraries", "got status 400, want 201", "invalid payload"},
		},
		{
			name:       "with single string context and empty body",
			rec:        newRecorder(http.StatusForbidden, "   \n\t "),
			want:       http.StatusOK,
			msgAndArgs: []any{"delete library"},
			wantSubstr: []string{"delete library", "got status 403, want 200"},
			noSubstr:   []string{"body:"},
		},
		{
			name:       "with non-string first arg",
			rec:        newRecorder(http.StatusInternalServerError, "boom"),
			want:       http.StatusOK,
			msgAndArgs: []any{42, "extra"},
			wantSubstr: []string{"42", "extra", "got status 500, want 200", "boom"},
		},
		{
			name:       "without context",
			rec:        newRecorder(http.StatusNotFound, "not found"),
			want:       http.StatusOK,
			wantSubstr: []string{"got status 404, want 200", "not found"},
		},
		{
			name:       "nil recorder",
			rec:        nil,
			want:       http.StatusOK,
			msgAndArgs: []any{"nil check"},
			wantSubstr: []string{"nil check", "nil", "200"},
		},
		{
			name:       "nil body buffer",
			rec:        &httptest.ResponseRecorder{Code: http.StatusBadGateway},
			want:       http.StatusOK,
			wantSubstr: []string{"got status 502, want 200"},
			noSubstr:   []string{"body:"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spy := &statusSpyTB{}
			afterCall := false
			done := make(chan struct{})
			go func() {
				defer close(done)
				RequireStatus(spy, tc.rec, tc.want, tc.msgAndArgs...)
				afterCall = true
			}()
			<-done

			if !spy.helperCalled {
				t.Fatal("expected Helper() to be called")
			}
			if afterCall {
				t.Fatal("expected execution after RequireStatus mismatch to be aborted")
			}
			if len(spy.errorArgs) != 0 {
				t.Fatalf("expected no Error calls, got %v", spy.errorArgs)
			}
			if len(spy.fatalArgs) != 1 {
				t.Fatalf("expected 1 Fatal arg, got %v", spy.fatalArgs)
			}
			msg, ok := spy.fatalArgs[0].(string)
			if !ok {
				t.Fatalf("expected string Fatal arg, got %T", spy.fatalArgs[0])
			}
			for _, sub := range tc.wantSubstr {
				if !strings.Contains(msg, sub) {
					t.Errorf("expected message %q to contain %q", msg, sub)
				}
			}
			for _, sub := range tc.noSubstr {
				if strings.Contains(msg, sub) {
					t.Errorf("expected message %q not to contain %q", msg, sub)
				}
			}
		})
	}
}

func TestCheckStatusMismatch(t *testing.T) {
	tests := []struct {
		name       string
		rec        *httptest.ResponseRecorder
		want       int
		msgAndArgs []any
		wantSubstr []string
	}{
		{
			name:       "with format context and body",
			rec:        newRecorder(http.StatusUnauthorized, "unauthorized"),
			want:       http.StatusOK,
			msgAndArgs: []any{"GET %s", "/api/me"},
			wantSubstr: []string{"GET /api/me", "got status 401, want 200", "unauthorized"},
		},
		{
			name:       "nil recorder",
			rec:        nil,
			want:       http.StatusNoContent,
			msgAndArgs: []any{"nil check"},
			wantSubstr: []string{"nil check", "nil", "204"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spy := &statusSpyTB{}
			afterCall := false
			done := make(chan struct{})
			go func() {
				defer close(done)
				CheckStatus(spy, tc.rec, tc.want, tc.msgAndArgs...)
				afterCall = true
			}()
			<-done

			if !spy.helperCalled {
				t.Fatal("expected Helper() to be called")
			}
			if !afterCall {
				t.Fatal("expected execution after CheckStatus mismatch to continue")
			}
			if len(spy.fatalArgs) != 0 {
				t.Fatalf("expected no Fatal calls, got %v", spy.fatalArgs)
			}
			if len(spy.errorArgs) != 1 {
				t.Fatalf("expected 1 Error arg, got %v", spy.errorArgs)
			}
			msg, ok := spy.errorArgs[0].(string)
			if !ok {
				t.Fatalf("expected string Error arg, got %T", spy.errorArgs[0])
			}
			for _, sub := range tc.wantSubstr {
				if !strings.Contains(msg, sub) {
					t.Errorf("expected message %q to contain %q", msg, sub)
				}
			}
		})
	}
}

func TestStatusHelperLineReporting(t *testing.T) {
	tests := []struct {
		name       string
		subtest    string
		wantSubstr []string
		noSubstr   []string
	}{
		{
			name:    "RequireStatus",
			subtest: "TestRequireStatusHelperLineReportingSubprocess",
			wantSubstr: []string{
				"POST /api/items",
				"got status 500, want 201",
				"db exploded",
			},
			noSubstr: []string{
				"status.go:",
				"UNREACHABLE_AFTER_REQUIRE_STATUS",
			},
		},
		{
			name:    "CheckStatus",
			subtest: "TestCheckStatusHelperLineReportingSubprocess",
			wantSubstr: []string{
				"GET /api/items",
				"got status 404, want 200",
				"missing item",
				"CONTINUED_AFTER_CHECK_STATUS",
			},
			noSubstr: []string{
				"status.go:",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+tc.subtest+"$")
			cmd.Env = append(os.Environ(), "TESTASSERT_STATUS_SUBPROCESS=1")

			outBytes, err := cmd.CombinedOutput()
			out := string(outBytes)
			if err == nil {
				t.Fatalf("expected subprocess to fail, but it succeeded; output:\n%s", out)
			}

			const prefix = "EXPECTED="
			idx := strings.Index(out, prefix)
			if idx == -1 {
				t.Fatalf("missing %q marker in subprocess output:\n%s", prefix, out)
			}
			rest := out[idx+len(prefix):]
			expectedLoc, _, _ := strings.Cut(rest, "\n")
			expectedLoc = strings.TrimSpace(expectedLoc)

			if !strings.Contains(out, expectedLoc) {
				t.Fatalf("expected failure output to report caller line %q, got:\n%s", expectedLoc, out)
			}
			for _, sub := range tc.wantSubstr {
				if !strings.Contains(out, sub) {
					t.Fatalf("expected failure output to contain %q, got:\n%s", sub, out)
				}
			}
			for _, sub := range tc.noSubstr {
				if strings.Contains(out, sub) {
					t.Fatalf("expected failure output not to contain %q, got:\n%s", sub, out)
				}
			}
		})
	}
}

func TestRequireStatusHelperLineReportingSubprocess(t *testing.T) {
	if os.Getenv("TESTASSERT_STATUS_SUBPROCESS") != "1" {
		return
	}
	_, file, line, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	rec := newRecorder(http.StatusInternalServerError, "db exploded")
	t.Logf("EXPECTED=%s:%d:", filepath.Base(file), line+6)
	RequireStatus(t, rec, http.StatusCreated, "POST %s", "/api/items")
	t.Log("UNREACHABLE_AFTER_REQUIRE_STATUS")
}

func TestCheckStatusHelperLineReportingSubprocess(t *testing.T) {
	if os.Getenv("TESTASSERT_STATUS_SUBPROCESS") != "1" {
		return
	}
	_, file, line, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	rec := newRecorder(http.StatusNotFound, "missing item")
	t.Logf("EXPECTED=%s:%d:", filepath.Base(file), line+6)
	CheckStatus(t, rec, http.StatusOK, "GET %s", "/api/items")
	t.Log("CONTINUED_AFTER_CHECK_STATUS")
}
