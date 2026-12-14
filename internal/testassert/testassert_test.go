package testassert

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type spyTB struct {
	testing.TB
	helperCalled bool
	fatalArgs    []any
}

func (s *spyTB) Helper() {
	s.helperCalled = true
}

func (s *spyTB) Fatal(args ...any) {
	s.fatalArgs = append(s.fatalArgs, args...)
	runtime.Goexit()
}

func TestNoErrorNil(t *testing.T) {
	NoError(t, nil)

	spy := &spyTB{}
	continued := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		NoError(spy, nil)
		continued = true
	}()
	<-done

	if !spy.helperCalled {
		t.Fatal("expected Helper() to be called")
	}
	if len(spy.fatalArgs) != 0 {
		t.Fatalf("expected no Fatal calls, got %v", spy.fatalArgs)
	}
	if !continued {
		t.Fatal("expected execution to continue after NoError(spy, nil)")
	}
}

func TestNoErrorFatal(t *testing.T) {
	wantErr := errors.New("something failed")
	spy := &spyTB{}
	afterNoError := false
	done := make(chan struct{})

	go func() {
		defer close(done)
		NoError(spy, wantErr)
		afterNoError = true
	}()
	<-done

	if !spy.helperCalled {
		t.Fatal("expected Helper() to be called")
	}
	if afterNoError {
		t.Fatal("expected execution after NoError(spy, err) to be aborted")
	}
	if len(spy.fatalArgs) != 1 {
		t.Fatalf("expected 1 Fatal arg, got %v", spy.fatalArgs)
	}
	gotErr, ok := spy.fatalArgs[0].(error)
	if !ok || !errors.Is(gotErr, wantErr) {
		t.Fatalf("expected Fatal(%v), got %v", wantErr, spy.fatalArgs)
	}
}

func TestNoErrorHelperLineReporting(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestNoErrorHelperLineReportingSubprocess$")
	cmd.Env = append(os.Environ(), "TESTASSERT_SUBPROCESS=1")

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

	wantFailureLine := expectedLoc + " boom"
	if !strings.Contains(out, wantFailureLine) {
		t.Fatalf("expected failure output to contain %q, got:\n%s", wantFailureLine, out)
	}
	if strings.Contains(out, "testassert.go:") {
		t.Fatalf("expected failure output not to blame testassert.go, got:\n%s", out)
	}
	if strings.Contains(out, "UNREACHABLE_AFTER_NOERROR") {
		t.Fatalf("expected code after NoError not to execute, got:\n%s", out)
	}
}

func TestNoErrorHelperLineReportingSubprocess(t *testing.T) {
	if os.Getenv("TESTASSERT_SUBPROCESS") != "1" {
		return
	}
	_, file, line, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	t.Logf("EXPECTED=%s:%d:", filepath.Base(file), line+5)
	NoError(t, errors.New("boom"))
	t.Fatal("UNREACHABLE_AFTER_NOERROR")
}
