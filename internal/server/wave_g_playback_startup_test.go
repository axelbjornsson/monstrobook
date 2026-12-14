package server

import (
	"os"
	"path/filepath"
	"testing"

	"monstrobook/internal/config"
	"monstrobook/internal/testassert"
)

// Playback stream cleanup belongs to process startup, matching Server.init
// (PlaybackSessionManager.js:461-483), rather than Handler construction or a
// restore/runtime rebuild. A process restart has no in-memory sessions, so a
// UUID stream directory is orphaned; unrelated names are retained.
func TestManagerStartupRemovesOrphanPlaybackStreams(t *testing.T) {
	root := t.TempDir()
	cfg := config.Config{
		ConfigPath:   filepath.Join(root, "config"),
		MetadataPath: filepath.Join(root, "metadata"),
		JWTSecret:    "startup-cleanup-test-secret",
	}
	streams := cfg.Dirs().Streams
	orphan := filepath.Join(streams, "550e8400-e29b-41d4-a716-446655440000")
	unrelated := filepath.Join(streams, "not-a-session")
	for _, dir := range []string{orphan, unrelated} {
		testassert.NoError(t, os.MkdirAll(dir, 0700))
		testassert.NoError(t, os.WriteFile(filepath.Join(dir, "marker"), []byte("x"), 0600))
	}
	db, err := OpenDatabase(cfg)
	testassert.NoError(t, err)
	if err := insertTestRoot(db, cfg, "stream-cleanup", "password"); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	manager, err := NewManager(db, cfg)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	defer manager.Close()
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan playback stream directory remains after startup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unrelated, "marker")); err != nil {
		t.Fatalf("non-UUID stream directory was removed: %v", err)
	}
}
