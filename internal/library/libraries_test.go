package library

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/db/dbtest"
	"monstrobook/internal/events"
	"monstrobook/internal/filterdata"
	"monstrobook/internal/item"
	"monstrobook/internal/settings"
)

type rig struct {
	t       *testing.T
	d       *db.DB
	h       *Handler
	mux     *http.ServeMux
	mu      sync.Mutex
	names   []string
	changed int
	matched []string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, d: dbtest.Fixture(t), mux: http.NewServeMux()}
	store, err := settings.NewStore(context.Background(), r.d, func(string) string { return "" }, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	filters := filterdata.NewCache()
	emit := func(_, name string, _ any) { r.mu.Lock(); r.names = append(r.names, name); r.mu.Unlock() }
	items := item.New(r.d, store, emit, item.Deps{Filters: filters, CoverCacheDir: t.TempDir(), ItemMetadataDir: t.TempDir()})
	r.h = New(r.d, store, func(_, name string, _ any) { r.mu.Lock(); r.names = append(r.names, name); r.mu.Unlock() }, Deps{
		Filters:        filters,
		LibraryChanged: func(string) { r.changed++ },
		QuickMatch: func(_ context.Context, id string, o item.MatchOptions) (item.MatchResult, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.matched = append(r.matched, id+"/"+o.Provider)
			return item.MatchResult{Updated: db.Ptr(true)}, nil
		},
		Items: items,
	})
	t.Cleanup(r.h.Close)
	r.h.Routes(r.mux)
	return r
}

func (r *rig) do(method, target, body, who string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req = req.WithContext(auth.WithUser(req.Context(), auth.NewPrincipal(users[who].row)))
	w := httptest.NewRecorder()
	r.mux.ServeHTTP(w, req)
	return w
}

func (r *rig) count(query string, args ...any) int {
	var n int
	if err := r.d.Get(context.Background(), &n, query, args...); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) eventCount(name string) (n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.names {
		if e == name {
			n++
		}
	}
	return n
}

func TestCreateUpdateRefreshWatchersAfterCommit(t *testing.T) {
	r := newRig(t)
	folder := filepath.Join(t.TempDir(), "new")
	w := r.do("POST", "/api/libraries", `{"name":"New","folders":[{"fullPath":"`+folder+`"}]}`, "root")
	var created map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || w.Code != 200 {
		t.Fatalf("create %d %s", w.Code, w.Body)
	}
	if _, ok := created["lastScanVersion"]; ok || r.changed != 1 || r.eventCount("library_added") != 1 {
		t.Fatalf("create: %v changed=%d", created, r.changed)
	}
	id := created["id"].(string)
	if n := r.count(`SELECT COUNT(*) FROM libraries WHERE id = ? AND extraData IS NULL`, id); n != 1 {
		t.Fatalf("created library extraData must be NULL")
	}
	w = r.do("PATCH", "/api/libraries/"+id, `{"name":"Renamed","settings":{"disableWatcher":true}}`, "root")
	if w.Code != 200 || r.changed != 2 || r.count(`SELECT COUNT(*) FROM libraries WHERE id = ? AND name = 'Renamed' AND settings LIKE '%"disableWatcher":true%'`, id) != 1 {
		t.Fatalf("update %d changed=%d %s", w.Code, r.changed, w.Body)
	}
	// A cron change refreshes watchers; null clears a nullable setting and refreshes again.
	if w := r.do("PATCH", "/api/libraries/"+id, `{"settings":{"autoScanCronExpression":"0 * * * *"}}`, "root"); w.Code != 200 || r.changed != 3 {
		t.Fatalf("cron set %d changed=%d %s", w.Code, r.changed, w.Body)
	}
	if w := r.do("PATCH", "/api/libraries/"+id, `{"settings":{"autoScanCronExpression":null}}`, "root"); w.Code != 200 || r.changed != 4 {
		t.Fatalf("cron clear %d changed=%d %s", w.Code, r.changed, w.Body)
	}
	if w := r.do("PATCH", "/api/libraries/"+id, `{"settings":{"autoScanCronExpression":null}}`, "root"); w.Code != 200 || r.changed != 4 {
		t.Fatalf("cron no-op %d changed=%d %s", w.Code, r.changed, w.Body)
	}
	if r.count(`SELECT COUNT(*) FROM libraries WHERE id = ? AND settings LIKE '%"autoScanCronExpression":null%'`, id) != 1 {
		t.Fatalf("autoScanCronExpression was not cleared to null")
	}
	if w := r.do("PATCH", "/api/libraries/"+id, `{"settings":{"disableWatcher":"x"}}`, "root"); w.Code != 400 {
		t.Fatalf("bad setting type %d", w.Code)
	}
	for _, c := range []struct{ method, target, who string }{{"POST", "/api/libraries", "editor"}, {"PATCH", "/api/libraries/" + id, "editor"}, {"DELETE", "/api/libraries/" + id, "editor"}, {"POST", "/api/libraries/order", "editor"}} {
		if w := r.do(c.method, c.target, `{}`, c.who); w.Code != 403 {
			t.Errorf("%s %s by %s: %d", c.method, c.target, c.who, w.Code)
		}
	}
}

// Removing the only folder deletes the folder row and its items, refreshes the
// watchers once and emits library_updated once; repeating it changes nothing.
func TestFolderRemovalOnlyDeletesAndRefreshesOnce(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 2; i++ {
		if w := r.do("PATCH", "/api/libraries/"+bookLib, `{"folders":[]}`, "root"); w.Code != 200 {
			t.Fatalf("pass %d: %d %s", i, w.Code, w.Body)
		}
	}
	if r.count(`SELECT COUNT(*) FROM libraryFolders WHERE libraryId = ?`, bookLib) != 0 || r.count(`SELECT COUNT(*) FROM libraryItems WHERE libraryId = ?`, bookLib) != 0 {
		t.Fatal("folder or items remain")
	}
	if r.changed != 1 || r.eventCount("library_updated") != 1 || r.eventCount("item_removed") != 5 {
		t.Fatalf("changed=%d updated=%d removed=%d", r.changed, r.eventCount("library_updated"), r.eventCount("item_removed"))
	}
}

func TestFolderRemovalFailureKeepsFolder(t *testing.T) {
	r := newRig(t)
	if _, err := r.d.Exec(context.Background(), `CREATE TRIGGER fail_delete BEFORE DELETE ON libraryItems BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	if w := r.do("PATCH", "/api/libraries/"+bookLib, `{"folders":[]}`, "root"); w.Code != 500 {
		t.Fatalf("status %d", w.Code)
	}
	if r.count(`SELECT COUNT(*) FROM libraryFolders WHERE libraryId = ?`, bookLib) != 1 || r.changed != 0 || r.eventCount("library_updated") != 0 {
		t.Fatal("a failed removal changed state or announced")
	}
}

func TestDeleteLibraryIsOneTransactionWithEffectsAfter(t *testing.T) {
	r := newRig(t)
	if w := r.do("DELETE", "/api/libraries/"+bookLib, "", "root"); w.Code != 200 {
		t.Fatalf("status %d %s", w.Code, w.Body)
	}
	for _, q := range []string{`SELECT COUNT(*) FROM libraryItems WHERE libraryId = '` + bookLib + `'`, `SELECT COUNT(*) FROM books`, `SELECT COUNT(*) FROM authors`, `SELECT COUNT(*) FROM series`, `SELECT COUNT(*) FROM collections`, `SELECT COUNT(*) FROM playbackSessions WHERE libraryId = '` + bookLib + `'`} {
		if n := r.count(q); n != 0 {
			t.Errorf("%s = %d", q, n)
		}
	}
	if r.count(`SELECT COUNT(*) FROM playbackSessions`) != 7 || r.count(`SELECT displayOrder FROM libraries WHERE id = ?`, podcastLib) != 1 {
		t.Error("sessions must stay without a library; the other library is renumbered to 1")
	}
	if r.eventCount("library_removed") != 1 || r.eventCount("item_removed") != 5 || r.changed != 1 {
		t.Errorf("events %v changed=%d", r.names, r.changed)
	}
	if w := r.do("DELETE", "/api/libraries/"+bookLib, "", "root"); w.Code != 404 {
		t.Errorf("second delete %d", w.Code)
	}
}

func TestListWithStatsReturnsCompactShape(t *testing.T) {
	r := newRig(t)
	w := r.do("GET", "/api/libraries?include=stats", "", "root")
	if w.Code != 200 {
		t.Fatalf("list stats: %d %s", w.Code, w.Body)
	}
	var payload struct {
		Libraries []struct {
			ID    string         `json:"id"`
			Stats map[string]any `json:"stats"`
		} `json:"libraries"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Libraries) == 0 {
		t.Fatal("expected libraries")
	}
	for _, lib := range payload.Libraries {
		for _, wantKey := range []string{"totalSize", "totalDuration", "numAudioFiles", "totalItems"} {
			if _, ok := lib.Stats[wantKey]; !ok {
				t.Errorf("lib %s missing compact stats key %q: %v", lib.ID, wantKey, lib.Stats)
			}
		}
		for _, dropKey := range []string{"authorsWithCount", "genresWithCount", "largestItems", "longestItems", "numAudioTracks", "totalAuthors", "totalGenres"} {
			if _, ok := lib.Stats[dropKey]; ok {
				t.Errorf("lib %s unexpected full stats key %q: %v", lib.ID, dropKey, lib.Stats)
			}
		}
	}
	// Full stats endpoint still includes the full fields.
	full := r.do("GET", "/api/libraries/"+bookLib+"/stats", "", "root")
	var fullStats map[string]any
	if err := json.Unmarshal(full.Body.Bytes(), &fullStats); err != nil || full.Code != 200 {
		t.Fatalf("full stats: %d %v", full.Code, err)
	}
	if _, ok := fullStats["authorsWithCount"]; !ok {
		t.Errorf("full stats missing authorsWithCount: %v", fullStats)
	}
}

func TestOrderIsAllOrNothing(t *testing.T) {
	r := newRig(t)
	if w := r.do("POST", "/api/libraries/order", `[{"id":"`+bookLib+`","newOrder":9},{"id":"nope","newOrder":1}]`, "root"); w.Code != 400 {
		t.Fatalf("status %d", w.Code)
	}
	if r.count(`SELECT displayOrder FROM libraries WHERE id = ?`, bookLib) != 1 {
		t.Error("a failed order changed a library")
	}
}

func TestMatchAllIsAdminOnlyAndFinishesItsTask(t *testing.T) {
	r := newRig(t)
	if w := r.do("GET", "/api/libraries/"+bookLib+"/matchall", "", "listener"); w.Code != 403 {
		t.Fatalf("non-admin %d", w.Code)
	}
	if w := r.do("GET", "/api/libraries/"+bookLib+"/matchall", "", "root"); w.Code != 200 {
		t.Fatalf("admin %d", w.Code)
	}
	for deadline := time.Now().Add(3 * time.Second); r.eventCount("task_finished") == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("task did not finish")
		}
	}
	if len(r.matched) != 5 { // no fixture book has an ASIN or ISBN, so none is skipped
		t.Errorf("matched %v", r.matched)
	}
}

func TestLimitedUserCannotOpenOtherLibraries(t *testing.T) {
	r := newRig(t)
	for _, target := range []string{"", "/stats", "/narrators", "/authors", "/filterdata"} {
		if w := r.do("GET", "/api/libraries/"+bookLib+target, "", "limited"); w.Code != 403 {
			t.Errorf("%s: %d", target, w.Code)
		}
	}
	if w := r.do("GET", "/api/libraries", "", "limited"); !strings.Contains(w.Body.String(), podcastLib) || strings.Contains(w.Body.String(), bookLib) {
		t.Errorf("list: %s", w.Body)
	}
}

type testUser struct{ row db.User }

var users = func() map[string]testUser {
	all := db.Permissions{Download: true, AccessAllLibraries: true, AccessAllTags: true, AccessExplicitContent: true}
	root, editor, limited := all, all, all
	root.Update, root.Delete, root.Upload = true, true, true
	editor.Update = true
	limited.AccessAllLibraries, limited.LibrariesAccessible = false, []string{podcastLib}
	user := func(p db.Permissions, userType, id string) testUser {
		return testUser{db.User{ID: id, Username: db.Ptr(id), Type: db.Ptr(userType), IsActive: true, Permissions: db.JSON[db.Permissions]{V: p}}}
	}
	return map[string]testUser{"root": user(root, "root", "u-root"), "listener": user(all, "user", "u-listener"), "editor": user(editor, "user", "u-editor"), "limited": user(limited, "user", "u-limited")}
}()

const (
	bookLib    = "51bf3bdf-f246-4f7d-b0a6-9059e4d0ed41"
	podcastLib = "61d2b487-8714-4575-ad70-147fd4ee924b"
)

// A failure after the item rows were deleted rolls the whole library delete
// back: every row stays and nothing is announced.
func TestDeleteLibraryRollsBackItemRows(t *testing.T) {
	r := newRig(t)
	if _, err := r.d.Exec(context.Background(), `CREATE TRIGGER fail_lib BEFORE DELETE ON libraries BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	if w := r.do("DELETE", "/api/libraries/"+bookLib, "", "root"); w.Code != 500 {
		t.Fatalf("status %d", w.Code)
	}
	if r.count(`SELECT COUNT(*) FROM libraryItems WHERE libraryId = ?`, bookLib) != 5 || r.count(`SELECT COUNT(*) FROM books`) != 5 || r.count(`SELECT COUNT(*) FROM collections`) != 1 || len(r.names) != 0 || r.changed != 0 {
		t.Fatalf("state changed: events %v", r.names)
	}
}

func TestMatchAllCloseCancelsWaitsAndEmitsTaskFinished(t *testing.T) {
	d := dbtest.Fixture(t)
	store, err := settings.NewStore(context.Background(), d, func(string) string { return "" }, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	filters := filterdata.NewCache()
	var (
		mu       sync.Mutex
		finished []events.Task
		started  int
	)
	emit := func(_, name string, payload any) {
		mu.Lock()
		defer mu.Unlock()
		switch name {
		case "task_started":
			started++
		case "task_finished":
			if task, ok := payload.(events.Task); ok {
				finished = append(finished, task)
			}
		}
	}
	entered := make(chan struct{}, 1)
	doneQuick := make(chan struct{})
	items := item.New(d, store, emit, item.Deps{Filters: filters, CoverCacheDir: t.TempDir(), ItemMetadataDir: t.TempDir()})
	h := New(d, store, emit, Deps{
		Filters: filters,
		Items:   items,
		QuickMatch: func(ctx context.Context, _ string, _ item.MatchOptions) (item.MatchResult, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-ctx.Done()
			close(doneQuick)
			return item.MatchResult{}, ctx.Err()
		},
	})
	mux := http.NewServeMux()
	h.Routes(mux)

	call := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/api/libraries/"+bookLib+"/matchall", nil)
		req = req.WithContext(auth.WithUser(req.Context(), auth.NewPrincipal(users["root"].row)))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}

	if w := call(); w.Code != 200 {
		t.Fatalf("first matchall: %d", w.Code)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("QuickMatch was never called")
	}
	// Duplicate call while running is ignored.
	if w := call(); w.Code != 200 {
		t.Fatalf("duplicate matchall: %d", w.Code)
	}

	h.Close()
	select {
	case <-doneQuick:
	default:
		t.Fatal("Close returned before QuickMatch finished")
	}

	// Calls after Close do not start a new task.
	if w := call(); w.Code != 200 {
		t.Fatalf("post-close matchall: %d", w.Code)
	}

	mu.Lock()
	defer mu.Unlock()
	if started != 1 || len(finished) != 1 {
		t.Fatalf("started=%d finished=%d, want 1/1", started, len(finished))
	}
	if !finished[0].IsFinished || finished[0].DescriptionKey == nil || *finished[0].DescriptionKey != "MessageTaskCanceledByUser" {
		t.Fatalf("unexpected finished task: %+v", finished[0])
	}
}

func TestMatchAllFailureEmitsTaskFinished(t *testing.T) {
	d := dbtest.Fixture(t)
	store, err := settings.NewStore(context.Background(), d, func(string) string { return "" }, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	filters := filterdata.NewCache()
	var (
		mu       sync.Mutex
		finished []events.Task
	)
	emit := func(_, name string, payload any) {
		if name == "task_finished" {
			if task, ok := payload.(events.Task); ok {
				mu.Lock()
				finished = append(finished, task)
				mu.Unlock()
			}
		}
	}
	items := item.New(d, store, emit, item.Deps{Filters: filters, CoverCacheDir: t.TempDir(), ItemMetadataDir: t.TempDir()})
	h := New(d, store, emit, Deps{Filters: filters, Items: items})
	t.Cleanup(h.Close)

	// Force selectAll in matchLibraryItems to fail by using an already-canceled context.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var lib db.Library
	if err := d.Get(context.Background(), &lib, `SELECT * FROM libraries WHERE id = ?`, bookLib); err != nil {
		t.Fatal(err)
	}
	h.matchLibraryItems(ctx, Scope{Library: lib, User: auth.NewPrincipal(users["root"].row)})

	mu.Lock()
	defer mu.Unlock()
	if len(finished) != 1 || !finished[0].IsFinished || !finished[0].IsFailed {
		t.Fatalf("expected failed finished task, got %+v", finished)
	}
}

func TestAuthorsPagedAndUnpaged(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.d.Exec(ctx, `INSERT INTO authors(id,name,lastFirst,libraryId,createdAt,updatedAt) VALUES('zero-books','Zero Author','Author, Zero',?,'2024-01-01 00:00:00.000 +00:00','2024-01-01 00:00:00.000 +00:00')`, bookLib); err != nil {
		t.Fatal(err)
	}

	type authorEntry struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		NumBooks int    `json:"numBooks"`
	}
	// Unpaged root includes 0-book author.
	w := r.do("GET", "/api/libraries/"+bookLib+"/authors?sort=name", "", "root")
	if w.Code != 200 {
		t.Fatalf("unpaged: %d %s", w.Code, w.Body)
	}
	var unpaged struct {
		Authors []authorEntry `json:"authors"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &unpaged); err != nil {
		t.Fatal(err)
	}
	if len(unpaged.Authors) != 4 {
		t.Fatalf("unpaged count = %d, want 4", len(unpaged.Authors))
	}

	// Paged root matches unpaged order across pages, and out-of-range page returns empty non-nil results.
	var collected []authorEntry
	for page := 0; page < 2; page++ {
		pw := r.do("GET", "/api/libraries/"+bookLib+"/authors?sort=name&limit=2&page="+string(rune('0'+page)), "", "root")
		if pw.Code != 200 {
			t.Fatalf("page %d: %d %s", page, pw.Code, pw.Body)
		}
		var paged struct {
			Results []authorEntry `json:"results"`
			Total   int           `json:"total"`
			Limit   int           `json:"limit"`
			Page    int           `json:"page"`
			SortBy  string        `json:"sortBy"`
		}
		if err := json.Unmarshal(pw.Body.Bytes(), &paged); err != nil {
			t.Fatal(err)
		}
		if paged.Total != 4 || paged.Limit != 2 || paged.Page != page || paged.SortBy != "name" || len(paged.Results) != 2 {
			t.Fatalf("page %d: %+v", page, paged)
		}
		collected = append(collected, paged.Results...)
	}
	if !slices.Equal(collected, unpaged.Authors) {
		t.Fatalf("paged %+v != unpaged %+v", collected, unpaged.Authors)
	}

	// Non-admin paged excludes 0-book author; out-of-range page keeps total=3 and results=[].
	pw := r.do("GET", "/api/libraries/"+bookLib+"/authors?sort=numBooks&desc=1&limit=2&page=5", "", "listener")
	if pw.Code != 200 {
		t.Fatalf("listener out-of-range: %d %s", pw.Code, pw.Body)
	}
	var emptyPage struct {
		Results  []authorEntry `json:"results"`
		Total    int           `json:"total"`
		SortDesc bool          `json:"sortDesc"`
	}
	if err := json.Unmarshal(pw.Body.Bytes(), &emptyPage); err != nil {
		t.Fatal(err)
	}
	if emptyPage.Total != 3 || !emptyPage.SortDesc || emptyPage.Results == nil || len(emptyPage.Results) != 0 {
		t.Fatalf("emptyPage = %+v", emptyPage)
	}
}

func TestNarratorsDedupeAndSort(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()

	// Fetch existing books in bookLib and assign 0, 1, 2 (dup/empty), and 3+ narrators + natural/case ties.
	var bookIDs []string
	if err := r.d.Select(ctx, &bookIDs, `SELECT b.id FROM books b JOIN libraryItems li ON li.mediaId=b.id WHERE li.libraryId=? ORDER BY b.rowid`, bookLib); err != nil {
		t.Fatal(err)
	}
	if len(bookIDs) < 5 {
		t.Fatalf("expected at least 5 books in fixture, got %d", len(bookIDs))
	}
	updates := []struct {
		id  string
		val any
	}{
		{bookIDs[0], `["Narrator 10"]`},                           // 1 narrator
		{bookIDs[1], `["Narrator 2", "Narrator 2"]`},              // 2 narrators (duplicate -> count once)
		{bookIDs[2], `["", "john"]`},                              // 2 narrators (empty + lowercase)
		{bookIDs[3], `["John", "Narrator 2", "Zed", "John", ""]`}, // 3+ narrators (duplicate + empty)
		{bookIDs[4], `[]`},                                        // empty array (excluded by SQL filter)
	}
	for _, u := range updates {
		if _, err := r.d.Exec(ctx, `UPDATE books SET narrators=? WHERE id=?`, u.val, u.id); err != nil {
			t.Fatal(err)
		}
	}

	w := r.do("GET", "/api/libraries/"+bookLib+"/narrators", "", "root")
	if w.Code != 200 {
		t.Fatalf("narrators: %d %s", w.Code, w.Body)
	}
	var got struct {
		Narrators []struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			NumBooks int    `json:"numBooks"`
		} `json:"narrators"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	type wantEntry struct {
		name string
		n    int
	}
	// NaturalBaseCompare orders "John"/"john" equal -> cmp.Compare breaks tie ("John" < "john");
	// "Narrator 2" < "Narrator 10" numerically; "Zed" last.
	want := []wantEntry{
		{"John", 1},
		{"john", 1},
		{"Narrator 2", 2},
		{"Narrator 10", 1},
		{"Zed", 1},
	}
	if len(got.Narrators) != len(want) {
		t.Fatalf("got %+v, want %+v", got.Narrators, want)
	}
	for i, wEntry := range want {
		if got.Narrators[i].Name != wEntry.name || got.Narrators[i].NumBooks != wEntry.n {
			t.Fatalf("idx %d: got %+v, want %+v (all=%+v)", i, got.Narrators[i], wEntry, got.Narrators)
		}
	}
}

func TestCountJSONArray(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want int
	}{
		{"nil", nil, 0},
		{"empty", []byte(""), 0},
		{"spaces", []byte(" \t\r\n "), 0},
		{"empty_array", []byte("[]"), 0},
		{"empty_array_ws", []byte(" [ \n\t\r ] "), 0},
		{"object", []byte(`{"a":1}`), 0},
		{"string", []byte(`"[1,2]"`), 0},
		{"number", []byte("123"), 0},
		{"bool", []byte("true"), 0},
		{"null", []byte("null"), 0},
		{"one_scalar", []byte("[1]"), 1},
		{"scalars", []byte(` [ 1 , "a" , true , false , null ] `), 5},
		{"nested", []byte(`[{"a":1,"b":[2,3]},{"c":{"d":[4]},"e":"x,y[z]"}]`), 2},
		{"escapes", []byte(`["a\"b","c\\","d\\\"e","f\\\\\"g"]`), 4},
		{"audiofiles_sample", []byte(`[{"index":1,"ino":"1","metadata":{"filename":"01 \"Intro\"\\a.mp3"},"chapters":[{"id":0,"start":0,"end":10}]},{"index":2,"ino":"2"}]`), 2},
		{"truncated_open", []byte("["), 0},
		{"truncated_elem", []byte("[1"), 0},
		{"truncated_obj", []byte(`[{"a":1}`), 0},
		{"unterminated_str", []byte(`["abc`), 0},
		{"trailing_backslash", []byte(`["abc\`), 0},
		{"trailing_comma", []byte("[1,]"), 0},
		{"leading_comma", []byte("[,]"), 0},
		{"double_comma", []byte("[1,,2]"), 0},
		{"missing_comma_num", []byte("[1 2]"), 0},
		{"missing_comma_str", []byte(`["a" "b"]`), 0},
		{"missing_comma_obj", []byte("[{} {}]"), 0},
		{"mismatch_obj_close", []byte("[{]"), 0},
		{"mismatch_nested", []byte("[[}]"), 0},
		{"stray_brace", []byte("[}]"), 0},
		{"trailing_garbage_empty", []byte("[] x"), 0},
		{"trailing_garbage", []byte("[1] 2"), 0},
		{"trailing_comma_outside", []byte("[1],"), 0},
		{"top_colon", []byte("[:]"), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := countJSONArray(tc.in); got != tc.want {
				t.Fatalf("countJSONArray(%q) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}

	sample := []byte(`[{"index":1,"metadata":{"filename":"01 \"Intro\"\\a.mp3"},"chapters":[{"id":0}]},{"index":2}]`)
	if allocs := testing.AllocsPerRun(100, func() {
		if countJSONArray(sample) != 2 {
			t.Fatal("unexpected count")
		}
	}); allocs != 0 {
		t.Fatalf("countJSONArray allocs = %v, want 0", allocs)
	}
}

func TestBookStatsChunkedAndEmpty(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()

	// Create an empty book library first and verify empty stats shape.
	w := r.do("POST", "/api/libraries", `{"name":"Empty","folders":[]}`, "root")
	if w.Code != 200 {
		t.Fatalf("create empty lib: %d %s", w.Code, w.Body)
	}
	var emptyLib struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &emptyLib); err != nil {
		t.Fatal(err)
	}
	ew := r.do("GET", "/api/libraries/"+emptyLib.ID+"/stats", "", "root")
	if ew.Code != 200 {
		t.Fatalf("empty stats: %d %s", ew.Code, ew.Body)
	}
	var emptyStats BookStats
	if err := json.Unmarshal(ew.Body.Bytes(), &emptyStats); err != nil {
		t.Fatal(err)
	}
	if emptyStats.TotalItems != 0 || emptyStats.NumAudioTracks != 0 ||
		emptyStats.GenresWithCount == nil || emptyStats.LongestItems == nil ||
		emptyStats.LargestItems == nil || emptyStats.AuthorsWithCount == nil {
		t.Fatalf("unexpected empty stats: %+v", emptyStats)
	}

	// Populate >2 chunks (520 books) into the empty library inside a single transaction.
	const totalBooks = 520
	stamp := db.Now()
	var wantTracks, wantSize int64
	var wantDuration float64
	if err := r.d.Tx(ctx, func(txCtx context.Context) error {
		for i := 0; i < totalBooks; i++ {
			bookID := fmt.Sprintf("bulk-book-%04d", i)
			itemID := fmt.Sprintf("bulk-item-%04d", i)
			size := int64(1000 + i*10)
			dur := float64(60 + i)
			var audioFiles any
			var genres any
			switch i % 4 {
			case 0:
				audioFiles = nil
				genres = `["Sci-Fi"]`
			case 1:
				audioFiles = `[]`
				genres = `["Sci-Fi","Fantasy"]`
			case 2:
				audioFiles = `[{"index":1,"metadata":{"filename":"a\"b\\c.mp3"}}]`
				wantTracks += 1
				genres = `[]`
			case 3:
				audioFiles = `[{"index":1,"chapters":[{"id":1}]},{"index":2},{"index":3}]`
				wantTracks += 3
				genres = nil
			}
			wantSize += size
			wantDuration += dur
			if _, err := r.d.Exec(txCtx, `INSERT INTO books(id,title,duration,audioFiles,genres,createdAt,updatedAt) VALUES(?,?,?,?,?,?,?)`,
				bookID, fmt.Sprintf("Book %04d", i), dur, audioFiles, genres, stamp, stamp); err != nil {
				return err
			}
			if _, err := r.d.Exec(txCtx, `INSERT INTO libraryItems(id,path,relPath,mediaId,mediaType,isFile,isMissing,isInvalid,size,libraryFiles,extraData,libraryId,createdAt,updatedAt) VALUES(?,?,?,?,'book',0,0,0,?,'[]','{}',?,?,?)`,
				itemID, "/bulk/"+bookID, bookID, bookID, size, emptyLib.ID, stamp, stamp); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	sw := r.do("GET", "/api/libraries/"+emptyLib.ID+"/stats", "", "root")
	if sw.Code != 200 {
		t.Fatalf("bulk stats: %d %s", sw.Code, sw.Body)
	}
	var got BookStats
	if err := json.Unmarshal(sw.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.TotalItems != totalBooks {
		t.Fatalf("TotalItems = %d, want %d", got.TotalItems, totalBooks)
	}
	if got.NumAudioTracks != wantTracks {
		t.Fatalf("NumAudioTracks = %d, want %d", got.NumAudioTracks, wantTracks)
	}
	if got.TotalSize != wantSize {
		t.Fatalf("TotalSize = %d, want %d", got.TotalSize, wantSize)
	}
	if got.TotalDuration != wantDuration {
		t.Fatalf("TotalDuration = %v, want %v", got.TotalDuration, wantDuration)
	}
	if got.TotalGenres != 2 || len(got.GenresWithCount) != 2 ||
		got.GenresWithCount[0] != (genreCount{Genre: "Sci-Fi", Count: 260}) ||
		got.GenresWithCount[1] != (genreCount{Genre: "Fantasy", Count: 130}) {
		t.Fatalf("GenresWithCount = %+v", got.GenresWithCount)
	}
	if len(got.LongestItems) != 10 || got.LongestItems[0].ID != "bulk-item-0519" || got.LongestItems[9].ID != "bulk-item-0510" {
		t.Fatalf("LongestItems = %+v", got.LongestItems)
	}
	if len(got.LargestItems) != 10 || got.LargestItems[0].ID != "bulk-item-0519" || got.LargestItems[9].ID != "bulk-item-0510" {
		t.Fatalf("LargestItems = %+v", got.LargestItems)
	}
}

func TestScopeOverflow(t *testing.T) {
	s := Scope{Page: 3037000500, Limit: 3037000500}
	if got := s.Offset(); got <= 0 {
		t.Fatalf("Scope.Offset() overflowed to %d", got)
	}
}

func TestLibraryDownloadEnforcesRootsAndSkipsSymlinks(t *testing.T) {
	r := newRig(t)
	libDir := t.TempDir()
	bookDir := filepath.Join(libDir, "book-a")
	if err := os.MkdirAll(bookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bookDir, "ch1.mp3"), []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(bookDir, "leak.txt")); err != nil {
		t.Fatal(err)
	}

	var itemIDs []string
	if err := r.d.Select(context.Background(), &itemIDs, `SELECT id FROM libraryItems WHERE libraryId = ? ORDER BY id LIMIT 2`, bookLib); err != nil || len(itemIDs) < 2 {
		t.Fatalf("select items: %v (%d)", err, len(itemIDs))
	}
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{`UPDATE libraryFolders SET path = ? WHERE libraryId = ?`, []any{libDir, bookLib}},
		{`UPDATE libraryItems SET path = ? WHERE id = ?`, []any{bookDir, itemIDs[0]}},
		{`UPDATE libraryItems SET path = ? WHERE id = ?`, []any{outside, itemIDs[1]}},
	} {
		if _, err := r.d.Exec(context.Background(), stmt.q, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}

	w := r.do("GET", "/api/libraries/"+bookLib+"/download?ids="+itemIDs[0]+","+itemIDs[1], "", "root")
	if w.Code != http.StatusOK {
		t.Fatalf("download = %d %s, want 200", w.Code, w.Body)
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatalf("zip decode: %v", err)
	}
	if len(zr.File) != 1 || zr.File[0].Name != "book-a/ch1.mp3" {
		t.Fatalf("zip entries = %v, want only [book-a/ch1.mp3]", zr.File)
	}
}

func TestMediaTypeValidationAndFolderRemovalTransaction(t *testing.T) {
	r := newRig(t)
	dir := filepath.ToSlash(t.TempDir())
	if w := r.do("POST", "/api/libraries", fmt.Sprintf(`{"name":"Bad","mediaType":"video","folders":[{"fullPath":%q}]}`, dir), "root"); w.Code != 400 {
		t.Fatalf("create invalid mediaType: %d %s, want 400", w.Code, w.Body)
	}
	if w := r.do("PATCH", "/api/libraries/"+bookLib, `{"mediaType":"video"}`, "root"); w.Code != 400 {
		t.Fatalf("update invalid mediaType: %d %s, want 400", w.Code, w.Body)
	}
	// Non-empty library cannot change mediaType.
	if w := r.do("PATCH", "/api/libraries/"+bookLib, `{"mediaType":"podcast"}`, "root"); w.Code != 400 {
		t.Fatalf("change mediaType with items: %d %s, want 400", w.Code, w.Body)
	}
	// Empty library can change mediaType.
	w := r.do("POST", "/api/libraries", fmt.Sprintf(`{"name":"Empty","mediaType":"book","folders":[{"fullPath":%q}]}`, dir), "root")
	if w.Code != 200 {
		t.Fatalf("create empty: %d %s", w.Code, w.Body)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if w := r.do("PATCH", "/api/libraries/"+created.ID, `{"mediaType":"podcast"}`, "root"); w.Code != 200 {
		t.Fatalf("change empty library mediaType: %d %s", w.Code, w.Body)
	}

	// If deleting the libraryFolder fails, item deletions in the same tx must roll back cleanly.
	if _, err := r.d.Exec(context.Background(), `CREATE TRIGGER fail_folder_delete BEFORE DELETE ON libraryFolders BEGIN SELECT RAISE(ABORT,'folder fail'); END`); err != nil {
		t.Fatal(err)
	}
	beforeItems := r.count(`SELECT COUNT(*) FROM libraryItems WHERE libraryId = ?`, bookLib)
	r.mu.Lock()
	r.names = nil
	r.mu.Unlock()
	if w := r.do("PATCH", "/api/libraries/"+bookLib, `{"folders":[]}`, "root"); w.Code != 500 {
		t.Fatalf("folder delete trigger: %d %s, want 500", w.Code, w.Body)
	}
	if afterItems := r.count(`SELECT COUNT(*) FROM libraryItems WHERE libraryId = ?`, bookLib); afterItems != beforeItems {
		t.Fatalf("items after failed folder delete = %d, want %d", afterItems, beforeItems)
	}
	if r.eventCount("item_removed") != 0 || r.eventCount("library_updated") != 0 {
		t.Fatalf("failed folder delete emitted events: %v", r.names)
	}
}

func TestDeleteLibraryCleansPolymorphicFeedsAndAuthorImages(t *testing.T) {
	r := newRig(t)
	imageCache := t.TempDir()
	r.h.deps.ImageCacheDir = imageCache
	authorImg := filepath.Join(t.TempDir(), "author.jpg")

	var authorID, seriesID, colID string
	if err := r.d.Get(context.Background(), &authorID, `SELECT id FROM authors WHERE libraryId = ? LIMIT 1`, bookLib); err != nil {
		t.Fatal(err)
	}
	if err := r.d.Get(context.Background(), &seriesID, `SELECT id FROM series WHERE libraryId = ? LIMIT 1`, bookLib); err != nil {
		t.Fatal(err)
	}
	colID = "col-del-lib"
	now := "2024-01-01 00:00:00.000 +00:00"
	cachedImg := filepath.Join(imageCache, authorID+"_400.jpeg")
	if err := os.WriteFile(authorImg, []byte("img"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachedImg, []byte("cache"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{`UPDATE authors SET imagePath = ? WHERE id = ?`, []any{authorImg, authorID}},
		{`INSERT INTO collections(id,name,libraryId,createdAt,updatedAt) VALUES(?,'Col',?,?,?)`, []any{colID, bookLib, now, now}},
		{`INSERT INTO feeds(id,slug,entityType,entityId,createdAt,updatedAt) VALUES('feed-series','s','series',?,?,?),('feed-col','c','collection',?,?,?)`, []any{seriesID, now, now, colID, now, now}},
		{`INSERT INTO feedEpisodes(id,title,createdAt,updatedAt,feedId) VALUES('fe-series','E1',?,?,'feed-series'),('fe-col','E2',?,?,'feed-col')`, []any{now, now, now, now}},
	} {
		if _, err := r.d.Exec(context.Background(), stmt.q, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}

	if w := r.do("DELETE", "/api/libraries/"+bookLib, "", "root"); w.Code != 200 {
		t.Fatalf("delete library: %d %s", w.Code, w.Body)
	}
	if n := r.count(`SELECT COUNT(*) FROM feeds WHERE id IN ('feed-series','feed-col')`); n != 0 {
		t.Errorf("polymorphic series/collection feeds remain: %d", n)
	}
	if n := r.count(`SELECT COUNT(*) FROM feedEpisodes WHERE id IN ('fe-series','fe-col')`); n != 0 {
		t.Errorf("feedEpisodes remain: %d", n)
	}
	if _, err := os.Stat(authorImg); !os.IsNotExist(err) {
		t.Errorf("author image file remained: %v", err)
	}
	if _, err := os.Stat(cachedImg); !os.IsNotExist(err) {
		t.Errorf("author cached image remained: %v", err)
	}
}

func TestRemoveIssuesSweepsAndInvalidatesOnPartialFailure(t *testing.T) {
	r := newRig(t)
	var itemIDs []string
	if err := r.d.Select(context.Background(), &itemIDs, `SELECT id FROM libraryItems WHERE libraryId = ? ORDER BY id LIMIT 2`, bookLib); err != nil || len(itemIDs) < 2 {
		t.Fatalf("items: %v", err)
	}
	now := "2024-01-01 00:00:00.000 +00:00"
	orphanAuthor := "author-orphan-issues"
	if _, err := r.d.Exec(context.Background(), `INSERT INTO authors(id,name,libraryId,createdAt,updatedAt) VALUES(?,'Orphan Issues',?,?,?)`, orphanAuthor, bookLib, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.Exec(context.Background(), `UPDATE bookAuthors SET authorId = ? WHERE bookId = (SELECT mediaId FROM libraryItems WHERE id = ?)`, orphanAuthor, itemIDs[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.Exec(context.Background(), `UPDATE libraryItems SET isMissing = 1 WHERE id IN (?, ?)`, itemIDs[0], itemIDs[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := r.h.deps.Filters.Get(context.Background(), r.d, bookLib, "book"); err != nil {
		t.Fatal(err)
	}
	// Fail deletion of the second missing item after the first commits.
	if _, err := r.d.Exec(context.Background(), fmt.Sprintf(`CREATE TRIGGER fail_second_issue BEFORE DELETE ON libraryItems WHEN OLD.id = '%s' BEGIN SELECT RAISE(ABORT,'issue fail'); END`, itemIDs[1])); err != nil {
		t.Fatal(err)
	}

	if w := r.do("DELETE", "/api/libraries/"+bookLib+"/issues", "", "root"); w.Code != 500 {
		t.Fatalf("removeIssues: %d %s, want 500", w.Code, w.Body)
	}
	if n := r.count(`SELECT COUNT(*) FROM authors WHERE id = ?`, orphanAuthor); n != 0 {
		t.Errorf("orphaned author from first deleted issue was not swept")
	}
	fd, err := r.h.deps.Filters.Get(context.Background(), r.d, bookLib, "book")
	if err != nil {
		t.Fatal(err)
	}
	if fd.NumIssues != 1 {
		t.Errorf("NumIssues after partial removeIssues = %d, want 1 (cache must be invalidated)", fd.NumIssues)
	}
}

func TestRemoveMetadataEnforcesRootsAndPrunesLibraryFiles(t *testing.T) {
	r := newRig(t)
	libDir := t.TempDir()
	bookDir := filepath.Join(libDir, "book")
	outsideDir := t.TempDir()
	insideMeta := filepath.Join(bookDir, "metadata.json")
	insideAudio := filepath.Join(bookDir, "01.mp3")
	outsideMeta := filepath.Join(outsideDir, "metadata.json")
	for _, f := range []string{insideMeta, insideAudio, outsideMeta} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var itemIDs []string
	if err := r.d.Select(context.Background(), &itemIDs, `SELECT id FROM libraryItems WHERE libraryId = ? ORDER BY id LIMIT 2`, bookLib); err != nil || len(itemIDs) < 2 {
		t.Fatal(err)
	}
	if _, err := r.d.Exec(context.Background(), `UPDATE libraryFolders SET path = ? WHERE libraryId = ?`, libDir, bookLib); err != nil {
		t.Fatal(err)
	}
	files0 := fmt.Sprintf(`[{"ino":"a1","metadata":{"filename":"01.mp3","ext":".mp3","path":%q}},{"ino":"m1","metadata":{"filename":"metadata.json","ext":".json","path":%q}}]`, insideAudio, insideMeta)
	files1 := fmt.Sprintf(`[{"ino":"m2","metadata":{"filename":"metadata.json","ext":".json","path":%q}}]`, outsideMeta)
	if _, err := r.d.Exec(context.Background(), `UPDATE libraryItems SET libraryFiles = ? WHERE id = ?`, files0, itemIDs[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.Exec(context.Background(), `UPDATE libraryItems SET libraryFiles = ? WHERE id = ?`, files1, itemIDs[1]); err != nil {
		t.Fatal(err)
	}

	w := r.do("POST", "/api/libraries/"+bookLib+"/remove-metadata", "", "root")
	if w.Code != 200 {
		t.Fatalf("remove-metadata: %d %s", w.Code, w.Body)
	}
	var res struct {
		Found   int `json:"found"`
		Removed int `json:"removed"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Found != 2 || res.Removed != 1 {
		t.Fatalf("result = %+v, want found=2 removed=1", res)
	}
	if _, err := os.Stat(insideMeta); !os.IsNotExist(err) {
		t.Errorf("inside metadata.json remained: %v", err)
	}
	if _, err := os.Stat(outsideMeta); err != nil {
		t.Errorf("outside metadata.json was deleted: %v", err)
	}
	var gotFiles string
	if err := r.d.Get(context.Background(), &gotFiles, `SELECT libraryFiles FROM libraryItems WHERE id = ?`, itemIDs[0]); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(gotFiles, "metadata.json") || !strings.Contains(gotFiles, "01.mp3") {
		t.Errorf("libraryFiles not pruned properly: %s", gotFiles)
	}
}

func TestEditNarratorBumpsItemUpdatedAtAndWritesMetadata(t *testing.T) {
	d := dbtest.Fixture(t)
	store, err := settings.NewStore(context.Background(), d, func(string) string { return "" }, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	filters := filterdata.NewCache()
	var touched []string
	items := item.New(d, store, nil, item.Deps{
		Filters:       filters,
		WriteMetadata: func(_ context.Context, id string) error { touched = append(touched, id); return nil },
	})
	h := New(d, store, nil, Deps{Filters: filters, Items: items})
	mux := http.NewServeMux()
	h.Routes(mux)

	var itemID, bookID, oldUpdated string
	if err := d.Get(context.Background(), &itemID, `SELECT id FROM libraryItems WHERE libraryId = ? ORDER BY id LIMIT 1`, bookLib); err != nil {
		t.Fatal(err)
	}
	if err := d.Get(context.Background(), &bookID, `SELECT mediaId FROM libraryItems WHERE id = ?`, itemID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(context.Background(), `UPDATE books SET narrators = '["Old Voice"]' WHERE id = ?`, bookID); err != nil {
		t.Fatal(err)
	}
	if err := d.Get(context.Background(), &oldUpdated, `SELECT updatedAt FROM libraryItems WHERE id = ?`, itemID); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("PATCH", "/api/libraries/"+bookLib+"/narrators/"+narratorID("Old Voice"), strings.NewReader(`{"name":"New Voice"}`))
	req = req.WithContext(auth.WithUser(req.Context(), auth.NewPrincipal(users["root"].row)))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("rename narrator: %d %s", w.Code, w.Body)
	}
	var newUpdated string
	if err := d.Get(context.Background(), &newUpdated, `SELECT updatedAt FROM libraryItems WHERE id = ?`, itemID); err != nil {
		t.Fatal(err)
	}
	if newUpdated == oldUpdated {
		t.Errorf("libraryItems.updatedAt was not bumped (%q)", newUpdated)
	}
	if !slices.Equal(touched, []string{itemID}) {
		t.Errorf("WriteMetadata called for %v, want [%s]", touched, itemID)
	}
}

func TestLibraryEventsImplementEventLibraryID(t *testing.T) {
	d := dbtest.Fixture(t)
	store, err := settings.NewStore(context.Background(), d, func(string) string { return "" }, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	filters := filterdata.NewCache()
	type emitted struct {
		name    string
		payload any
	}
	var got []emitted
	emit := func(_, name string, payload any) {
		got = append(got, emitted{name: name, payload: payload})
	}
	items := item.New(d, store, emit, item.Deps{Filters: filters, CoverCacheDir: t.TempDir(), ItemMetadataDir: t.TempDir()})
	h := New(d, store, emit, Deps{Filters: filters, Items: items})
	t.Cleanup(h.Close)
	mux := http.NewServeMux()
	h.Routes(mux)

	do := func(method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req = req.WithContext(auth.WithUser(req.Context(), auth.NewPrincipal(users["root"].row)))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}

	folder := filepath.Join(t.TempDir(), "scoped")
	w := do("POST", "/api/libraries", `{"name":"Scoped","folders":[{"fullPath":"`+folder+`"}]}`)
	if w.Code != 200 {
		t.Fatalf("create %d %s", w.Code, w.Body)
	}
	var res struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if w := do("PATCH", "/api/libraries/"+res.ID, `{"name":"Scoped 2"}`); w.Code != 200 {
		t.Fatalf("update %d %s", w.Code, w.Body)
	}
	if w := do("DELETE", "/api/libraries/"+res.ID, ""); w.Code != 200 {
		t.Fatalf("delete %d %s", w.Code, w.Body)
	}

	wantEvents := map[string]bool{"library_added": false, "library_updated": false, "library_removed": false}
	for _, ev := range got {
		if _, ok := wantEvents[ev.name]; !ok {
			continue
		}
		wantEvents[ev.name] = true
		scoped, ok := ev.payload.(interface{ EventLibraryID() string })
		if !ok {
			t.Fatalf("%s payload %T does not implement EventLibraryID()", ev.name, ev.payload)
		}
		if scoped.EventLibraryID() != res.ID {
			t.Fatalf("%s EventLibraryID() = %q, want %q", ev.name, scoped.EventLibraryID(), res.ID)
		}
	}
	for name, seen := range wantEvents {
		if !seen {
			t.Fatalf("missing event %s", name)
		}
	}
}

func TestUpdateRejectsNonexistentCustomProvider(t *testing.T) {
	r := newRig(t)
	if w := r.do("PATCH", "/api/libraries/"+bookLib, `{"provider":"custom-missing"}`, "root"); w.Code != 400 {
		t.Fatalf("nonexistent custom provider = %d %s, want 400", w.Code, w.Body)
	}
	if r.count(`SELECT COUNT(*) FROM libraries WHERE id = ? AND provider = 'custom-missing'`, bookLib) != 0 {
		t.Fatal("nonexistent custom provider was persisted")
	}

	now := "2024-01-01 00:00:00.000 +00:00"
	if _, err := r.d.Exec(context.Background(), `INSERT INTO customMetadataProviders(id,name,mediaType,url,createdAt,updatedAt) VALUES('prov1','Custom','book','http://example.test',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if w := r.do("PATCH", "/api/libraries/"+bookLib, `{"provider":"custom-prov1"}`, "root"); w.Code != 200 {
		t.Fatalf("existing custom provider = %d %s, want 200", w.Code, w.Body)
	}
	if r.count(`SELECT COUNT(*) FROM libraries WHERE id = ? AND provider = 'custom-prov1'`, bookLib) != 1 {
		t.Fatal("existing custom provider was not saved")
	}
}

func TestEditNarratorSkipsEmptyAndMalformedJSON(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	var bookIDs []string
	if err := r.d.Select(ctx, &bookIDs, `SELECT b.id FROM books b JOIN libraryItems li ON li.mediaId=b.id WHERE li.libraryId = ? ORDER BY b.rowid`, bookLib); err != nil || len(bookIDs) < 3 {
		t.Fatalf("select books: %v (%d)", err, len(bookIDs))
	}
	for _, u := range []struct {
		id, val string
	}{
		{bookIDs[0], `["Old Voice"]`},
		{bookIDs[1], ``},
		{bookIDs[2], `{malformed`},
	} {
		if _, err := r.d.Exec(ctx, `UPDATE books SET narrators = ? WHERE id = ?`, u.val, u.id); err != nil {
			t.Fatal(err)
		}
	}

	if w := r.do("PATCH", "/api/libraries/"+bookLib+"/narrators/"+narratorID("Old Voice"), `{"name":"New Voice"}`, "root"); w.Code != 200 {
		t.Fatalf("rename narrator with malformed rows: %d %s", w.Code, w.Body)
	}
	if r.count(`SELECT COUNT(*) FROM books WHERE id = ? AND narrators = '["New Voice"]'`, bookIDs[0]) != 1 {
		t.Fatal("valid book narrator was not renamed")
	}
	if w := r.do("DELETE", "/api/libraries/"+bookLib+"/narrators/"+narratorID("New Voice"), "", "root"); w.Code != 200 {
		t.Fatalf("remove narrator with malformed rows: %d %s", w.Code, w.Body)
	}
	if r.count(`SELECT COUNT(*) FROM books WHERE id = ? AND narrators = '[]'`, bookIDs[0]) != 1 {
		t.Fatal("valid book narrator was not removed")
	}
}

func TestPodcastLibraryStats(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	w := r.do("POST", "/api/libraries", `{"name":"Pods","mediaType":"podcast","folders":[]}`, "root")
	if w.Code != 200 {
		t.Fatalf("create podcast lib: %d %s", w.Code, w.Body)
	}
	var lib struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &lib); err != nil {
		t.Fatal(err)
	}

	now := "2024-01-01 00:00:00.000 +00:00"
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{`INSERT INTO podcasts(id,title,genres,createdAt,updatedAt) VALUES('pod-1','Pod One','["Tech","News"]',?,?),('pod-2','Pod Two','{bad',?,?)`, []any{now, now, now, now}},
		{`INSERT INTO libraryItems(id,path,relPath,mediaId,mediaType,isFile,isMissing,isInvalid,size,libraryFiles,extraData,libraryId,createdAt,updatedAt) VALUES('pod-li-1','/p/1','1','pod-1','podcast',0,0,0,1000,'[]','{}',?,?,?),('pod-li-2','/p/2','2','pod-2','podcast',0,0,0,2500,'[]','{}',?,?,?)`, []any{lib.ID, now, now, lib.ID, now, now}},
		{`INSERT INTO podcastEpisodes(id,title,audioFile,podcastId,createdAt,updatedAt) VALUES('ep-1','Ep 1','{"duration":12.5}','pod-1',?,?),('ep-2','Ep 2','{"duration":7.5}','pod-1',?,?),('ep-3','Ep 3','{"duration":30}','pod-2',?,?)`, []any{now, now, now, now, now, now}},
	} {
		if _, err := r.d.Exec(ctx, stmt.q, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}

	sw := r.do("GET", "/api/libraries/"+lib.ID+"/stats", "", "root")
	if sw.Code != 200 {
		t.Fatalf("podcast stats: %d %s", sw.Code, sw.Body)
	}
	var got Stats
	if err := json.Unmarshal(sw.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.TotalItems != 2 || got.TotalSize != 3500 || got.TotalDuration != 50 || got.NumAudioTracks != 3 || got.TotalGenres != 2 {
		t.Fatalf("unexpected podcast stats: %+v", got)
	}
	if len(got.LongestItems) != 2 || got.LongestItems[0].ID != "pod-li-2" || len(got.LargestItems) != 2 || got.LargestItems[0].ID != "pod-li-2" {
		t.Fatalf("unexpected longest/largest: %+v", got)
	}
	if strings.Contains(sw.Body.String(), `"authorsWithCount"`) {
		t.Fatalf("podcast stats unexpectedly contains authorsWithCount: %s", sw.Body)
	}
}

func TestPodcastOPML(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	now := "2024-01-01 00:00:00.000 +00:00"
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{`INSERT INTO podcasts(id,title,feedURL,description,language,explicit,tags,createdAt,updatedAt) VALUES
			('opml-p1','News & Views','https://example.test/feed.xml?a=1&b=2','A <great> show','en',0,'["public"]',?,?),
			('opml-p2',NULL,'https://example.test/nulltitle.xml',NULL,NULL,1,'["secret"]',?,?),
			('opml-p3','No Feed','','skipped','en',0,'[]',?,?)`, []any{now, now, now, now, now, now}},
		{`INSERT INTO libraryItems(id,path,relPath,mediaId,mediaType,isFile,isMissing,isInvalid,size,libraryFiles,extraData,libraryId,createdAt,updatedAt) VALUES
			('opml-li-1','/p/opml1','opml1','opml-p1','podcast',0,0,0,10,'[]','{}',?,?,?),
			('opml-li-2','/p/opml2','opml2','opml-p2','podcast',0,0,0,10,'[]','{}',?,?,?),
			('opml-li-3','/p/opml3','opml3','opml-p3','podcast',0,0,0,10,'[]','{}',?,?,?)`, []any{podcastLib, now, now, podcastLib, now, now, podcastLib, now, now}},
	} {
		if _, err := r.d.Exec(ctx, stmt.q, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}

	w := r.do("GET", "/api/libraries/"+podcastLib+"/opml", "", "root")
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "application/xml") {
		t.Fatalf("opml: %d %q %s", w.Code, w.Header().Get("Content-Type"), w.Body)
	}
	body := w.Body.String()
	for _, want := range []string{
		`<opml version="1.0">`,
		`text="News &amp;amp; Views"`,
		`xmlUrl="https://example.test/feed.xml?a=1&amp;amp;b=2"`,
		`description="A &amp;lt;great&amp;gt; show"`,
		`language="en"`,
		`text="null"`,
		`xmlUrl="https://example.test/nulltitle.xml"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("opml missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "No Feed") {
		t.Errorf("opml included podcast without feedURL:\n%s", body)
	}

	// HEAD writes Content-Length without body.
	hw := r.do("HEAD", "/api/libraries/"+podcastLib+"/opml", "", "root")
	if hw.Code != 200 || hw.Body.Len() != 0 || hw.Header().Get("Content-Length") != fmt.Sprint(len(body)) {
		t.Fatalf("HEAD opml: code=%d len=%d cl=%q", hw.Code, hw.Body.Len(), hw.Header().Get("Content-Length"))
	}

	// Non-explicit user does not see opml-p2 (explicit=1).
	noExplicit := db.User{ID: "u-noexp", Username: db.Ptr("noexp"), Type: db.Ptr("user"), IsActive: true,
		Permissions: db.JSON[db.Permissions]{V: db.Permissions{AccessAllLibraries: true, AccessAllTags: true, AccessExplicitContent: false}}}
	req := httptest.NewRequest("GET", "/api/libraries/"+podcastLib+"/opml", nil)
	req = req.WithContext(auth.WithUser(req.Context(), auth.NewPrincipal(noExplicit)))
	rw := httptest.NewRecorder()
	r.mux.ServeHTTP(rw, req)
	if rw.Code != 200 || strings.Contains(rw.Body.String(), "nulltitle.xml") || !strings.Contains(rw.Body.String(), "feed.xml") {
		t.Fatalf("restricted opml: %d %s", rw.Code, rw.Body)
	}
}

func TestLibraryDownloadAuthz(t *testing.T) {
	r := newRig(t)
	var itemID string
	if err := r.d.Get(context.Background(), &itemID, `SELECT id FROM libraryItems WHERE libraryId = ? ORDER BY id LIMIT 1`, bookLib); err != nil {
		t.Fatal(err)
	}

	noDownload := db.User{ID: "u-nodl", Username: db.Ptr("nodl"), Type: db.Ptr("user"), IsActive: true,
		Permissions: db.JSON[db.Permissions]{V: db.Permissions{AccessAllLibraries: true, AccessAllTags: true, AccessExplicitContent: true, Download: false}}}
	req := httptest.NewRequest("GET", "/api/libraries/"+bookLib+"/download?ids="+itemID, nil)
	req = req.WithContext(auth.WithUser(req.Context(), auth.NewPrincipal(noDownload)))
	w := httptest.NewRecorder()
	r.mux.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("download without CanDownload = %d %s, want 403", w.Code, w.Body)
	}

	// User has Download=true, but requested item is hidden by explicit restriction.
	if _, err := r.d.Exec(context.Background(), `UPDATE books SET explicit = 1 WHERE id = (SELECT mediaId FROM libraryItems WHERE id = ?)`, itemID); err != nil {
		t.Fatal(err)
	}
	noExplicit := db.User{ID: "u-dl-noexp", Username: db.Ptr("dlnoexp"), Type: db.Ptr("user"), IsActive: true,
		Permissions: db.JSON[db.Permissions]{V: db.Permissions{AccessAllLibraries: true, AccessAllTags: true, AccessExplicitContent: false, Download: true}}}
	req2 := httptest.NewRequest("GET", "/api/libraries/"+bookLib+"/download?ids="+itemID, nil)
	req2 = req2.WithContext(auth.WithUser(req2.Context(), auth.NewPrincipal(noExplicit)))
	w2 := httptest.NewRecorder()
	r.mux.ServeHTTP(w2, req2)
	if w2.Code != http.StatusForbidden {
		t.Fatalf("download of restricted item = %d %s, want 403", w2.Code, w2.Body)
	}
}
