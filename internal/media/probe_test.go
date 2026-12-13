package media

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestRunStartedNotifiesOnlyAfterStart(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FFMPEG_PATH", bin)
	started := 0
	if err := RunStarted(context.Background(), func() { started++ }); err != nil {
		t.Fatal(err)
	}
	if started != 1 {
		t.Fatalf("start callback count = %d, want 1", started)
	}
}

func TestRunStartedWaitDelayDoesNotLimitUncancelledCommand(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 1.2\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FFMPEG_PATH", bin)
	started := time.Now()
	if err := RunStarted(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed < commandWaitDelay {
		t.Fatalf("uncancelled command returned after %s, want it to run beyond WaitDelay %s", elapsed, commandWaitDelay)
	}
}

func TestRunStartedDoesNotNotifyWhenStartFails(t *testing.T) {
	t.Setenv("FFMPEG_PATH", filepath.Join(t.TempDir(), "missing-ffmpeg"))
	started := false
	err := RunStarted(context.Background(), func() { started = true })
	if err == nil {
		t.Fatal("RunStarted succeeded for a missing executable")
	}
	if started {
		t.Fatal("start callback ran for a missing executable")
	}
}

func TestResizeImageAtomicOnFailureAndDeduplicated(t *testing.T) {
	dir := t.TempDir()
	countFile := filepath.Join(dir, "count")
	bin := filepath.Join(dir, "ffmpeg")
	script := `#!/bin/sh
echo x >> ` + countFile + `
out=""
for arg in "$@"; do out="$arg"; done
printf "partial" > "$out"
sleep 0.2
printf "webpdata" > "$out"
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FFMPEG_PATH", bin)

	// 1. Concurrent identical requests share a single ffmpeg invocation.
	out := filepath.Join(dir, "cover.webp")
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = ResizeImage(context.Background(), "in.jpg", out, 400, -1)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d failed: %v", i, err)
		}
	}
	raw, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(raw); got != 2 { // "x\n" once
		t.Fatalf("ffmpeg invocation count bytes = %d, want 2 (1 call)", got)
	}
	body, err := os.ReadFile(out)
	if err != nil || string(body) != "webpdata" {
		t.Fatalf("output = %q, err=%v, want webpdata", body, err)
	}

	// 2. Cancelled resize leaves no poisoned output file and returns context.Canceled.
	cancelOut := filepath.Join(dir, "cancelled.webp")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(40*time.Millisecond, cancel)
	err = ResizeImage(ctx, "in.jpg", cancelOut, 400, -1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ResizeImage err = %v, want context.Canceled", err)
	}
	if _, statErr := os.Stat(cancelOut); !os.IsNotExist(statErr) {
		t.Fatalf("cancelled ResizeImage left poisoned output file: %v", statErr)
	}
}
