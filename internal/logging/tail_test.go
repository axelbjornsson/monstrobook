package logging

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadTailBoundsBackingArrayAndPreservesOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daily.txt")
	var b strings.Builder
	total := ringSize + 250
	for i := range total {
		fmt.Fprintf(&b, `{"timestamp":"t","source":"s:1","message":"m-%d","levelName":"INFO","level":2}`+"\n", i)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	got := loadTail(path)
	if len(got) != ringSize {
		t.Fatalf("len = %d, want %d", len(got), ringSize)
	}
	if cap(got) != ringSize {
		t.Errorf("cap = %d, want %d (must not retain full-file backing array)", cap(got), ringSize)
	}
	if got[0].Message != "m-250" || got[len(got)-1].Message != fmt.Sprintf("m-%d", total-1) {
		t.Errorf("order mismatch: first=%q last=%q", got[0].Message, got[len(got)-1].Message)
	}
}

func TestMidnightRolloverReleasesOldRingBackingArray(t *testing.T) {
	l, log, _, _, clock := newTestLogger(t)
	dir := t.TempDir()
	if err := l.OpenFiles(dir, 7); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		log.Info("day one")
	}
	clock.Set(time.Date(2026, 3, 5, 0, 0, 1, 0, time.Local))
	log.Info("day two")
	l.mu.Lock()
	ringLen, ringCap := len(l.ring), cap(l.ring)
	l.mu.Unlock()
	if ringLen != 1 || ringCap != 1 {
		t.Fatalf("after rollover len=%d cap=%d, want 1/1", ringLen, ringCap)
	}
}
