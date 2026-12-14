package scan

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

func TestWriteJSONFileIsAtomicAndLeavesNoTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "metadata.json")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(path, map[string]string{"title": "A & B"}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "{\n  \"title\": \"A & B\"\n}\n" {
		t.Fatalf("content %q, err %v", got, err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o644 {
		t.Errorf("mode %v, want 0644", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("leftover files: %v", entries)
	}
	if err := writeJSONFile(filepath.Join(dir, "missing", "m.json"), 1); err == nil {
		t.Error("write into a missing directory succeeded")
	}
}

func TestWatchDirsSkipsIgnoreDirsAndContinuesPastFailures(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"a", "skipped", "skipped/inner", "b"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "skipped", ".ignore"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer fsw.Close()
	if err := watchDirs(fsw, root, root); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, p := range fsw.WatchList() {
		got[p] = true
	}
	for _, want := range []string{root, filepath.Join(root, "a"), filepath.Join(root, "b")} {
		if !got[want] {
			t.Errorf("%s not watched", want)
		}
	}
	if got[filepath.Join(root, "skipped")] || got[filepath.Join(root, "skipped", "inner")] {
		t.Errorf(".ignore folder watched: %v", got)
	}
	// A closed watcher fails every Add; the walk must still finish without error.
	_ = fsw.Close()
	if err := watchDirs(fsw, root, root); err != nil {
		t.Errorf("failed Add aborted the walk: %v", err)
	}
}

func TestWatcherDedupAndStaleTimer(t *testing.T) {
	prev := watcherPendingDelay
	watcherPendingDelay = time.Hour
	t.Cleanup(func() { watcherPendingDelay = prev })

	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	w := r.s.newWatcher(ctx)
	t.Cleanup(func() {
		w.mu.Lock()
		if lp := w.byLib["lib-1"]; lp != nil && lp.timer != nil {
			lp.timer.Stop()
		}
		w.mu.Unlock()
	})
	root := r.root
	w.libs["lib-1"] = watchedLibrary{id: "lib-1", name: "Books", folders: []watchedFolder{{id: "f1", path: root}}}

	w.mu.Lock()
	ok1 := w.addUpdate("lib-1", filepath.Join(root, "x.mp3"))
	dup := w.addUpdate("lib-1", filepath.Join(root, "x.mp3"))
	staleSeq := w.byLib["lib-1"].seq
	ok2 := w.addUpdate("lib-1", filepath.Join(root, "y.mp3"))
	lp := w.byLib["lib-1"]
	curSeq, timer := lp.seq, lp.timer
	nPending, nSet := len(lp.pending), len(lp.pendingSet)
	w.mu.Unlock()
	t.Cleanup(func() { w.stopTimer(timer) })
	if !ok1 || dup || !ok2 {
		t.Fatalf("addUpdate = %v %v %v, want true false true", ok1, dup, ok2)
	}
	if nPending != 2 || nSet != 2 {
		t.Fatalf("pending %d / set %d, want 2/2", nPending, nSet)
	}

	w.fire("lib-1", staleSeq) // the replaced timer must not flush the batch
	w.mu.Lock()
	n := len(w.byLib["lib-1"].pending)
	w.mu.Unlock()
	if n != 2 {
		t.Fatalf("stale fire flushed the batch (%d pending)", n)
	}

	w.fire("lib-1", curSeq)
	w.mu.Lock()
	after, waiting := w.byLib["lib-1"], len(w.waiting)
	w.mu.Unlock()
	if after != nil || waiting != 1 {
		t.Fatalf("after fire: byLib=%v waiting=%d", after, waiting)
	}
}
