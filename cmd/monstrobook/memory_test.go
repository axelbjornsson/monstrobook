package main

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMemoryDiagnosticsWritesProtectedSnapshotsAndProfiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(memoryDiagnosticsEnv, dir)
	diagnostics, err := startMemoryDiagnostics()
	if err != nil {
		t.Fatal(err)
	}
	diagnostics.Snapshot("ready")
	diagnostics.Start()
	time.Sleep(15 * time.Millisecond)
	diagnostics.Close()

	for _, name := range []string{"samples.ndjson", "startup-heap.pprof", "startup-allocs.pprof", "shutdown-heap.pprof", "shutdown-allocs.pprof"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Errorf("stat %s: %v", name, err)
			continue
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s permissions = %04o, want 0600", name, info.Mode().Perm())
		}
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Errorf("directory permissions = %04o, want 0700", info.Mode().Perm())
	}

	file, err := os.Open(filepath.Join(dir, "samples.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	stages := map[string]bool{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var snapshot memorySnapshot
		if err := json.Unmarshal(scanner.Bytes(), &snapshot); err != nil {
			t.Fatalf("decode snapshot: %v", err)
		}
		stages[snapshot.Stage] = true
		if len(snapshot.Metrics) == 0 {
			t.Errorf("%s snapshot has no runtime metrics", snapshot.Stage)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"startup", "ready", "shutdown"} {
		if !stages[stage] {
			t.Errorf("missing %q snapshot", stage)
		}
	}
}

func TestMemoryDiagnosticsDisabledWithoutDirectory(t *testing.T) {
	t.Setenv(memoryDiagnosticsEnv, " ")
	diagnostics, err := startMemoryDiagnostics()
	if err != nil || diagnostics != nil {
		t.Fatalf("startMemoryDiagnostics() = %v, %v; want nil, nil", diagnostics, err)
	}
}
