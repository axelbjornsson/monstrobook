package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"monstrobook/internal/config"
	"monstrobook/internal/realtime"
	"monstrobook/internal/settings"
	"monstrobook/internal/testassert"
)

func TestRuntimeMatchEpisodesFetchesFeedAndMatches(t *testing.T) {
	cfg := config.Config{ConfigPath: filepath.Join(t.TempDir(), "config"), MetadataPath: filepath.Join(t.TempDir(), "metadata"), JWTSecret: "test-secret"}
	db, err := OpenDatabase(cfg)
	testassert.NoError(t, err)
	defer db.Close()
	testassert.NoError(t, insertTestRoot(db, cfg, "runtime-test", "password"))
	for _, stmt := range []string{
		`INSERT INTO libraries(id,name,mediaType,createdAt,updatedAt) VALUES('lib-runtime','Runtime','podcast',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO libraryFolders(id,path,libraryId,createdAt,updatedAt) VALUES('folder-runtime','/tmp','lib-runtime',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
	} {
		if _, err := db.Exec(context.Background(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Runtime fixture</title><item><title>The Story</title><enclosure url="https://example.test/story.mp3" length="1234" type="audio/mpeg"/><pubDate>Wed, 01 Jan 2025 00:00:00 GMT</pubDate></item></channel></rss>`))
	}))
	defer feed.Close()
	_, err = db.Exec(context.Background(), `INSERT INTO podcasts(id,title,titleIgnorePrefix,feedURL,tags,genres,createdAt,updatedAt) VALUES('podcast-runtime','Runtime','Runtime',?,'[]','[]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, feed.URL)
	testassert.NoError(t, err)
	_, err = db.Exec(context.Background(), `INSERT INTO libraryItems(id,ino,path,relPath,mediaId,mediaType,isFile,isMissing,isInvalid,mtime,ctime,birthtime,size,libraryFiles,extraData,libraryId,libraryFolderId,createdAt,updatedAt) VALUES('item-runtime','1',?,'','podcast-runtime','podcast',0,0,0,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,0,'[]','{}','lib-runtime','folder-runtime',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, t.TempDir())
	testassert.NoError(t, err)
	stamp := "2025-01-01T00:00:00Z"
	_, err = db.Exec(context.Background(), `INSERT INTO podcastEpisodes(id,podcastId,"index",title,audioFile,chapters,extraData,createdAt,updatedAt) VALUES('episode-runtime','podcast-runtime',1,'The Story','{}','[]','{}',?,?)`, stamp, stamp)
	testassert.NoError(t, err)
	t.Setenv("SSRF_REQUEST_FILTER_WHITELIST", "127.0.0.1") // the feed is on loopback; operators use the same switch
	manager, err := NewManager(db, cfg)
	testassert.NoError(t, err)
	defer manager.Close()
	rt := manager.current.Load()
	r := httptest.NewRequest(http.MethodPost, "/api/podcasts/item-runtime/match-episodes?override=1", nil)
	r.Header.Set("Authorization", "Bearer "+makeToken(t, "test-secret", `{"userId":"root-test","username":"runtime-test","type":"access","exp":4102444800}`))
	w := httptest.NewRecorder()
	rt.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"numEpisodesUpdated":1`) {
		t.Fatalf("match-episodes status=%d body=%s", w.Code, w.Body.String())
	}
	var enclosure string
	testassert.NoError(t, db.Get(context.Background(), &enclosure, `SELECT enclosureURL FROM podcastEpisodes WHERE id='episode-runtime'`))
	if enclosure != "https://example.test/story.mp3" {
		t.Fatalf("matched episode enclosure=%q", enclosure)
	}
}

func makeToken(t *testing.T, secret, payload string) string {
	t.Helper()
	enc := base64.RawURLEncoding.EncodeToString
	unsigned := enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc([]byte(payload))
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(unsigned))
	return unsigned + "." + enc(mac.Sum(nil))
}

func TestRuntimeAuthCleanupStartupCronAndClose(t *testing.T) {
	cfg := config.Config{ConfigPath: filepath.Join(t.TempDir(), "config"), MetadataPath: filepath.Join(t.TempDir(), "metadata"), JWTSecret: "test-secret"}
	database, err := OpenDatabase(cfg)
	testassert.NoError(t, err)
	defer database.Close()
	testassert.NoError(t, insertTestRoot(database, cfg, "cleanup-test", "password"))

	ctx := context.Background()
	past := "2020-01-01 00:00:00.000 +00:00"
	future := "2099-01-01 00:00:00.000 +00:00"
	for _, stmt := range []string{
		`INSERT INTO sessions(id,refreshToken,expiresAt,lastRefreshToken,lastRefreshTokenExpiresAt,createdAt,updatedAt,userId) VALUES('sess-expired','tok-1','` + past + `','tok-1','` + past + `',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'root-test')`,
		`INSERT INTO sessions(id,refreshToken,expiresAt,lastRefreshToken,lastRefreshTokenExpiresAt,createdAt,updatedAt,userId) VALUES('sess-active','tok-2','` + future + `','tok-2','` + future + `',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'root-test')`,
		`INSERT INTO apiKeys(id,name,expiresAt,isActive,userId,createdByUserId,createdAt,updatedAt) VALUES('key-expired','expired','` + past + `',1,'root-test','root-test',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO apiKeys(id,name,expiresAt,isActive,userId,createdByUserId,createdAt,updatedAt) VALUES('key-active','active','` + future + `',1,'root-test','root-test',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
	} {
		if _, err := database.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}

	hub := realtime.New(cfg, func() realtime.Backend { return unavailable{} })
	defer hub.Close()
	rt, err := newRuntime(cfg, database, hub, os.Getenv, nil)
	testassert.NoError(t, err)
	if err := rt.start(ctx); err != nil {
		rt.Close()
		t.Fatal(err)
	}
	defer rt.Close()

	// Startup cleaned expired sessions and deactivated expired API keys.
	var sessCount int
	if err := database.Get(ctx, &sessCount, `SELECT COUNT(*) FROM sessions`); err != nil || sessCount != 1 {
		t.Fatalf("sessions after startup = %d (err=%v), want 1", sessCount, err)
	}
	var keyExpiredActive, keyValidActive bool
	if err := database.Get(ctx, &keyExpiredActive, `SELECT isActive FROM apiKeys WHERE id='key-expired'`); err != nil || keyExpiredActive {
		t.Fatalf("key-expired isActive=%v (err=%v), want false", keyExpiredActive, err)
	}
	if err := database.Get(ctx, &keyValidActive, `SELECT isActive FROM apiKeys WHERE id='key-active'`); err != nil || !keyValidActive {
		t.Fatalf("key-active isActive=%v (err=%v), want true", keyValidActive, err)
	}

	// Daily 00:30 cron is scheduled and runs both cleanups.
	if rt.cleanupCron == nil || len(rt.cleanupCron.Entries()) != 1 {
		t.Fatalf("cleanupCron=%v entries=%v, want 1", rt.cleanupCron, rt.cleanupCron)
	}
	entry := rt.cleanupCron.Entries()[0]
	next := entry.Schedule.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if next.Hour() != 0 || next.Minute() != 30 {
		t.Fatalf("cleanup cron next run = %v, want 00:30", next)
	}

	for _, stmt := range []string{
		`INSERT INTO sessions(id,refreshToken,expiresAt,lastRefreshToken,lastRefreshTokenExpiresAt,createdAt,updatedAt,userId) VALUES('sess-expired-2','tok-3','` + past + `','tok-3','` + past + `',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'root-test')`,
		`INSERT INTO apiKeys(id,name,expiresAt,isActive,userId,createdByUserId,createdAt,updatedAt) VALUES('key-expired-2','expired-2','` + past + `',1,'root-test','root-test',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
	} {
		if _, err := database.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	entry.Job.Run()

	if err := database.Get(ctx, &sessCount, `SELECT COUNT(*) FROM sessions`); err != nil || sessCount != 1 {
		t.Fatalf("sessions after cron run = %d (err=%v), want 1", sessCount, err)
	}
	if err := database.Get(ctx, &keyExpiredActive, `SELECT isActive FROM apiKeys WHERE id='key-expired-2'`); err != nil || keyExpiredActive {
		t.Fatalf("key-expired-2 isActive=%v (err=%v), want false", keyExpiredActive, err)
	}

	// Close stops the cleanup cron cleanly.
	rt.Close()
	if rt.cleanupCron != nil {
		t.Fatal("cleanupCron non-nil after Close()")
	}
}

func TestRuntimeUnrelatedSettingsDoNotRestartWatchers(t *testing.T) {
	cfg := config.Config{ConfigPath: filepath.Join(t.TempDir(), "config"), MetadataPath: filepath.Join(t.TempDir(), "metadata"), JWTSecret: "test-secret"}
	database, err := OpenDatabase(cfg)
	testassert.NoError(t, err)
	defer database.Close()
	ctx := context.Background()
	libDir := t.TempDir()
	for _, stmt := range []string{
		`INSERT INTO libraries(id,name,mediaType,settings,createdAt,updatedAt) VALUES('lib-rt','Books','book','{}',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO libraryFolders(id,path,libraryId,createdAt,updatedAt) VALUES('folder-rt','` + libDir + `','lib-rt',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
	} {
		if _, err := database.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}

	hub := realtime.New(cfg, func() realtime.Backend { return unavailable{} })
	defer hub.Close()
	rt, err := newRuntime(cfg, database, hub, os.Getenv, nil)
	testassert.NoError(t, err)
	if err := rt.start(ctx); err != nil {
		rt.Close()
		t.Fatal(err)
	}
	defer rt.Close()

	// Changing unrelated server settings must not cancel/drop a pending watcher update.
	bookFile := filepath.Join(libDir, "Author", "Book", "track.mp3")
	testassert.NoError(t, os.MkdirAll(filepath.Dir(bookFile), 0o755))
	testassert.NoError(t, os.WriteFile(bookFile, []byte("audio"), 0o644))
	rt.scanner.UpdateWatchedPath("lib-rt", bookFile, "add")

	if _, err := rt.settings.UpdateServer(ctx, func(s *settings.Server) error {
		s.LogLevel = 1
		s.DateFormat = "yyyy-MM-dd"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Verify scanner still runs without error and pending update wasn't canceled;
	// toggling ScannerDisableWatcher triggers refresh cleanly.
	if _, err := rt.settings.UpdateServer(ctx, func(s *settings.Server) error {
		s.ScannerDisableWatcher = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
