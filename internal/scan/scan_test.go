package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/config"
	"monstrobook/internal/db"
	"monstrobook/internal/db/dbtest"
	"monstrobook/internal/filterdata"
	"monstrobook/internal/settings"
)

func TestMain(m *testing.M) {
	watcherPendingDelay, watcherFilePoll = 300*time.Millisecond, 20*time.Millisecond
	os.Exit(m.Run())
}

type event struct {
	Audience, Name string
	Payload        json.RawMessage
}

type rig struct {
	t       *testing.T
	d       *db.DB
	s       *Scanner
	filters *filterdata.Cache
	root    string
	meta    string
	mu      sync.Mutex
	events  []event
}

func (r *rig) emit(audience, name string, payload any) {
	raw, _ := json.Marshal(payload)
	r.mu.Lock()
	r.events = append(r.events, event{audience, name, raw})
	r.mu.Unlock()
}

// take returns the events emitted so far and forgets them.
func (r *rig) take() []event {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.events
	r.events = nil
	return out
}

func (r *rig) names() []string {
	var out []string
	for _, e := range r.take() {
		out = append(out, e.Name)
	}
	return out
}

const fakeProbe = "#!/bin/sh\nfor a; do f=\"$a\"; done\nn=$(wc -c < \"$f\" | tr -d '[:space:]')\nprintf '{\"format\":{\"format_name\":\"mp3\",\"duration\":\"%s\",\"bit_rate\":\"64000\",\"tags\":{\"title\":\"T-%s\"}},\"streams\":[{\"codec_type\":\"audio\",\"codec_name\":\"mp3\",\"channels\":2}]}' \"$n\" \"$n\"\n"

func fakeFFprobe(t *testing.T, script string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ffprobe")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FFPROBE_PATH", path)
}

func newRig(t *testing.T) *rig {
	t.Helper()
	fakeFFprobe(t, fakeProbe)
	r := &rig{t: t, d: dbtest.New(t), filters: filterdata.NewCache(), root: t.TempDir(), meta: t.TempDir()}
	for _, q := range []string{
		`INSERT INTO libraries(id,name,mediaType,settings,createdAt,updatedAt) VALUES('lib-1','Books','book','{}','2020-01-01 00:00:00.000 +00:00','2020-01-01 00:00:00.000 +00:00')`,
		`INSERT INTO libraryFolders(id,path,libraryId,createdAt,updatedAt) VALUES('folder-1','` + r.root + `','lib-1','2020-01-01 00:00:00.000 +00:00','2020-01-01 00:00:00.000 +00:00')`,
	} {
		if _, err := r.d.Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	st, err := settings.NewStore(context.Background(), r.d, func(string) string { return "" }, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r.s = New(r.d, st, r.emit, r.filters, config.Config{MetadataPath: r.meta}, nil)
	t.Cleanup(r.s.Close)
	return r
}

func (r *rig) write(rel, body string) string {
	r.t.Helper()
	p := filepath.Join(r.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		r.t.Fatal(err)
	}
	return p
}

func (r *rig) scan(force bool) Result {
	r.t.Helper()
	res, err := r.s.Scan(context.Background(), "lib-1", force)
	if err != nil {
		r.t.Fatal(err)
	}
	return res
}

func (r *rig) count(query string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.d.Get(context.Background(), &n, query, args...); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) item(path string) db.LibraryItem {
	r.t.Helper()
	var it db.LibraryItem
	if err := r.d.Get(context.Background(), &it, `SELECT * FROM libraryItems WHERE path = ?`, filepath.Join(r.root, filepath.FromSlash(path))); err != nil {
		r.t.Fatalf("no item at %s: %v", path, err)
	}
	return it
}

func TestScanImportsBooksAndKeepsIdentityOnRename(t *testing.T) {
	r := newRig(t)
	r.write("Author/Book/01.mp3", "aaaa")
	r.write("Author/Book/02.mp3", "bbbbbb")
	r.write("Author/Book/cover.jpg", "img")
	if res := r.scan(false); res.Added != 1 {
		t.Fatalf("first scan = %+v", res)
	}
	it := r.item("Author/Book")
	if got := r.count(`SELECT COUNT(*) FROM bookAuthors`); got != 1 {
		t.Fatalf("author links = %d", got)
	}
	if res := r.scan(false); res != (Result{}) {
		t.Fatalf("unchanged rescan = %+v", res)
	}
	if err := os.Rename(filepath.Join(r.root, "Author/Book"), filepath.Join(r.root, "Author/Renamed")); err != nil {
		t.Fatal(err)
	}
	if res := r.scan(false); res.Updated != 1 || res.Added != 0 || res.Missing != 0 {
		t.Fatalf("rename scan = %+v", res)
	}
	if moved := r.item("Author/Renamed"); moved.ID != it.ID {
		t.Fatalf("renamed folder got a new item id %s, want %s", moved.ID, it.ID)
	}
}

func TestUnavailableLibraryRootPreservesItems(t *testing.T) {
	for _, kind := range []string{"missing", "regular file", "watcher"} {
		t.Run(kind, func(t *testing.T) {
			r := newRig(t)
			r.write("A/Book/a.mp3", "aaaa")
			r.scan(false)
			before := r.item("A/Book")
			r.take()
			if err := os.Rename(r.root, filepath.Join(t.TempDir(), "offline")); err != nil {
				t.Fatal(err)
			}
			if kind == "regular file" {
				if err := os.WriteFile(r.root, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			if kind == "watcher" {
				_, err = r.s.scanFolderUpdates(t.Context(), "lib-1", "folder-1", []string{"A/Book/a.mp3"})
			} else {
				_, err = r.s.Scan(t.Context(), "lib-1", false)
			}
			if err == nil {
				t.Error("unavailable root reported a successful scan")
			}
			if after := r.item("A/Book"); after.IsMissing || after.ID != before.ID || after.UpdatedAt != before.UpdatedAt {
				t.Error("unavailable root changed the stored item")
			}
			for _, e := range r.take() {
				if e.Name == "items_updated" || e.Name == "item_updated" {
					t.Errorf("unexpected %s", e.Name)
				}
			}
		})
	}
}

func TestScanDoesNotReconcilePartialLibrary(t *testing.T) {
	r := newRig(t)
	r.write("A/Book/a.mp3", "aaaa")
	offline := filepath.Join(t.TempDir(), "offline")
	if _, err := r.d.Exec(t.Context(), `INSERT INTO libraryFolders(id,path,libraryId,createdAt,updatedAt)
		VALUES('folder-2',?,'lib-1','2021-01-01 00:00:00.000 +00:00','2021-01-01 00:00:00.000 +00:00')`, offline); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.Scan(t.Context(), "lib-1", false); err == nil {
		t.Fatal("partial scan reported success")
	}
	if got := r.count("SELECT COUNT(*) FROM libraryItems"); got != 0 {
		t.Fatalf("partial scan imported %d items", got)
	}
	if err := os.Mkdir(offline, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := r.scan(false); got.Added != 1 {
		t.Fatalf("scan after recovery = %+v", got)
	}
}

func TestMissingIsStampedOnceAndAFolderComesBack(t *testing.T) {
	r := newRig(t)
	r.write("A/Book/a.mp3", "aaaa")
	r.scan(false)
	id := r.item("A/Book").ID
	if err := os.RemoveAll(filepath.Join(r.root, "A/Book")); err != nil {
		t.Fatal(err)
	}
	r.take()
	if res := r.scan(false); res.Missing != 1 {
		t.Fatalf("scan = %+v", res)
	}
	if !r.item("A/Book").IsMissing {
		t.Fatal("item not marked missing")
	}
	first := r.take()
	if res := r.scan(false); res.Missing != 1 {
		t.Fatalf("second scan = %+v", res)
	}
	for _, e := range r.take() {
		if e.Name == "items_updated" {
			t.Fatalf("a missing item announced again: %s", e.Payload)
		}
	}
	if len(first) == 0 {
		t.Fatal("no events for the first missing scan")
	}
	r.write("A/Book/a.mp3", "aaaa")
	if res := r.scan(false); res.Updated != 1 {
		t.Fatalf("scan after return = %+v", res)
	}
	if it := r.item("A/Book"); it.ID != id || it.IsMissing {
		t.Fatalf("returned item = %s missing=%v", it.ID, it.IsMissing)
	}
}

func TestScanEmitsItemsInChunksOfTen(t *testing.T) {
	r := newRig(t)
	for i := range 11 {
		r.write(fmt.Sprintf("Book %02d/track.mp3", i), fmt.Sprint("x", i))
	}
	r.scan(false)
	sizes := func(name string) (out []int) {
		for _, e := range r.take() {
			if e.Name == name {
				var items []json.RawMessage
				_ = json.Unmarshal(e.Payload, &items)
				out = append(out, len(items))
			}
		}
		return out
	}
	r.take()
	for i := range 11 {
		r.write(fmt.Sprintf("Book %02d/track.mp3", i), fmt.Sprint("changed-", i))
	}
	r.scan(false)
	if got := sizes("items_updated"); fmt.Sprint(got) != "[10 1]" {
		t.Fatalf("items_updated chunks = %v", got)
	}
}

func TestRescanSweepsAuthorsAndSeriesTheBookLeft(t *testing.T) {
	r := newRig(t)
	r.write("Who/Saga/Vol 1 - One/a.mp3", "aaa")
	r.scan(false)
	if r.count(`SELECT COUNT(*) FROM series`) != 1 || r.count(`SELECT COUNT(*) FROM authors WHERE name = 'Who'`) != 1 {
		t.Fatal("author and series not created")
	}
	r.take()
	r.write("Who/Saga/Vol 1 - One/metadata.json", `{"authors":["Jane Doe"],"series":["Other #3"]}`)
	r.scan(false)
	if got := r.count(`SELECT COUNT(*) FROM authors WHERE name = 'Who'`) + r.count(`SELECT COUNT(*) FROM series WHERE name = 'Saga'`); got != 0 {
		t.Fatalf("emptied author and series survived: %d", got)
	}
	names := strings.Join(r.names(), ",")
	for _, want := range []string{"author_added", "author_removed", "series_removed", "items_updated"} {
		if !strings.Contains(names, want) {
			t.Fatalf("events %s lack %s", names, want)
		}
	}
}

func TestMetadataJSONSeriesStringsAreRead(t *testing.T) {
	r := newRig(t)
	r.write("A/Book/a.mp3", "aaa")
	r.write("A/Book/metadata.json", `{"title":"From Sidecar","authors":["Jane Doe"],"series":["Saga #2","Other"],"chapters":[{"id":0,"start":0,"end":1,"title":"One"}]}`)
	r.scan(false)
	var rows []struct {
		Name     string  `db:"name"`
		Sequence *string `db:"sequence"`
	}
	if err := r.d.Select(context.Background(), &rows, `SELECT s.name AS name, x.sequence AS sequence FROM bookSeries x JOIN series s ON s.id = x.seriesId ORDER BY x.createdAt, x.rowid`); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Name != "Saga" || rows[0].Sequence == nil || *rows[0].Sequence != "2" || rows[1].Name != "Other" || rows[1].Sequence != nil {
		t.Fatalf("series = %+v", rows)
	}
	var title string
	if err := r.d.Get(context.Background(), &title, `SELECT title FROM libraryItems WHERE path = ?`, filepath.Join(r.root, "A/Book")); err != nil || title != "From Sidecar" {
		t.Fatalf("title = %q, %v", title, err)
	}
}

func TestWriteMetadataIsReadableAndRoundTrips(t *testing.T) {
	r := newRig(t)
	r.write("Jane Doe/Saga/Vol 1 - One/a.mp3", "aaa")
	r.scan(false)
	it := r.item("Jane Doe/Saga/Vol 1 - One")
	raw, err := os.ReadFile(filepath.Join(r.meta, "items", it.ID, "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc := ParseMetadataJSON(raw)
	if len(doc.Authors) != 1 || doc.Authors[0] != "Jane Doe" || len(doc.Series) != 1 || doc.Series[0] != (SeriesEntry{"Saga", "1"}) {
		t.Fatalf("written sidecar = %s", raw)
	}
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	if s, _ := generic["series"].([]any); len(s) != 1 || s[0] != "Saga #1" {
		t.Fatalf("series must be written as strings: %v", generic["series"])
	}
	for _, key := range []string{"explicit", "abridged", "tags", "chapters"} {
		if _, ok := generic[key]; !ok {
			t.Fatalf("sidecar lacks %q", key)
		}
	}
}

func TestPodcastEpisodesAreAddedAndRemoved(t *testing.T) {
	r := newRig(t)
	pod := t.TempDir()
	for _, q := range []string{
		`INSERT INTO libraries(id,name,mediaType,settings,createdAt,updatedAt) VALUES('lib-2','Pods','podcast','{}','2020-01-01 00:00:00.000 +00:00','2020-01-01 00:00:00.000 +00:00')`,
		`INSERT INTO libraryFolders(id,path,libraryId,createdAt,updatedAt) VALUES('folder-2','` + pod + `','lib-2','2020-01-01 00:00:00.000 +00:00','2020-01-01 00:00:00.000 +00:00')`,
	} {
		if _, err := r.d.Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{"Show/ep1.mp3": "one", "Show/ep2.mp3": "twotwo"} {
		if err := os.MkdirAll(filepath.Join(pod, "Show"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pod, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	scan := func() Result {
		res, err := r.s.Scan(context.Background(), "lib-2", false)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := scan(); res.Added != 1 || r.count(`SELECT COUNT(*) FROM podcastEpisodes`) != 2 {
		t.Fatalf("scan = %+v episodes=%d", res, r.count(`SELECT COUNT(*) FROM podcastEpisodes`))
	}
	if err := os.Remove(filepath.Join(pod, "Show/ep1.mp3")); err != nil {
		t.Fatal(err)
	}
	scan()
	if got := r.count(`SELECT COUNT(*) FROM podcastEpisodes WHERE title = 'ep1'`); got != 0 {
		t.Fatal("episode of a deleted file survived")
	}
	if res := scan(); res.Missing != 0 {
		t.Fatalf("existing podcast folder reported %+v", res)
	}
}

func (r *rig) running() bool {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	return len(r.s.runs) > 0
}

// admin serves a request through the routes as an admin.
func (r *rig) admin(method, path, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	r.s.Routes(mux)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	user := db.User{ID: "u1", Type: db.Ptr("root"), IsActive: true}
	req = req.WithContext(auth.WithUser(req.Context(), auth.NewPrincipal(user)))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func TestRoutes(t *testing.T) {
	r := newRig(t)
	r.write("A/Book/a.mp3", "aaa")
	if w := r.admin("POST", "/api/libraries/nope/scan", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown library = %d", w.Code)
	}
	if w := r.admin("POST", "/api/libraries/lib-1/scan", ""); w.Code != http.StatusOK || w.Body.String() != "OK" {
		t.Fatalf("library scan = %d %q", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(10 * time.Second)
	for r.count(`SELECT COUNT(*) FROM libraryItems`) == 0 || r.running() {
		if time.Now().After(deadline) {
			t.Fatal("route scan never imported the book")
		}
		time.Sleep(10 * time.Millisecond)
	}
	id := r.item("A/Book").ID
	if w := r.admin("POST", "/api/items/"+id+"/scan", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "UPTODATE") {
		t.Fatalf("item scan = %d %q", w.Code, w.Body.String())
	}
	if w := r.admin("POST", "/api/items/nope/scan", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown item = %d", w.Code)
	}
	if w := r.admin("POST", "/api/items/batch/scan", `{"libraryItemIds":[]}`); w.Code != http.StatusBadRequest {
		t.Fatalf("empty batch = %d", w.Code)
	}
	if w := r.admin("POST", "/api/items/batch/scan", `{"libraryItemIds":["`+id+`"]}`); w.Code != http.StatusOK {
		t.Fatalf("batch = %d", w.Code)
	}
	plain := httptest.NewRecorder()
	mux := http.NewServeMux()
	r.s.Routes(mux)
	mux.ServeHTTP(plain, httptest.NewRequest("POST", "/api/libraries/lib-1/scan", nil))
	if plain.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated = %d", plain.Code)
	}
}

// gatedFFprobe holds every ffprobe call until release.
func gatedFFprobe(t *testing.T) (started, release func()) {
	t.Helper()
	dir := t.TempDir()
	startFile, goFile := filepath.Join(dir, "started"), filepath.Join(dir, "go")
	fakeFFprobe(t, "#!/bin/sh\ntouch '"+startFile+"'\nwhile [ ! -f '"+goFile+"' ]; do sleep 0.02; done\nprintf '%s' '{\"format\":{\"format_name\":\"mp3\",\"duration\":\"1\"},\"streams\":[{\"codec_type\":\"audio\",\"codec_name\":\"mp3\"}]}'\n")
	var once sync.Once
	release = func() { once.Do(func() { _ = os.WriteFile(goFile, nil, 0o644) }) }
	t.Cleanup(release)
	return func() {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(startFile); err == nil {
				return
			}
		}
		t.Fatal("scan never reached ffprobe")
	}, release
}

func TestOneScanPerLibraryAndCancel(t *testing.T) {
	r := newRig(t)
	r.write("A/Book/a.mp3", "aaa")
	started, release := gatedFFprobe(t)
	type scanOut struct {
		res Result
		err error
	}
	done := make(chan scanOut, 1)
	go func() {
		res, err := r.s.Scan(context.Background(), "lib-1", false)
		done <- scanOut{res, err}
	}()
	started()
	if _, err := r.s.Scan(context.Background(), "lib-1", false); err == nil {
		t.Fatal("a second scan of the same library ran")
	}
	r.s.Cancel("lib-1")
	release()
	out := <-done
	if !out.res.Canceled || out.err != nil {
		t.Fatalf("canceled scan = %+v, err=%v", out.res, out.err)
	}
	var finished struct {
		IsFailed       bool   `json:"isFailed"`
		IsFinished     bool   `json:"isFinished"`
		DescriptionKey string `json:"descriptionKey"`
	}
	for _, ev := range r.take() {
		if ev.Name == "task_finished" {
			if err := json.Unmarshal(ev.Payload, &finished); err != nil {
				t.Fatalf("unmarshal task_finished: %v", err)
			}
		}
	}
	if !finished.IsFinished || finished.IsFailed || finished.DescriptionKey != "MessageTaskCanceledByUser" {
		t.Fatalf("canceled task_finished = %+v", finished)
	}
	if n := r.count(`SELECT COUNT(*) FROM libraryItems`); n != 0 {
		t.Fatalf("canceled scan imported %d items", n)
	}
	if res := r.scan(false); res.Added != 1 {
		t.Fatalf("scan after cancel = %+v", res)
	}
}

func TestStartSkipsABadCronAndKeepsTheRest(t *testing.T) {
	r := newRig(t)
	if _, err := r.d.Exec(context.Background(), `UPDATE libraries SET settings = ? WHERE id = 'lib-1'`, `{"autoScanCronExpression":"not a cron"}`); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Start(context.Background()); err != nil {
		t.Fatalf("Start failed on a bad library cron: %v", err)
	}
}

func TestWatcherBatchFollowsMovedFilesAndMarksRemovedFolders(t *testing.T) {
	r := newRig(t)
	r.write("Auth/Old Name/a.mp3", "aaaa")
	r.write("Auth/Doomed/d.mp3", "dddd")
	r.write("Auth/Mover/m.mp3", "mmmm")
	r.scan(false)
	ids := map[string]string{}
	for _, name := range []string{"Old Name", "Doomed", "Mover"} {
		ids[name] = r.item("Auth/" + name).ID
	}
	r.write("Auth/Fresh/f.mp3", "ffff")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Rename(filepath.Join(r.root, "Auth/Old Name"), filepath.Join(r.root, "Auth/New Name")))
	must(os.RemoveAll(filepath.Join(r.root, "Auth/Doomed")))
	must(os.Rename(filepath.Join(r.root, "Auth/Mover/m.mp3"), filepath.Join(r.root, "Auth/m.mp3")))
	must(os.Remove(filepath.Join(r.root, "Auth/Mover")))
	r.take()
	changes, err := r.s.scanFolderUpdates(context.Background(), "lib-1", "folder-1", []string{"Auth/Fresh/f.mp3", "Auth/Old Name/a.mp3", "Auth/New Name/a.mp3", "Auth/Doomed/d.mp3", "Auth/Mover/m.mp3", "Auth/m.mp3"})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []change
	kinds = append(kinds, changes...)
	if r.item("Auth/New Name").ID != ids["Old Name"] {
		t.Fatal("renamed folder lost its item")
	}
	if !r.item("Auth/Doomed").IsMissing || r.item("Auth/Doomed").ID != ids["Doomed"] {
		t.Fatal("deleted folder not marked missing")
	}
	if r.item("Auth").ID != ids["Mover"] {
		t.Fatal("an item whose file moved up did not follow it")
	}
	if r.count(`SELECT COUNT(*) FROM libraryItems WHERE path LIKE '%/Fresh'`) != 1 {
		t.Fatalf("new folder not added; changes %v", kinds)
	}
}

func TestUpdateWatchedPathDebouncesIntoOneBatch(t *testing.T) {
	r := newRig(t)
	if err := r.s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := r.write("A/Book/a.mp3", "aaa")
	r.s.UpdateWatchedPath("lib-1", p, "add")
	r.s.UpdateWatchedPath("lib-1", p, "add")
	r.s.UpdateWatchedPath("lib-1", "/elsewhere/x.mp3", "add")
	deadline := time.Now().Add(10 * time.Second)
	for r.count(`SELECT COUNT(*) FROM libraryItems`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the watcher batch never ran")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var started, finished int
	for _, e := range r.take() {
		switch e.Name {
		case "task_started":
			started++
		case "task_finished":
			finished++
		}
	}
	if started != 1 {
		t.Fatalf("watcher-scan tasks started = %d", started)
	}
	_ = finished
}

func TestFilesDiffKeepsStoredEntryOrderAndAddedAt(t *testing.T) {
	dir := t.TempDir()
	write := func(name string) fileEntry {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
		info, _ := os.Stat(p)
		return fileEntry{path: p, rel: name, info: info}
	}
	a, b := write("a.mp3"), write("b.epub")
	first := diffFiles(nil, []fileEntry{a, b}, 100)
	if len(first.added) != 2 || first.added[1].IsSupplementary == nil || !*first.added[1].IsSupplementary {
		t.Fatalf("added = %+v", first.added)
	}
	stored := first.files
	stored[0].AddedAt = 5
	second := diffFiles(stored, []fileEntry{b, a, write("c.jpg")}, 200)
	if second.files[0].AddedAt != 5 || second.files[0].Metadata.Filename != "a.mp3" || len(second.added) != 1 || second.changed() == false {
		t.Fatalf("diff = %+v", second)
	}
}

func TestPairPrefersPathThenFirstFreeInode(t *testing.T) {
	want := []keyed{{"/x", []string{"1"}}, {"/y", []string{"1", "2"}}, {"/z", nil}}
	found := []keyed{{"/q", []string{"1"}}, {"/x", nil}, {"/r", []string{"2"}}}
	got := pair(want, found)
	if fmt.Sprint(got) != "[1 0 -1]" {
		t.Fatalf("pair = %v", got)
	}
}

// A scan leaves the filter menus alone while it runs and drops them once at the
// end, so the next read sees the new books and the read after it is cached.
func TestScanInvalidatesFilterDataOnceAtTheEnd(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	get := func() filterdata.Data {
		t.Helper()
		data, err := r.filters.Get(ctx, r.d, "lib-1", "book")
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if get().BookCount != 0 {
		t.Fatal("library not empty")
	}
	r.write("Ann/One/01.mp3", "aaaa")
	r.write("Bob/Two/01.mp3", "bbbb")
	r.scan(false)
	data := get()
	if data.BookCount != 2 || len(data.Authors) != 2 {
		t.Fatalf("after the scan: %+v", data)
	}
	if _, err := r.d.Exec(ctx, `UPDATE libraryItems SET isMissing = 1`); err != nil {
		t.Fatal(err)
	}
	if get().NumIssues != 0 {
		t.Fatal("the menus were recomputed without an invalidation")
	}
	if err := os.RemoveAll(filepath.Join(r.root, "Bob")); err != nil {
		t.Fatal(err)
	}
	r.scan(false)
	if data := get(); data.NumIssues != 1 {
		t.Fatalf("issues after the second scan: %+v", data)
	}
}

func (r *rig) adminWithHeader(method, path, body, contentType string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	r.s.Routes(mux)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	user := db.User{ID: "u1", Type: db.Ptr("root"), IsActive: true}
	req = req.WithContext(auth.WithUser(req.Context(), auth.NewPrincipal(user)))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func TestScanRoutesRejectInvalidJSON(t *testing.T) {
	r := newRig(t)
	r.write("A/Book/a.mp3", "aaa")

	if w := r.adminWithHeader("POST", "/api/libraries/lib-1/scan", "{invalid json", "application/json"); w.Code != http.StatusBadRequest {
		t.Fatalf("library scan bad json = %d, want 400", w.Code)
	}
	time.Sleep(100 * time.Millisecond)
	if r.running() || r.count(`SELECT COUNT(*) FROM libraryItems`) != 0 {
		t.Fatal("invalid JSON library scan triggered a background scan")
	}

	if w := r.adminWithHeader("POST", "/api/libraries/lib-1/scan", "", "application/json"); w.Code != http.StatusOK {
		t.Fatalf("library scan empty json body = %d, want 200", w.Code)
	}
	deadline := time.Now().Add(10 * time.Second)
	for r.count(`SELECT COUNT(*) FROM libraryItems`) == 0 || r.running() {
		if time.Now().After(deadline) {
			t.Fatal("library scan never finished")
		}
		time.Sleep(10 * time.Millisecond)
	}
	id := r.item("A/Book").ID

	if w := r.adminWithHeader("POST", "/api/items/"+id+"/scan", "{invalid json", "application/json"); w.Code != http.StatusBadRequest {
		t.Fatalf("item scan bad json = %d, want 400", w.Code)
	}
	if w := r.adminWithHeader("POST", "/api/items/"+id+"/scan", "{}", "application/json"); w.Code != http.StatusOK {
		t.Fatalf("item scan empty object = %d, want 200", w.Code)
	}
}

func fakeFFmpeg(t *testing.T, script string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FFMPEG_PATH", path)
}

func TestScanExtractsEmbeddedCover(t *testing.T) {
	for _, tc := range []struct {
		codec    string
		wantFile string
	}{
		{"mjpeg", "cover.jpg"},
		{"png", "cover.png"},
	} {
		t.Run(tc.codec, func(t *testing.T) {
			r := newRig(t)
			fakeFFprobe(t, `#!/bin/sh
printf '{"format":{"format_name":"mp3","duration":"2"},"streams":[{"codec_type":"audio","codec_name":"mp3","channels":2},{"codec_type":"video","codec_name":"`+tc.codec+`"}]}'`)
			fakeFFmpeg(t, "#!/bin/sh\nfor a; do out=\"$a\"; done\nprintf 'IMG' > \"$out\"\n")

			r.write("A/Embedded/book.mp3", "audio")
			if res := r.scan(false); res.Added != 1 {
				t.Fatalf("scan = %+v", res)
			}
			it := r.item("A/Embedded")
			wantCover := filepath.Join(r.meta, "items", it.ID, tc.wantFile)
			var coverPath *string
			if err := r.d.Get(context.Background(), &coverPath, `SELECT coverPath FROM books WHERE id = ?`, db.Val(it.MediaID)); err != nil {
				t.Fatal(err)
			}
			if db.Val(coverPath) != wantCover {
				t.Fatalf("coverPath = %q, want %q", db.Val(coverPath), wantCover)
			}
			data, err := os.ReadFile(wantCover)
			if err != nil || string(data) != "IMG" {
				t.Fatalf("extracted cover = %q, err=%v", string(data), err)
			}

			// Force rescan preserves the extracted cover without overwriting it.
			if err := os.WriteFile(wantCover, []byte("KEPT"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := r.s.RescanItem(context.Background(), it.ID); err != nil {
				t.Fatal(err)
			}
			data, err = os.ReadFile(wantCover)
			if err != nil || string(data) != "KEPT" {
				t.Fatalf("force rescan overwrote cover: %q, err=%v", string(data), err)
			}
		})
	}
}

func TestScanEbookFileParity(t *testing.T) {
	r := newRig(t)
	epub := r.write("Ada Example/Ebook Only/Ebook Only.epub", "epub-v1")
	r.write("Ada Example/Ebook Only/extra.pdf", "pdf-v1")

	if res := r.scan(false); res.Added != 1 {
		t.Fatalf("initial scan = %+v", res)
	}
	it := r.item("Ada Example/Ebook Only")
	var raw string
	if err := r.d.Get(context.Background(), &raw, `SELECT ebookFile FROM books WHERE id = ?`, db.Val(it.MediaID)); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("unmarshal ebookFile: %v", err)
	}
	info1, err := os.Stat(epub)
	if err != nil {
		t.Fatal(err)
	}
	if m["ino"] != inode(info1) || m["ebookFormat"] != "epub" || m["fileType"] != "ebook" {
		t.Fatalf("initial ebookFile = %s", raw)
	}
	if _, ok := m["isSupplementary"]; !ok || m["isSupplementary"] != nil {
		t.Fatalf("initial ebookFile.isSupplementary = %v (%v), want null", m["isSupplementary"], ok)
	}
	if len(it.LibraryFiles.V) != 2 {
		t.Fatalf("libraryFiles len = %d, want 2", len(it.LibraryFiles.V))
	}
	for _, lf := range it.LibraryFiles.V {
		wantSupp := lf.Metadata.Filename != "Ebook Only.epub"
		if lf.IsSupplementary == nil || *lf.IsSupplementary != wantSupp {
			t.Fatalf("libraryFile %s isSupplementary = %v, want %v", lf.Metadata.Filename, lf.IsSupplementary, wantSupp)
		}
	}

	// Replace with a new inode and rescan: ebookFile updates ino and uses EBookFile.toJSON shape.
	tmp := filepath.Join(filepath.Dir(epub), ".tmp-new.epub")
	if err := os.WriteFile(tmp, []byte("epub-v2-longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, epub); err != nil {
		t.Fatal(err)
	}
	info2, err := os.Stat(epub)
	if err != nil {
		t.Fatal(err)
	}
	if res := r.scan(false); res.Updated != 1 {
		t.Fatalf("rescan after inode change = %+v", res)
	}
	if err := r.d.Get(context.Background(), &raw, `SELECT ebookFile FROM books WHERE id = ?`, db.Val(it.MediaID)); err != nil {
		t.Fatal(err)
	}
	m = nil
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("unmarshal updated ebookFile: %v", err)
	}
	if m["ino"] != inode(info2) || m["ebookFormat"] != "epub" {
		t.Fatalf("updated ebookFile = %s, want ino=%s", raw, inode(info2))
	}
	if _, hasFT := m["fileType"]; hasFT {
		t.Fatalf("updated ebookFile should omit fileType: %s", raw)
	}
	if _, hasSupp := m["isSupplementary"]; hasSupp {
		t.Fatalf("updated ebookFile should omit isSupplementary: %s", raw)
	}

	// Remove primary epub: falls back to extra.pdf; remove extra.pdf too: item becomes missing.
	if err := os.Remove(epub); err != nil {
		t.Fatal(err)
	}
	if res := r.scan(false); res.Updated != 1 {
		t.Fatalf("rescan after removing epub = %+v", res)
	}
	if err := r.d.Get(context.Background(), &raw, `SELECT ebookFile FROM books WHERE id = ?`, db.Val(it.MediaID)); err != nil {
		t.Fatal(err)
	}
	m = nil
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("unmarshal fallback ebookFile: %v", err)
	}
	if m["ebookFormat"] != "pdf" {
		t.Fatalf("fallback ebookFile = %s, want pdf", raw)
	}
}

func TestPodcastRescanMatchesEpisodesByPathOrInode(t *testing.T) {
	r := newRig(t)
	pod := t.TempDir()
	for _, q := range []string{
		`INSERT INTO libraries(id,name,mediaType,settings,createdAt,updatedAt) VALUES('lib-2','Pods','podcast','{}','2020-01-01 00:00:00.000 +00:00','2020-01-01 00:00:00.000 +00:00')`,
		`INSERT INTO libraryFolders(id,path,libraryId,createdAt,updatedAt) VALUES('folder-2','` + pod + `','lib-2','2020-01-01 00:00:00.000 +00:00','2020-01-01 00:00:00.000 +00:00')`,
	} {
		if _, err := r.d.Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	showDir := filepath.Join(pod, "Fixture Cast")
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ep1 := filepath.Join(showDir, "episode-1.mp3")
	ep2 := filepath.Join(showDir, "episode-2.mp3")
	for p, body := range map[string]string{ep1: "one", ep2: "twotwo"} {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	res, err := r.s.Scan(context.Background(), "lib-2", false)
	if err != nil || res.Added != 1 {
		t.Fatalf("initial scan = %+v, %v", res, err)
	}

	// Simulate fixture DB episode titles differing from filenames and stale inodes.
	if _, err := r.d.Exec(context.Background(), `UPDATE podcastEpisodes SET title = 'Pilot Episode' WHERE title = 'T-3'`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.Exec(context.Background(), `UPDATE podcastEpisodes SET title = 'Second Outing' WHERE title = 'T-6'`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.Exec(context.Background(), `UPDATE podcastEpisodes SET audioFile = json_set(audioFile, '$.ino', '9999999')`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.Exec(context.Background(), `UPDATE libraryItems SET libraryFiles = json_set(libraryFiles, '$[0].ino', '9999999', '$[1].ino', '9999998') WHERE libraryId = 'lib-2'`); err != nil {
		t.Fatal(err)
	}

	res, err = r.s.Scan(context.Background(), "lib-2", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.count(`SELECT COUNT(*) FROM podcastEpisodes`); got != 2 {
		t.Fatalf("episodes after inode-change rescan = %d, want 2 (res=%+v)", got, res)
	}
	if got := r.count(`SELECT COUNT(*) FROM podcastEpisodes WHERE title IN ('Pilot Episode', 'Second Outing')`); got != 2 {
		t.Fatalf("custom episode titles lost after rescan: %d", got)
	}
	info1, err := os.Stat(ep1)
	if err != nil {
		t.Fatal(err)
	}
	var gotIno string
	if err := r.d.Get(context.Background(), &gotIno, `SELECT json_extract(audioFile, '$.ino') FROM podcastEpisodes WHERE title = 'Pilot Episode'`); err != nil {
		t.Fatal(err)
	}
	if gotIno != inode(info1) {
		t.Fatalf("episode audioFile.ino = %q, want %q", gotIno, inode(info1))
	}

	// Rename ep2 on disk (same inode, new path): still matched by inode without duplicating.
	ep2Renamed := filepath.Join(showDir, "episode-2-renamed.mp3")
	if err := os.Rename(ep2, ep2Renamed); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.Scan(context.Background(), "lib-2", false); err != nil {
		t.Fatal(err)
	}
	if got := r.count(`SELECT COUNT(*) FROM podcastEpisodes`); got != 2 {
		t.Fatalf("episodes after rename rescan = %d, want 2", got)
	}
	var gotPath string
	if err := r.d.Get(context.Background(), &gotPath, `SELECT json_extract(audioFile, '$.metadata.path') FROM podcastEpisodes WHERE title = 'Second Outing'`); err != nil {
		t.Fatal(err)
	}
	if gotPath != filepath.ToSlash(ep2Renamed) {
		t.Fatalf("renamed episode path = %q, want %q", gotPath, filepath.ToSlash(ep2Renamed))
	}
}

func TestWatcherDelaysFSNotifyEventsByRenameTimeout(t *testing.T) {
	prev := watcherRenameTimeout
	watcherRenameTimeout = 150 * time.Millisecond
	t.Cleanup(func() { watcherRenameTimeout = prev })

	r := newRig(t)
	r.write("Auth/Book/a.mp3", "aaaa")
	r.scan(false)
	r.take()

	if err := r.s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(r.root, "Auth/Book")); err != nil {
		t.Fatal(err)
	}

	time.Sleep(50 * time.Millisecond)
	for _, ev := range r.take() {
		if ev.Name == "task_started" {
			t.Fatal("task_started emitted before watcherRenameTimeout elapsed")
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, ev := range r.take() {
			if ev.Name == "task_started" {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("task_started never emitted after watcherRenameTimeout elapsed")
}

func TestCloseDrainsBackgroundRouteScan(t *testing.T) {
	r := newRig(t)
	r.write("A/Book/a.mp3", "aaa")
	started, release := gatedFFprobe(t)

	if w := r.admin("POST", "/api/libraries/lib-1/scan", ""); w.Code != http.StatusOK {
		t.Fatalf("library scan = %d", w.Code)
	}
	started()

	closed := make(chan struct{})
	go func() {
		r.s.Close()
		close(closed)
	}()

	// Wait briefly until Close has canceled the running scan, then release ffprobe.
	time.Sleep(50 * time.Millisecond)
	release()

	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after background scan released")
	}

	var finished int
	for _, ev := range r.take() {
		if ev.Name == "task_finished" {
			finished++
		}
	}
	if finished != 1 {
		t.Fatalf("task_finished events before Close returned = %d, want 1", finished)
	}
}

func TestCloseFinishesPendingWatcherTask(t *testing.T) {
	prev := watcherPendingDelay
	watcherPendingDelay = 5 * time.Second
	t.Cleanup(func() { watcherPendingDelay = prev })

	r := newRig(t)
	if err := r.s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := r.write("A/Book/a.mp3", "aaa")
	r.s.UpdateWatchedPath("lib-1", p, "add")

	// Wait for task_started from addUpdate, then close before watcherPendingDelay fires.
	deadline := time.Now().Add(2 * time.Second)
	started := false
	for !started && time.Now().Before(deadline) {
		for _, ev := range r.take() {
			if ev.Name == "task_started" {
				started = true
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !started {
		t.Fatal("watcher did not emit task_started")
	}

	r.s.Close()

	var finished struct {
		Action         string `json:"action"`
		IsFinished     bool   `json:"isFinished"`
		DescriptionKey string `json:"descriptionKey"`
	}
	found := false
	for _, ev := range r.take() {
		if ev.Name == "task_finished" {
			if err := json.Unmarshal(ev.Payload, &finished); err != nil {
				t.Fatalf("unmarshal task_finished: %v", err)
			}
			found = true
		}
	}
	if !found || finished.Action != "watcher-scan" || !finished.IsFinished || finished.DescriptionKey != "MessageTaskCanceledByUser" {
		t.Fatalf("watcher task_finished = %+v (found=%v)", finished, found)
	}
}

func TestCloseAndRefreshConcurrentRace(t *testing.T) {
	r := newRig(t)
	if err := r.s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				_ = r.s.Refresh(context.Background())
			}
		}()
	}
	time.Sleep(10 * time.Millisecond)
	r.s.Close()
	wg.Wait()

	if err := r.s.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh after Close returned error: %v", err)
	}
	r.s.mu.Lock()
	stopped, watch := r.s.stop == nil, r.s.watch == nil
	r.s.mu.Unlock()
	if !stopped || !watch {
		t.Fatalf("watcher restarted after Close: stopNil=%v watchNil=%v", stopped, watch)
	}
}

func TestIgnoreDirSuppressesFSNotifyAndRefcounts(t *testing.T) {
	prevRename := watcherRenameTimeout
	watcherRenameTimeout = 20 * time.Millisecond
	t.Cleanup(func() { watcherRenameTimeout = prevRename })

	r := newRig(t)
	ignored := filepath.Join(r.root, "IgnoredShow")
	ignoredSub := filepath.Join(ignored, "Season1")
	if err := os.MkdirAll(ignoredSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Trailing separator exercises filepath.Clean; nested IgnoreDir increments refcount.
	unignore1 := r.s.IgnoreDir(ignored + string(filepath.Separator))
	unignore2 := r.s.IgnoreDir(ignored)

	if err := os.WriteFile(filepath.Join(ignored, "ep1.mp3"), []byte("aaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ignoredSub, "ep2.mp3"), []byte("bbb"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	for _, ev := range r.take() {
		if ev.Name == "task_started" {
			t.Fatalf("watcher emitted task_started while directory was ignored")
		}
	}

	// Calling unignore1 twice must be idempotent (sync.Once) and leave refcount at 1.
	unignore1()
	unignore1()
	if err := os.WriteFile(filepath.Join(ignored, "ep3.mp3"), []byte("ccc"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	for _, ev := range r.take() {
		if ev.Name == "task_started" {
			t.Fatalf("watcher emitted task_started while second IgnoreDir ref was still held")
		}
	}

	// Releasing the final ref allows subsequent events in the directory to be watched.
	unignore2()
	if err := os.WriteFile(filepath.Join(ignored, "ep4.mp3"), []byte("dddd"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for r.count(`SELECT COUNT(*) FROM libraryItems`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("watcher did not pick up file after final unignore")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRefreshKeepsPendingWatcherWorkOnUnrelatedChanges(t *testing.T) {
	prevDelay := watcherPendingDelay
	watcherPendingDelay = 500 * time.Millisecond
	t.Cleanup(func() { watcherPendingDelay = prevDelay })

	r := newRig(t)
	root2 := t.TempDir()
	for _, q := range []string{
		`INSERT INTO libraries(id,name,mediaType,settings,createdAt,updatedAt) VALUES('lib-2','Books2','book','{}','2020-01-01 00:00:00.000 +00:00','2020-01-01 00:00:00.000 +00:00')`,
		`INSERT INTO libraryFolders(id,path,libraryId,createdAt,updatedAt) VALUES('folder-2','` + root2 + `','lib-2','2020-01-01 00:00:00.000 +00:00','2020-01-01 00:00:00.000 +00:00')`,
	} {
		if _, err := r.d.Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}

	if err := r.s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	r.s.opMu.Lock()
	w1Before := r.s.libWatchers["lib-1"]
	w2Before := r.s.libWatchers["lib-2"]
	r.s.opMu.Unlock()
	if w1Before == nil || w2Before == nil {
		t.Fatalf("expected both library watchers to start: w1=%v w2=%v", w1Before, w2Before)
	}

	p := r.write("Auth/PendingBook/a.mp3", "aaaa")
	r.s.UpdateWatchedPath("lib-1", p, "add")
	r.take() // drain initial task_started

	// Unrelated server settings change + Refresh must not tear down watchers or drop pending work.
	if _, err := r.s.settings.UpdateServer(context.Background(), func(s *settings.Server) error {
		s.LogLevel = 1
		s.DateFormat = "yyyy-MM-dd"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	r.s.opMu.Lock()
	w1AfterUnrelated := r.s.libWatchers["lib-1"]
	w2AfterUnrelated := r.s.libWatchers["lib-2"]
	r.s.opMu.Unlock()
	if w1AfterUnrelated != w1Before || w2AfterUnrelated != w2Before {
		t.Fatalf("unrelated Refresh replaced library watchers: lib1=%v->%v lib2=%v->%v", w1Before, w1AfterUnrelated, w2Before, w2AfterUnrelated)
	}

	// Changing only lib-2's cron schedule rebuilds crons without restarting watchers or dropping pending updates.
	if _, err := r.d.Exec(context.Background(), `UPDATE libraries SET settings = ? WHERE id = 'lib-2'`, `{"autoScanCronExpression":"0 * * * *"}`); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.s.opMu.Lock()
	w1AfterCron := r.s.libWatchers["lib-1"]
	w2AfterCron := r.s.libWatchers["lib-2"]
	cronSpec := r.s.cronSpecs["lib-2"]
	r.s.opMu.Unlock()
	if w1AfterCron != w1Before || w2AfterCron != w2Before {
		t.Fatalf("cron-only Refresh replaced library watchers")
	}
	if cronSpec != "0 * * * *" {
		t.Fatalf("cronSpec[lib-2] = %q, want %q", cronSpec, "0 * * * *")
	}

	// Disabling lib-2's watcher stops only lib-2 and leaves lib-1's watcher + pending batch intact.
	if _, err := r.d.Exec(context.Background(), `UPDATE libraries SET settings = ? WHERE id = 'lib-2'`, `{"disableWatcher":true,"autoScanCronExpression":"0 * * * *"}`); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.s.opMu.Lock()
	w1AfterDisable2 := r.s.libWatchers["lib-1"]
	w2AfterDisable2 := r.s.libWatchers["lib-2"]
	r.s.opMu.Unlock()
	if w1AfterDisable2 != w1Before || w2AfterDisable2 != nil {
		t.Fatalf("expected only lib-2 watcher stopped: lib1=%v lib2=%v", w1AfterDisable2, w2AfterDisable2)
	}

	for _, ev := range r.take() {
		if ev.Name == "task_finished" {
			t.Fatalf("unexpected task_finished (pending watcher batch was canceled/dropped): %s", ev.Payload)
		}
	}

	deadline := time.Now().Add(3 * time.Second)
	for r.count(`SELECT COUNT(*) FROM libraryItems`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("pending watcher batch never ran after Refresh")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Global ScannerDisableWatcher stops all remaining watchers and re-enables them when cleared.
	if _, err := r.s.settings.UpdateServer(context.Background(), func(s *settings.Server) error {
		s.ScannerDisableWatcher = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.s.opMu.Lock()
	countDisabled := len(r.s.libWatchers)
	r.s.opMu.Unlock()
	if countDisabled != 0 {
		t.Fatalf("watchers still active when ScannerDisableWatcher=true: %d", countDisabled)
	}

	if _, err := r.s.settings.UpdateServer(context.Background(), func(s *settings.Server) error {
		s.ScannerDisableWatcher = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.s.opMu.Lock()
	w1Reenabled := r.s.libWatchers["lib-1"]
	w2Reenabled := r.s.libWatchers["lib-2"]
	r.s.opMu.Unlock()
	if w1Reenabled == nil || w2Reenabled != nil {
		t.Fatalf("expected lib-1 watcher restored and lib-2 still disabled: lib1=%v lib2=%v", w1Reenabled, w2Reenabled)
	}
}

func TestRefreshWatcherSurvivesCallerContextCancel(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	if err := r.s.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	cancel() // caller request ends immediately

	r.write("Author/Book/01.mp3", "aaaa")
	r.s.UpdateWatchedPath("lib-1", filepath.Join(r.root, "Author/Book/01.mp3"), "add")

	deadline := time.Now().Add(3 * time.Second)
	for r.count(`SELECT COUNT(*) FROM libraryItems`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("watcher stopped after caller context was canceled")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestWatcherPartitionsTasksPerLibrary(t *testing.T) {
	r := newRig(t)
	root2 := t.TempDir()
	for _, q := range []string{
		`INSERT INTO libraries(id,name,mediaType,settings,createdAt,updatedAt) VALUES('lib-2','More Books','book','{}','2020-01-01 00:00:00.000 +00:00','2020-01-01 00:00:00.000 +00:00')`,
		`INSERT INTO libraryFolders(id,path,libraryId,createdAt,updatedAt) VALUES('folder-2','` + root2 + `','lib-2','2020-01-01 00:00:00.000 +00:00','2020-01-01 00:00:00.000 +00:00')`,
	} {
		if _, err := r.d.Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	r.write("Auth1/Book1/01.mp3", "aaaa")
	p2 := filepath.Join(root2, "Auth2", "Book2", "01.mp3")
	if err := os.MkdirAll(filepath.Dir(p2), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2, []byte("bbbb"), 0o644); err != nil {
		t.Fatal(err)
	}

	r.s.UpdateWatchedPath("lib-1", filepath.Join(r.root, "Auth1/Book1/01.mp3"), "add")
	r.s.UpdateWatchedPath("lib-2", p2, "add")

	var startedLibs, finishedLibs []string
	deadline := time.Now().Add(5 * time.Second)
	for len(finishedLibs) < 2 {
		for _, ev := range r.take() {
			if ev.Name != "task_started" && ev.Name != "task_finished" {
				continue
			}
			var task struct {
				Action string `json:"action"`
				Data   struct {
					LibraryID   string `json:"libraryId"`
					ScanResults *struct {
						Added int `json:"added"`
					} `json:"scanResults"`
				} `json:"data"`
			}
			if err := json.Unmarshal(ev.Payload, &task); err != nil {
				t.Fatal(err)
			}
			if task.Action != "watcher-scan" {
				continue
			}
			if ev.Name == "task_started" {
				startedLibs = append(startedLibs, task.Data.LibraryID)
			} else {
				if task.Data.ScanResults == nil || task.Data.ScanResults.Added != 1 {
					t.Fatalf("watcher task_finished for %s had unexpected results: %s", task.Data.LibraryID, ev.Payload)
				}
				finishedLibs = append(finishedLibs, task.Data.LibraryID)
			}
		}
		if len(finishedLibs) < 2 {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for 2 watcher task_finished events; started=%v finished=%v", startedLibs, finishedLibs)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if len(startedLibs) != 2 || len(finishedLibs) != 2 {
		t.Fatalf("started=%v finished=%v, want 2 per-library tasks", startedLibs, finishedLibs)
	}
}

func TestRefreshRetriesIncompleteWatcherAndTracksTimersOnClose(t *testing.T) {
	r := newRig(t)
	missingRoot := filepath.Join(t.TempDir(), "future-library")
	if _, err := r.d.Exec(context.Background(), `UPDATE libraryFolders SET path = ? WHERE id = 'folder-1'`, missingRoot); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.s.opMu.Lock()
	lw := r.s.libWatchers["lib-1"]
	incomplete := lw != nil && lw.incomplete
	r.s.opMu.Unlock()
	if !incomplete {
		t.Fatalf("expected lib-1 watcher to be marked incomplete when root does not exist")
	}

	if err := os.MkdirAll(missingRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	r.s.opMu.Lock()
	lwAfter := r.s.libWatchers["lib-1"]
	stillIncomplete := lwAfter == nil || lwAfter.incomplete
	r.s.opMu.Unlock()
	if stillIncomplete {
		t.Fatalf("expected lib-1 watcher to recover on Refresh after root appeared")
	}

	// Schedule pending timers and close immediately; Close must drain cleanly without lingering callbacks.
	r.s.mu.Lock()
	w := r.s.watch
	r.s.mu.Unlock()
	w.scheduleFS("lib-1", filepath.ToSlash(filepath.Join(missingRoot, "A/Book/01.mp3")), "added")
	r.s.UpdateWatchedPath("lib-1", filepath.Join(missingRoot, "A/Book/02.mp3"), "add")
	r.s.Close()
}

func TestCanceledScanFinalizesCommittedOrphans(t *testing.T) {
	r := newRig(t)
	r.write("AuthorOne/Book1/01.mp3", "aaaa")
	if res := r.scan(false); res.Added != 1 {
		t.Fatalf("initial scan = %+v", res)
	}
	if n := r.count(`SELECT COUNT(*) FROM authors WHERE name = 'AuthorOne'`); n != 1 {
		t.Fatalf("AuthorOne count = %d, want 1", n)
	}

	// Change Book1's author via metadata.json + modified audio, and add Book2 whose ffprobe blocks so we can cancel mid-scan.
	r.write("AuthorOne/Book1/metadata.json", `{"authors":["AuthorTwo"]}`)
	r.write("AuthorOne/Book1/01.mp3", "aaaaaaaa")
	r.write("AuthorTwo/Book2/02.mp3", "bbbb")

	gateDir := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nfor a; do f=\"$a\"; done\ncase \"$f\" in\n*02.mp3)\n  touch '%s/started'\n  while [ ! -f '%s/go' ]; do sleep 0.02; done\n  ;;\nesac\n"+
		"n=$(wc -c < \"$f\" | tr -d '[:space:]')\nprintf '{\"format\":{\"format_name\":\"mp3\",\"duration\":\"%%s\",\"bit_rate\":\"64000\",\"tags\":{\"title\":\"T-%%s\"}},\"streams\":[{\"codec_type\":\"audio\",\"codec_name\":\"mp3\",\"channels\":2}]}' \"$n\" \"$n\"\n",
		gateDir, gateDir)
	fakeFFprobe(t, script)

	type out struct {
		res Result
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := r.s.Scan(context.Background(), "lib-1", false)
		done <- out{res, err}
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(gateDir, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ffprobe never reached Book2")
		}
	}
	r.s.Cancel("lib-1")
	_ = os.WriteFile(filepath.Join(gateDir, "go"), nil, 0o644)
	res := <-done
	if !res.res.Canceled || res.err != nil {
		t.Fatalf("scan = %+v, err=%v; want Canceled=true, err=nil", res.res, res.err)
	}
	if n := r.count(`SELECT COUNT(*) FROM authors WHERE name = 'AuthorOne'`); n != 0 {
		t.Fatalf("orphaned AuthorOne still exists after canceled scan: %d", n)
	}
	if n := r.count(`SELECT COUNT(*) FROM authors WHERE name = 'AuthorTwo'`); n != 1 {
		t.Fatalf("AuthorTwo count = %d, want 1", n)
	}
}

func TestWriteMetadataAtomicAndTransactedSidecar(t *testing.T) {
	r := newRig(t)
	if _, err := r.s.settings.UpdateServer(context.Background(), func(s *settings.Server) error {
		s.StoreMetadataWithItem = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r.write("Author/Book/01.mp3", "aaaa")
	if res := r.scan(false); res.Added != 1 {
		t.Fatalf("scan = %+v", res)
	}
	it := r.item("Author/Book")
	if err := r.s.WriteMetadata(context.Background(), it.ID); err != nil {
		t.Fatalf("WriteMetadata: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(r.root, "Author/Book"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file in book dir: %s", e.Name())
		}
	}
	updated := r.item("Author/Book")
	var hasMeta bool
	for _, lf := range updated.LibraryFiles.V {
		if lf.Metadata.Filename == "metadata.json" {
			hasMeta = true
		}
	}
	if !hasMeta {
		t.Fatalf("metadata.json not recorded in libraryFiles: %+v", updated.LibraryFiles.V)
	}
}

func TestScanParseSubtitleAndFolderTokens(t *testing.T) {
	r := newRig(t)
	if _, err := r.s.settings.UpdateServer(context.Background(), func(s *settings.Server) error {
		s.ScannerParseSubtitle = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fakeFFprobe(t, `#!/bin/sh
printf '{"format":{"format_name":"mp3","duration":"5"},"streams":[{"codec_type":"audio","codec_name":"mp3","channels":2}]}'`)
	r.write("Jane Author/My Series/2022 - Vol 2 - Book Title - Great Subtitle [B0015T963C] {Nar One}.mp3", "audio")
	// Put inside a book folder so folderMeta parses the folder name.
	if err := os.RemoveAll(filepath.Join(r.root, "Jane Author")); err != nil {
		t.Fatal(err)
	}
	r.write("Jane Author/My Series/2022 - Vol 2 - Book Title - Great Subtitle [B0015T963C] {Nar One}/01.mp3", "audio")

	if res := r.scan(false); res.Added != 1 {
		t.Fatalf("scan = %+v", res)
	}
	it := r.item("Jane Author/My Series/2022 - Vol 2 - Book Title - Great Subtitle [B0015T963C] {Nar One}")
	var book db.Book
	if err := r.d.Get(context.Background(), &book, `SELECT * FROM books WHERE id = ?`, db.Val(it.MediaID)); err != nil {
		t.Fatal(err)
	}
	if db.Val(book.Title) != "Book Title" || db.Val(book.Subtitle) != "Great Subtitle" ||
		db.Val(book.PublishedYear) != "2022" || db.Val(book.ASIN) != "B0015T963C" ||
		strings.Join(book.Narrators.V, ",") != "Nar One" {
		t.Fatalf("book = %+v", book)
	}
}

func TestScanFolderStructurePrecedenceAndForcedRescan(t *testing.T) {
	r := newRig(t)
	fakeFFprobe(t, `#!/bin/sh
printf '{"format":{"format_name":"mp3","duration":"5","tags":{"album":"Tag Title","artist":"Tag Author","subtitle":"Tag Sub"}},"streams":[{"codec_type":"audio","codec_name":"mp3","channels":2}]}'`)
	r.write("Folder Author/Folder Title/01.mp3", "audio")

	// Default precedence: folderStructure then audioMetatags -> audio tags win.
	if res := r.scan(false); res.Added != 1 {
		t.Fatalf("initial scan = %+v", res)
	}
	it := r.item("Folder Author/Folder Title")
	var book db.Book
	if err := r.d.Get(context.Background(), &book, `SELECT * FROM books WHERE id = ?`, db.Val(it.MediaID)); err != nil {
		t.Fatal(err)
	}
	if db.Val(book.Title) != "Tag Title" || db.Val(book.Subtitle) != "Tag Sub" {
		t.Fatalf("after default precedence: title=%q subtitle=%q", db.Val(book.Title), db.Val(book.Subtitle))
	}
	if got := r.count(`SELECT COUNT(*) FROM authors WHERE name = 'Tag Author'`); got != 1 {
		t.Fatalf("Tag Author count = %d, want 1", got)
	}

	// Change precedence to ["audioMetatags", "folderStructure"]: triggers forced rescan,
	// folderStructure now overrides title and author, keeps subtitle from tags,
	// writes metadata.json, emits items_updated, and sweeps orphaned Tag Author.
	if _, err := r.d.Exec(context.Background(), `UPDATE libraries SET settings = ? WHERE id = 'lib-1'`, `{"metadataPrecedence":["audioMetatags","folderStructure"]}`); err != nil {
		t.Fatal(err)
	}
	r.take()
	res := r.scan(false)
	if res.Updated != 1 {
		t.Fatalf("precedence change scan = %+v, want Updated=1", res)
	}
	if err := r.d.Get(context.Background(), &book, `SELECT * FROM books WHERE id = ?`, db.Val(it.MediaID)); err != nil {
		t.Fatal(err)
	}
	if db.Val(book.Title) != "Folder Title" || db.Val(book.Subtitle) != "Tag Sub" {
		t.Fatalf("after folderStructure last: title=%q subtitle=%q", db.Val(book.Title), db.Val(book.Subtitle))
	}
	if got := r.count(`SELECT COUNT(*) FROM authors WHERE name = 'Tag Author'`); got != 0 {
		t.Fatalf("orphaned Tag Author was not swept: %d", got)
	}
	if got := r.count(`SELECT COUNT(*) FROM authors WHERE name = 'Folder Author'`); got != 1 {
		t.Fatalf("Folder Author count = %d, want 1", got)
	}
	var events []string
	for _, ev := range r.take() {
		events = append(events, ev.Name)
	}
	if !strings.Contains(strings.Join(events, ","), "items_updated") {
		t.Fatalf("expected items_updated in %v", events)
	}
	metaRaw, err := os.ReadFile(filepath.Join(r.meta, "items", it.ID, "metadata.json"))
	if err != nil {
		t.Fatalf("read metadata.json: %v", err)
	}
	if !strings.Contains(string(metaRaw), `"title": "Folder Title"`) {
		t.Fatalf("metadata.json not rewritten: %s", metaRaw)
	}

	// Omitting folderStructure from precedence uses audio tags without folder author/series,
	// while still falling back to folder title when tags have no title.
	if _, err := r.d.Exec(context.Background(), `UPDATE libraries SET settings = ? WHERE id = 'lib-1'`, `{"metadataPrecedence":["audioMetatags"]}`); err != nil {
		t.Fatal(err)
	}
	fakeFFprobe(t, `#!/bin/sh
printf '{"format":{"format_name":"mp3","duration":"5","tags":{}},"streams":[{"codec_type":"audio","codec_name":"mp3","channels":2}]}'`)
	r.write("Other Author/Other Series/Fallback Title/01.mp3", "audio")
	if res := r.scan(true); res.Added != 1 {
		t.Fatalf("scan without folderStructure = %+v", res)
	}
	fb := r.item("Other Author/Other Series/Fallback Title")
	if db.Val(fb.Title) != "Fallback Title" {
		t.Fatalf("fallback title = %q, want Fallback Title", db.Val(fb.Title))
	}
	if got := r.count(`SELECT COUNT(*) FROM authors WHERE name = 'Other Author'`); got != 0 {
		t.Fatalf("Other Author should not be imported when folderStructure is omitted: %d", got)
	}
	if got := r.count(`SELECT COUNT(*) FROM series WHERE name = 'Other Series'`); got != 0 {
		t.Fatalf("Other Series should not be imported when folderStructure is omitted: %d", got)
	}
}

func TestScanMetadataJSONExplicitAbridgedMultiSeriesAndRescanItemUpdated(t *testing.T) {
	r := newRig(t)
	r.write("Author/Multi/01.mp3", "aaaa")
	r.write("Author/Multi/metadata.json", `{"title":"Multi Book","explicit":true,"abridged":true,"series":["First #1","Second #2.5"]}`)
	if res := r.scan(false); res.Added != 1 {
		t.Fatalf("scan = %+v", res)
	}
	it := r.item("Author/Multi")
	var book db.Book
	if err := r.d.Get(context.Background(), &book, `SELECT * FROM books WHERE id = ?`, db.Val(it.MediaID)); err != nil {
		t.Fatal(err)
	}
	if !bool(book.Explicit) || !bool(book.Abridged) {
		t.Fatalf("explicit=%v abridged=%v, want true/true", book.Explicit, book.Abridged)
	}
	var series []struct {
		Name     string  `db:"name"`
		Sequence *string `db:"sequence"`
	}
	if err := r.d.Select(context.Background(), &series, `SELECT s.name, bs.sequence FROM bookSeries bs JOIN series s ON s.id=bs.seriesId WHERE bs.bookId=? ORDER BY bs.createdAt, bs.rowid`, db.Val(it.MediaID)); err != nil {
		t.Fatal(err)
	}
	if len(series) != 2 || series[0].Name != "First" || db.Val(series[0].Sequence) != "1" || series[1].Name != "Second" || db.Val(series[1].Sequence) != "2.5" {
		t.Fatalf("series = %+v", series)
	}

	// WriteMetadata round-trips explicit, abridged, and all series entries.
	metaBytes, err := os.ReadFile(filepath.Join(r.meta, "items", it.ID, "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc := ParseMetadataJSON(metaBytes)
	if doc.Explicit == nil || !*doc.Explicit || doc.Abridged == nil || !*doc.Abridged || len(doc.Series) != 2 {
		t.Fatalf("round-tripped metadata.json = %+v (%s)", doc, metaBytes)
	}

	// Updating metadata.json (same byte length so diffFiles stays unchanged!) and calling
	// POST /api/items/{id}/scan (RescanItem) must report UPDATED, emit item_updated,
	// rewrite metadata.json, and sweep orphaned series via finalize.
	r.write("Author/Multi/metadata.json", `{"title":"Multi Book","explicit":false,"abridged":true,"series":["Third #3"]}`)
	// Restore identical size/mtime? Actually size changed from 88 to 80, so let's also test
	// editing external metadata.json when StoreMetadataWithItem=false so libraryFiles has NO diff!
	r.write("Author/Multi/metadata.json", `{"title":"Multi Book","explicit":true,"abridged":true,"series":["First #1","Second #2.5"]}`)
	// Re-sync stored libraryFiles to current file, then overwrite external metadata.json.
	r.scan(false)
	extMeta := filepath.Join(r.meta, "items", it.ID, "metadata.json")
	if err := os.WriteFile(extMeta, []byte(`{"title":"External Updated","explicit":false,"abridged":false,"series":["Third #3"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Remove in-folder metadata.json? Wait: if in-folder metadata.json exists, it takes priority over extMeta.
	// To test forced rescan with zero libraryFiles diff, update in-folder metadata.json keeping exact size & mtime,
	// OR put the updated metadata in an audio-tag-free external metadata.json!
	// Let's keep same size & mtime on in-folder metadata.json:
	inFolder := filepath.Join(r.root, "Author/Multi/metadata.json")
	origStat, err := os.Stat(inFolder)
	if err != nil {
		t.Fatal(err)
	}
	sameLen := fmt.Sprintf(`{"title":"Multi Book","explicit":false,"abridged":false,"series":["Third #3"]}`)
	if err := os.WriteFile(inFolder, []byte(sameLen+strings.Repeat(" ", int(origStat.Size())-len(sameLen))), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(inFolder, origStat.ModTime(), origStat.ModTime()); err != nil {
		t.Fatal(err)
	}

	r.take()
	w := r.admin("POST", "/api/items/"+it.ID+"/scan", "")
	if w.Code != http.StatusOK {
		t.Fatalf("POST scan = %d %s", w.Code, w.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp["result"] != "UPDATED" {
		t.Fatalf("scan response = %s, want result=UPDATED", w.Body.String())
	}
	if err := r.d.Get(context.Background(), &book, `SELECT * FROM books WHERE id = ?`, db.Val(it.MediaID)); err != nil {
		t.Fatal(err)
	}
	if bool(book.Explicit) || bool(book.Abridged) {
		t.Fatalf("after forced rescan: explicit=%v abridged=%v, want false/false", book.Explicit, book.Abridged)
	}
	if got := r.count(`SELECT COUNT(*) FROM series WHERE name IN ('First','Second')`); got != 0 {
		t.Fatalf("old series not swept by finalize: %d", got)
	}
	if got := r.count(`SELECT COUNT(*) FROM series WHERE name = 'Third'`); got != 1 {
		t.Fatalf("new series count = %d, want 1", got)
	}
	var gotItemUpdated bool
	for _, ev := range r.take() {
		if ev.Name == "item_updated" {
			gotItemUpdated = true
		}
	}
	if !gotItemUpdated {
		t.Fatal("forced item rescan did not emit item_updated")
	}
	rewritten, err := os.ReadFile(extMeta)
	if err != nil {
		t.Fatal(err)
	}
	if doc2 := ParseMetadataJSON(rewritten); doc2.Explicit == nil || *doc2.Explicit || len(doc2.Series) != 1 || doc2.Series[0].Name != "Third" {
		t.Fatalf("metadata.json not rewritten on forced rescan: %s", rewritten)
	}
}

func TestUpdateWatchedPathRenameQueuesOldAndNewPaths(t *testing.T) {
	r := newRig(t)
	oldFile := r.write("Auth/OldBook/01.mp3", "aaaa")
	r.scan(false)
	origID := r.item("Auth/OldBook").ID

	if err := r.s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.take()

	newDir := filepath.Join(r.root, "Auth", "NewBook")
	if err := os.Rename(filepath.Join(r.root, "Auth", "OldBook"), newDir); err != nil {
		t.Fatal(err)
	}
	newFile := filepath.Join(newDir, "01.mp3")
	r.s.UpdateWatchedPathRename("lib-1", newFile, oldFile)

	deadline := time.Now().Add(5 * time.Second)
	for {
		var found bool
		for _, ev := range r.take() {
			if ev.Name == "task_finished" {
				found = true
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("watcher batch for rename never finished")
		}
		time.Sleep(20 * time.Millisecond)
	}

	moved := r.item("Auth/NewBook")
	if moved.ID != origID || moved.IsMissing {
		t.Fatalf("renamed item = %+v, want ID=%s and IsMissing=false", moved, origID)
	}
	if got := r.count(`SELECT COUNT(*) FROM libraryItems`); got != 1 {
		t.Fatalf("libraryItems count = %d, want 1", got)
	}
}
