package testassert

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// RequireStatus fails the test immediately via t.Fatal if rec is nil or
// rec.Code != want.
func RequireStatus(t testing.TB, rec *httptest.ResponseRecorder, want int, msgAndArgs ...any) {
	t.Helper()
	if rec != nil && rec.Code == want {
		return
	}
	t.Fatal(formatStatusMismatch(rec, want, msgAndArgs...))
}

// CheckStatus records a nonfatal test error via t.Error if rec is nil or
// rec.Code != want.
func CheckStatus(t testing.TB, rec *httptest.ResponseRecorder, want int, msgAndArgs ...any) {
	t.Helper()
	if rec != nil && rec.Code == want {
		return
	}
	t.Error(formatStatusMismatch(rec, want, msgAndArgs...))
}

func formatStatusMismatch(rec *httptest.ResponseRecorder, want int, msgAndArgs ...any) string {
	var b strings.Builder
	if prefix := formatContext(msgAndArgs...); prefix != "" {
		b.WriteString(prefix)
		b.WriteString(": ")
	}
	if rec == nil {
		fmt.Fprintf(&b, "got <nil> recorder, want status %d", want)
		return b.String()
	}
	fmt.Fprintf(&b, "got status %d, want %d", rec.Code, want)
	if rec.Body != nil {
		if body := strings.TrimSpace(rec.Body.String()); body != "" {
			b.WriteString("; body: ")
			b.WriteString(body)
		}
	}
	return b.String()
}

func formatContext(msgAndArgs ...any) string {
	if len(msgAndArgs) == 0 {
		return ""
	}
	if len(msgAndArgs) == 1 {
		return fmt.Sprint(msgAndArgs[0])
	}
	if fmtStr, ok := msgAndArgs[0].(string); ok {
		return fmt.Sprintf(fmtStr, msgAndArgs[1:]...)
	}
	var b strings.Builder
	for i, arg := range msgAndArgs {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprint(&b, arg)
	}
	return b.String()
}
