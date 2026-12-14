package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/config"
	"monstrobook/internal/db"
	"monstrobook/internal/db/dbtest"
	"monstrobook/internal/settings"
	"monstrobook/internal/testassert"
	"monstrobook/internal/version"
)

const rootID = "c2eedd44-2b7f-44cf-a18f-2687b798c386"

type env struct {
	t        *testing.T
	h        *Handler
	store    *settings.Store
	mux      *http.ServeMux
	cfg      config.Config
	dir      string
	notified []string
	payloads []map[string]any
	emitted  []string
	staged   []string
}

// newEnv builds a handler over a copy of the fixture database with seeded
// item and author metadata folders.
func newEnv(t *testing.T, notifyErr error) *env {
	t.Helper()
	d := dbtest.Fixture(t)
	var dbFile string
	testassert.NoError(t, d.Get(t.Context(), &dbFile, "SELECT file FROM pragma_database_list WHERE name = 'main'"))
	root := t.TempDir()
	e := &env{t: t, mux: http.NewServeMux(), dir: filepath.Join(root, "backups")}
	e.cfg = config.Config{ConfigPath: filepath.Dir(dbFile), MetadataPath: filepath.Join(root, "metadata")}
	for path, data := range map[string]string{
		filepath.Join(e.cfg.Dirs().Items, "book1", "metadata.json"):     `{"id":"book1"}`,
		filepath.Join(e.cfg.Dirs().Authors, "author1", "metadata.json"): `{"id":"author1"}`,
	} {
		testassert.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		testassert.NoError(t, os.WriteFile(path, []byte(data), 0o600))
	}
	var err error
	if e.store, err = settings.NewStore(t.Context(), d, func(string) string { return "" }, e.cfg.Dirs().Backups); err != nil {
		t.Fatal(err)
	}
	e.setServer(func(s *settings.Server) { s.BackupPath = e.dir })
	notify := func(_ context.Context, event string, data map[string]any) error {
		e.notified, e.payloads = append(e.notified, event), append(e.payloads, data)
		return notifyErr
	}
	restore := func(_ context.Context, dbTemp, items, authors string) error {
		item, _ := os.ReadFile(filepath.Join(items, "book1", "metadata.json"))
		author, _ := os.ReadFile(filepath.Join(authors, "author1", "metadata.json"))
		_, statErr := os.Stat(dbTemp)
		e.staged = append(e.staged, fmt.Sprintf("%v %s %s", statErr == nil, item, author))
		return nil
	}
	e.h, err = New(e.store, e.cfg, func(string) string { return "" }, func(audience, event string, _ any) { e.emitted = append(e.emitted, audience+" "+event) }, notify, restore)
	testassert.NoError(t, err)
	t.Cleanup(e.h.Close)
	e.h.Routes(e.mux)
	return e
}

func (e *env) setServer(fn func(*settings.Server)) {
	e.t.Helper()
	if _, err := e.store.UpdateServer(e.t.Context(), func(s *settings.Server) error { fn(s); return nil }); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) do(admin bool, r *http.Request) *httptest.ResponseRecorder {
	e.t.Helper()
	userType := "user"
	if admin {
		userType = "admin"
	}
	r = r.WithContext(auth.WithUser(r.Context(), auth.NewPrincipal(db.User{ID: rootID, Type: &userType, IsActive: true})))
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, r)
	return w
}

// zipOf builds an archive from entries in order; a "->" data prefix makes a symlink.
func zipOf(t *testing.T, entries ...[2]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, entry := range entries {
		header := &zip.FileHeader{Name: entry[0]}
		header.SetMode(0o600)
		data := entry[1]
		if strings.HasPrefix(data, "->") {
			header.SetMode(os.ModeSymlink | 0o777)
			data = data[2:]
		}
		w, err := zw.CreateHeader(header)
		testassert.NoError(t, err)
		_, _ = w.Write([]byte(data))
	}
	testassert.NoError(t, zw.Close())
	return buf.Bytes()
}

func upload(t *testing.T, filename string, data []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", filename)
	testassert.NoError(t, err)
	_, _ = part.Write(data)
	_ = mw.Close()
	r := httptest.NewRequest("POST", "/api/backups/upload", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func TestCreateWritesPinnedArchiveLayout(t *testing.T) {
	e := newEnv(t, errors.New("delivery failure must not fail the backup"))
	b, err := e.h.Create(t.Context())
	testassert.NoError(t, err)
	if b.ServerVersion != version.Server || b.Key == nil || *b.Key != "sqlite" || b.FileSize == 0 || b.FullPath != filepath.Join(e.dir, b.ID+".audiobookshelf") {
		t.Fatalf("backup %+v", b)
	}
	zr, err := zip.OpenReader(b.FullPath)
	testassert.NoError(t, err)
	defer zr.Close()
	entries := map[string]bool{}
	for _, f := range zr.File {
		entries[f.Name] = true
	}
	for _, name := range []string{"absdatabase.sqlite", "details", "metadata-items/book1/", "metadata-items/book1/metadata.json", "metadata-authors/author1/metadata.json"} {
		if !entries[name] {
			t.Errorf("missing archive entry %q", name)
		}
	}
	if head := make([]byte, 6); func() bool {
		f, _ := zr.Open("absdatabase.sqlite")
		defer f.Close()
		_, _ = f.Read(head)
		return string(head) != "SQLite"
	}() {
		t.Errorf("database entry is not SQLite: %q", head)
	}
	if loaded, err := readBackup(b.FullPath); err != nil || loaded.ID != b.ID || loaded.CreatedAt != b.CreatedAt {
		t.Fatalf("details did not round trip: %+v %v", loaded, err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(e.cfg.ConfigPath, "absdatabase.2*.sqlite"))
	if len(leftovers) != 0 {
		t.Errorf("snapshot left behind: %v", leftovers)
	}
	// Completion is notified after the backup is indexed, with the Apprise template variables.
	sent := e.payloads[0]
	if !reflect.DeepEqual(e.notified, []string{"onBackupCompleted"}) || sent["backupCount"] != 1 || sent["backupPath"] != b.FullPath ||
		sent["completionTime"] != b.CreatedAt || sent["backupSize"] != b.FileSize || sent["removedOldest"] != "false" {
		t.Fatalf("notification %v %v", e.notified, sent)
	}
}

func TestRetentionMaxSizeAndFailure(t *testing.T) {
	e := newEnv(t, nil)
	e.setServer(func(s *settings.Server) { s.BackupsToKeep = 1 })
	for _, id := range []string{"old1", "old2"} {
		testassert.RequireStatus(t,
			e.do(true, upload(t, id+".audiobookshelf", zipOf(t, [2]string{"absdatabase.sqlite", "x"}, [2]string{"details", id + "\nsqlite\n1000\n2.37.2"}))),
			200, "upload %s", id)
	}
	if _, err := e.h.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(e.dir); len(entries) != 1 || len(e.h.list()) != 1 {
		t.Fatalf("%d files, %d indexed; want the retention limit of 1", len(entries), len(e.h.list()))
	}
	if last := e.payloads[len(e.payloads)-1]; last["removedOldest"] != true || last["backupCount"] != 1 {
		t.Fatalf("payload %v", last)
	}
	e.setServer(func(s *settings.Server) { s.MaxBackupSize = 1e-9 }) // one byte
	b, err := e.h.Create(t.Context())
	if err == nil || b.ID != "" || e.notified[len(e.notified)-1] != "onBackupFailed" || e.payloads[len(e.payloads)-1]["errorMsg"] != err.Error() {
		t.Fatalf("Create = %+v, %v; notified %v", b, err, e.notified)
	}
}

func TestReadBackupRequiresDatabaseAndDetails(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string][]byte{
		"nodb":      zipOf(t, [2]string{"details", "id\nsqlite\n123\n2.37.2"}),
		"nodetails": zipOf(t, [2]string{"absdatabase.sqlite", "x"}),
		"old":       zipOf(t, [2]string{"absdatabase.sqlite", "x"}, [2]string{"details", "id\nsqlite\n123"}),
		"notzip":    []byte("nope"),
	} {
		path := filepath.Join(dir, name+".audiobookshelf")
		testassert.NoError(t, os.WriteFile(path, data, 0o600))
		if _, err := readBackup(path); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRoutesAdminOnlyAndMissingBackup(t *testing.T) {
	e := newEnv(t, nil)
	for _, route := range []string{"GET /api/backups", "POST /api/backups", "POST /api/backups/upload", "PATCH /api/backups/path", "GET /api/backups/x/download", "GET /api/backups/x/apply", "DELETE /api/backups/x"} {
		method, path, _ := strings.Cut(route, " ")
		testassert.CheckStatus(t,
			e.do(false, httptest.NewRequest(method, path, strings.NewReader("{}"))),
			403, "%s as user", route)
	}
	for _, route := range []string{"GET /api/backups/x/download", "GET /api/backups/x/apply", "DELETE /api/backups/x"} {
		method, path, _ := strings.Cut(route, " ")
		testassert.CheckStatus(t, e.do(true, httptest.NewRequest(method, path, nil)), 404, "%s", route)
	}
}

func TestUploadRejections(t *testing.T) {
	e := newEnv(t, nil)
	good := zipOf(t, [2]string{"absdatabase.sqlite", "x"}, [2]string{"details", "up\nsqlite\n1000\n2.37.2"})
	for name, c := range map[string]struct {
		file   string
		data   []byte
		status int
	}{
		"wrong extension": {"x.zip", good, 500},
		"not a zip":       {"x.audiobookshelf", []byte("nope"), 400},
		"no database":     {"x.audiobookshelf", zipOf(t, [2]string{"details", "a\nb\nc\nd"}), 400},
		"good":            {"../../up.audiobookshelf", good, 200},
	} {
		testassert.CheckStatus(t, e.do(true, upload(t, c.file, c.data)), c.status, "%s", name)
	}
	entries, _ := os.ReadDir(e.dir)
	if len(entries) != 1 || entries[0].Name() != "up.audiobookshelf" {
		t.Fatalf("backup folder holds %v, want only up.audiobookshelf", entries)
	}
	if w := e.do(true, httptest.NewRequest("GET", "/api/backups/up/download", nil)); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), good) {
		t.Fatalf("download: %d", w.Code)
	}
	badJSON := httptest.NewRequest("POST", "/api/backups/upload", strings.NewReader("{bad"))
	badJSON.Header.Set("Content-Type", "application/json")
	testassert.RequireStatus(t, e.do(true, badJSON), 400, "non-multipart upload")
}

func TestUpdatePathAndSettingsFollowing(t *testing.T) {
	e := newEnv(t, nil)
	moved := filepath.Join(t.TempDir(), "moved")
	w := e.do(true, httptest.NewRequest("PATCH", "/api/backups/path", strings.NewReader(`{"path":"`+moved+`"}`)))
	if w.Code != 200 || w.Body.String() != "OK" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("status=%d ct=%q body=%q", w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
	if got := e.store.Server().BackupPath; got != moved || e.h.folder() != moved {
		t.Fatalf("stored %q, in use %q", got, e.h.folder())
	}
	if w := e.do(true, httptest.NewRequest("PATCH", "/api/backups/path", strings.NewReader(`{"path":"`+moved+`"}`))); w.Body.String() != "Backup path unchanged" {
		t.Fatalf("same path answered %q", w.Body)
	}
	for _, body := range []string{`{"path":" "}`, `x`, `{"path":"/dev/null/x"}`} {
		testassert.CheckStatus(t,
			e.do(true, httptest.NewRequest("PATCH", "/api/backups/path", strings.NewReader(body))),
			400, "%s", body)
	}
	// A schedule change restarts the cron; an invalid one leaves automatic backups off.
	e.setServer(func(s *settings.Server) { s.BackupSchedule = "*/5 * * * *" })
	if e.h.cron == nil {
		t.Fatal("schedule not started")
	}
	e.setServer(func(s *settings.Server) { s.BackupSchedule = "not a cron" })
	if e.h.cron != nil {
		t.Fatal("an invalid schedule started a cron")
	}
}

func TestApplyStagesAndRejectsHostileArchives(t *testing.T) {
	e := newEnv(t, nil)
	valid := zipOf(t, [2]string{"absdatabase.sqlite", "SQLite fixture"}, [2]string{"metadata-items/book1/metadata.json", "item metadata"},
		[2]string{"metadata-authors/author1/metadata.json", "author metadata"}, [2]string{"details", "fixture-id\nsqlite\n1000\n2.37.2"})
	hostile := func(id, name, data string) []byte {
		return zipOf(t, [2]string{"absdatabase.sqlite", "x"}, [2]string{name, data}, [2]string{"details", id + "\nsqlite\n2000\n2.37.2"})
	}
	for id, data := range map[string][]byte{
		"fixture-id": valid,
		"traversal":  hostile("traversal", "metadata-items/../../escape", "x"),
		"symlink":    hostile("symlink", "metadata-authors/a/link", "->/etc/passwd"),
	} {
		testassert.RequireStatus(t, e.do(true, upload(t, id+".audiobookshelf", data)), 200, "upload %s", id)
	}
	testassert.RequireStatus(t, e.do(true, httptest.NewRequest("GET", "/api/backups/fixture-id/apply", nil)), 200, "apply")
	if !reflect.DeepEqual(e.staged, []string{"true item metadata author metadata"}) || !reflect.DeepEqual(e.emitted, []string{"* backup_applied"}) {
		t.Fatalf("staged %v, events %v", e.staged, e.emitted)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(e.cfg.ConfigPath, "absdatabase-*.sqlite")); len(leftovers) != 0 {
		t.Errorf("extracted database left behind: %v", leftovers)
	}
	for _, id := range []string{"traversal", "symlink"} {
		testassert.CheckStatus(t, e.do(true, httptest.NewRequest("GET", "/api/backups/"+id+"/apply", nil)), 400, "%s", id)
	}
	if len(e.staged) != 1 {
		t.Errorf("a hostile archive reached the restore hook: %v", e.staged)
	}
}

func TestApplyRejectsZipBombsAndOversizedDetails(t *testing.T) {
	e := newEnv(t, nil)
	// Oversized details entry (> 1 MiB) is rejected by readBackup.
	bigDetails := zipOf(t, [2]string{"absdatabase.sqlite", "x"}, [2]string{"details", strings.Repeat("a", (1<<20)+10)})
	testassert.RequireStatus(t,
		e.do(true, upload(t, "big-details.audiobookshelf", bigDetails)),
		400, "oversized details upload")

	// Extraction limit enforced against actual decompressed bytes across metadata and DB.
	e.h.maxExtractBytes = 64
	oversizedMeta := zipOf(t,
		[2]string{"absdatabase.sqlite", "SQLite"},
		[2]string{"metadata-items/book1/metadata.json", strings.Repeat("m", 100)},
		[2]string{"details", "bomb-meta\nsqlite\n1000\n2.37.2"},
	)
	testassert.RequireStatus(t, e.do(true, upload(t, "bomb-meta.audiobookshelf", oversizedMeta)), 200, "upload bomb-meta")
	testassert.RequireStatus(t,
		e.do(true, httptest.NewRequest("GET", "/api/backups/bomb-meta/apply", nil)),
		400, "apply bomb-meta")

	oversizedDB := zipOf(t,
		[2]string{"absdatabase.sqlite", strings.Repeat("d", 100)},
		[2]string{"details", "bomb-db\nsqlite\n1000\n2.37.2"},
	)
	testassert.RequireStatus(t, e.do(true, upload(t, "bomb-db.audiobookshelf", oversizedDB)), 200, "upload bomb-db")
	testassert.RequireStatus(t,
		e.do(true, httptest.NewRequest("GET", "/api/backups/bomb-db/apply", nil)),
		400, "apply bomb-db")
}

func TestClosePreventsConfigureRestartAndCreateSerializes(t *testing.T) {
	e := newEnv(t, nil)

	// Concurrent Create() calls serialize cleanly without leaving snapshot files behind.
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := e.h.Create(context.Background())
			errs <- err
		}()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent Create failed: %v", err)
		}
	}
	if leftovers, _ := filepath.Glob(filepath.Join(e.cfg.ConfigPath, "absdatabase.2*.sqlite")); len(leftovers) != 0 {
		t.Errorf("snapshot left behind: %v", leftovers)
	}

	// OnChange / configure after Close() must not restart the cron schedule.
	e.h.Close()
	e.setServer(func(s *settings.Server) { s.BackupSchedule = "*/5 * * * *" })
	e.h.mu.Lock()
	c := e.h.cron
	e.h.mu.Unlock()
	if c != nil {
		t.Fatal("configure restarted cron after Close()")
	}
}

func TestWriteArchiveStreamingMaxBytes(t *testing.T) {
	dir := t.TempDir()
	snapshot := filepath.Join(dir, "absdatabase.sqlite")
	payload := make([]byte, 256<<10)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	testassert.NoError(t, os.WriteFile(snapshot, payload, 0o600))
	out := filepath.Join(dir, "too-big.audiobookshelf")
	b := Backup{ID: "too-big", Key: ptr("sqlite"), FullPath: out, CreatedAt: 1000, ServerVersion: version.Server}

	err := writeArchive(t.Context(), b, snapshot, filepath.Join(dir, "items"), filepath.Join(dir, "authors"), 1024)
	if !errors.Is(err, errBackupTooLarge) {
		t.Fatalf("writeArchive(maxBytes=1024) = %v, want errBackupTooLarge", err)
	}
	if _, statErr := os.Stat(out); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("partial archive still exists: stat err = %v", statErr)
	}

	okOut := filepath.Join(dir, "unlimited.audiobookshelf")
	b.FullPath = okOut
	if err := writeArchive(t.Context(), b, snapshot, filepath.Join(dir, "items"), filepath.Join(dir, "authors"), 0); err != nil {
		t.Fatalf("writeArchive(maxBytes=0) = %v", err)
	}
	if _, statErr := os.Stat(okOut); statErr != nil {
		t.Fatalf("unlimited archive missing: %v", statErr)
	}
}

func TestConcurrentConfigureAndSundaySchedule(t *testing.T) {
	e := newEnv(t, nil)

	// Sunday 7 schedule is accepted by backup's cronspec scheduler.
	e.setServer(func(s *settings.Server) { s.BackupSchedule = "0 3 * * 7" })
	e.h.mu.Lock()
	c := e.h.cron
	e.h.mu.Unlock()
	if c == nil {
		t.Fatal("Sunday 7 backup schedule was not started")
	}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			sched := settings.BackupSchedule("*/5 * * * *")
			if n%3 == 0 {
				sched = ""
			}
			if err := e.h.configure(settings.Server{BackupPath: e.dir, BackupSchedule: sched}); err != nil {
				t.Errorf("configure %d: %v", n, err)
			}
		}(i)
	}
	wg.Wait()

	e.h.Close()
	e.h.mu.Lock()
	afterClose := e.h.cron
	e.h.mu.Unlock()
	if afterClose != nil {
		t.Fatal("cron non-nil after Close()")
	}
}

func TestUpdatePathOverrideAndRevertWithEnv(t *testing.T) {
	d := dbtest.Fixture(t)
	root := t.TempDir()
	envPath := filepath.Join(root, "env-backups")
	moved := filepath.Join(root, "moved-backups")
	cfg := config.Config{ConfigPath: root, MetadataPath: filepath.Join(root, "metadata")}
	getenv := func(key string) string {
		if key == "BACKUP_PATH" {
			return envPath
		}
		return ""
	}
	store, err := settings.NewStore(t.Context(), d, getenv, cfg.Dirs().Backups)
	testassert.NoError(t, err)
	h, err := New(store, cfg, getenv, nil, nil, nil)
	testassert.NoError(t, err)
	t.Cleanup(h.Close)
	mux := http.NewServeMux()
	h.Routes(mux)

	doAdmin := func(method, target, body string) *httptest.ResponseRecorder {
		t.Helper()
		adminType := "admin"
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		r = r.WithContext(auth.WithUser(r.Context(), auth.NewPrincipal(db.User{ID: rootID, Type: &adminType, IsActive: true})))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}

	getLocation := func() (string, bool) {
		t.Helper()
		w := doAdmin("GET", "/api/backups", "")
		testassert.RequireStatus(t, w, 200, "GET /api/backups")
		var out struct {
			BackupLocation   string `json:"backupLocation"`
			BackupPathEnvSet bool   `json:"backupPathEnvSet"`
		}
		testassert.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out.BackupLocation, out.BackupPathEnvSet
	}

	if loc, envSet := getLocation(); loc != envPath || !envSet {
		t.Fatalf("initial GET /api/backups = (%q, %v), want (%q, true)", loc, envSet, envPath)
	}

	testassert.RequireStatus(t,
		doAdmin("PATCH", "/api/backups/path", `{"path":"`+moved+`"}`),
		200, "override PATCH /api/backups/path")
	if loc, envSet := getLocation(); loc != moved || !envSet {
		t.Fatalf("overridden GET /api/backups = (%q, %v), want (%q, true)", loc, envSet, moved)
	}

	testassert.RequireStatus(t,
		doAdmin("PATCH", "/api/backups/path", `{"path":"`+envPath+`"}`),
		200, "revert PATCH /api/backups/path")
	if loc, envSet := getLocation(); loc != envPath || !envSet {
		t.Fatalf("reverted GET /api/backups = (%q, %v), want (%q, true)", loc, envSet, envPath)
	}
}

func TestConfigureSkipsUnchangedFolderAndSchedule(t *testing.T) {
	e := newEnv(t, nil)
	e.setServer(func(s *settings.Server) { s.BackupSchedule = "*/5 * * * *" })
	e.h.mu.Lock()
	c := e.h.cron
	e.h.mu.Unlock()
	if c == nil {
		t.Fatal("schedule not started")
	}
	// A file that reload would index must stay unindexed while neither the
	// folder nor the schedule changes.
	data := zipOf(t, [2]string{"absdatabase.sqlite", "x"}, [2]string{"details", "late\nsqlite\n1000\n2.37.2"})
	if err := os.WriteFile(filepath.Join(e.dir, "late.audiobookshelf"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	e.setServer(func(s *settings.Server) { s.BackupsToKeep = 7 })
	e.h.mu.Lock()
	same, n := e.h.cron == c, len(e.h.backups)
	e.h.mu.Unlock()
	if !same || n != 0 {
		t.Fatalf("unrelated settings change restarted cron (same=%v) or re-read the folder (%d indexed)", same, n)
	}
	// A schedule-only change restarts the cron without re-reading the folder.
	e.setServer(func(s *settings.Server) { s.BackupSchedule = "*/10 * * * *" })
	e.h.mu.Lock()
	changed, n := e.h.cron != c, len(e.h.backups)
	e.h.mu.Unlock()
	if !changed || n != 0 {
		t.Fatalf("schedule change: restarted=%v, indexed=%d", changed, n)
	}
	// A folder change re-reads it.
	e.setServer(func(s *settings.Server) { s.BackupPath = e.dir + "/." })
	if len(e.h.list()) != 1 {
		t.Fatalf("folder change did not re-read the folder: %v", e.h.list())
	}
}

func TestCloseCancelsScheduledBackup(t *testing.T) {
	e := newEnv(t, nil)
	e.setServer(func(s *settings.Server) { s.BackupSchedule = "* * * * *" })
	e.h.mu.Lock()
	hasCron := e.h.cron != nil
	e.h.mu.Unlock()
	if !hasCron {
		t.Fatal("valid 5-field schedule did not start cron")
	}
	done := make(chan struct{})
	go func() { e.h.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
	if e.h.ctx.Err() == nil {
		t.Fatal("Close did not cancel the handler context")
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := e.h.Create(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Create under a canceled context = %v", err)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(e.dir, "*")); len(leftovers) != 0 {
		t.Fatalf("canceled backup left files: %v", leftovers)
	}
}

func TestWriteArchiveFailureKeepsExistingArchiveAndSkipsBadSymlinks(t *testing.T) {
	dir := t.TempDir()
	snapshot := filepath.Join(dir, "absdatabase.sqlite")
	if err := os.WriteFile(snapshot, []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	items := filepath.Join(dir, "items")
	if err := os.MkdirAll(filepath.Join(items, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(dir, "outside.txt")
	if err := os.WriteFile(outside, []byte("cover"), 0o600); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"dangling": filepath.Join(dir, "missing"), "dirlink": filepath.Join(items, "sub"), "cover": outside} {
		if err := os.Symlink(target, filepath.Join(items, link)); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
	}
	out := filepath.Join(dir, "same-minute.audiobookshelf")
	b := Backup{ID: "same-minute", Key: ptr("sqlite"), FullPath: out, CreatedAt: 1000, ServerVersion: version.Server}
	if err := writeArchive(t.Context(), b, snapshot, items, filepath.Join(dir, "authors"), 0); err != nil {
		t.Fatalf("writeArchive with dangling and directory symlinks: %v", err)
	}
	zr, err := zip.OpenReader(out)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	_ = zr.Close()
	if names["metadata-items/dangling"] || names["metadata-items/dirlink"] || !names["metadata-items/cover"] {
		t.Fatalf("archive entries %v: want the regular-file link kept, the others skipped", names)
	}
	valid, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	// A failing second archive of the same name leaves the first untouched.
	if err := writeArchive(t.Context(), b, filepath.Join(dir, "no-such-snapshot"), items, filepath.Join(dir, "authors"), 0); err == nil {
		t.Fatal("writeArchive without a snapshot succeeded")
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := writeArchive(canceled, b, snapshot, items, filepath.Join(dir, "authors"), 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("writeArchive under a canceled context = %v", err)
	}
	if got, _ := os.ReadFile(out); !bytes.Equal(got, valid) {
		t.Fatal("a failed writeArchive changed the existing archive")
	}
	if tmps, _ := filepath.Glob(filepath.Join(dir, ".backup-*")); len(tmps) != 0 {
		t.Fatalf("temporary files left behind: %v", tmps)
	}
}

func TestUploadDoesNotOverwriteAnotherBackup(t *testing.T) {
	e := newEnv(t, nil)
	archive := func(id string) []byte {
		return zipOf(t, [2]string{"absdatabase.sqlite", "x"}, [2]string{"details", id + "\nsqlite\n1000\n2.37.2"})
	}
	if w := e.do(true, upload(t, "x.audiobookshelf", archive("first"))); w.Code != 200 {
		t.Fatalf("first upload: %d %s", w.Code, w.Body)
	}
	if w := e.do(true, upload(t, "x.audiobookshelf", archive("second"))); w.Code != 200 {
		t.Fatalf("second upload: %d %s", w.Code, w.Body)
	}
	byID := map[string]string{}
	for _, b := range e.h.list() {
		byID[b.ID] = b.FullPath
	}
	if len(byID) != 2 || byID["first"] == byID["second"] {
		t.Fatalf("index %v: want two backups in distinct files", byID)
	}
	for id, path := range byID {
		if b, err := readBackup(path); err != nil || b.ID != id {
			t.Fatalf("%s: file holds %q (%v)", id, b.ID, err)
		}
	}
	// The same backup uploaded again replaces its own file.
	if w := e.do(true, upload(t, "x.audiobookshelf", archive("first"))); w.Code != 200 || len(e.h.list()) != 2 {
		t.Fatalf("re-upload: %d, %d indexed", w.Code, len(e.h.list()))
	}
	if entries, _ := os.ReadDir(e.dir); len(entries) != 2 {
		t.Fatalf("%d files in the folder, want 2", len(entries))
	}
}
