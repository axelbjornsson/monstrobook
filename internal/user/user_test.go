package user

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/config"
	"monstrobook/internal/db"
	"monstrobook/internal/db/dbtest"
	"monstrobook/internal/events"
	"monstrobook/internal/playback"
	"monstrobook/internal/realtime"
	"monstrobook/internal/settings"
	"monstrobook/internal/testassert"
)

const (
	bookItem    = "b3c61dfc-dd4b-47ee-8998-0340c1228f52"
	bookItem2   = "7baea19e-3334-416f-b862-0cb7499e5006"
	podcastItem = "eeb6224f-1316-40c8-b8bf-00804cc90436"
	episode     = "c2b5b947-590f-4fe7-a9cd-ef18855a1ddb"
	series      = "e987a322-9111-4f79-8cb9-c25ee714e0d6"
	missingID   = "00000000-0000-4000-8000-000000000000"
)

type sentEvent struct {
	audience, name string
	payload        any
}

type rig struct {
	t      *testing.T
	db     *db.DB
	mux    *http.ServeMux
	events []sentEvent
	open   any
	st     *settings.Store
}

func newRig(t *testing.T) *rig {
	t.Helper()
	d := dbtest.Fixture(t)
	r := &rig{t: t, db: d, mux: http.NewServeMux(), open: []string{}}
	emit := events.Emitter(func(audience, name string, payload any) {
		r.events = append(r.events, sentEvent{audience, name, dbtest.RoundTrip(t, payload)})
	})
	cfg := config.Config{JWTSecret: "user-test-secret"}
	st, err := settings.NewStore(context.Background(), d, func(string) string { return "" }, t.TempDir())
	testassert.NoError(t, err)
	r.st = st
	a, err := auth.New(d, st, emit, cfg)
	testassert.NoError(t, err)
	New(d, a, st, emit, playback.New(d, st, cfg, emit), Deps{
		UserChanged: func(context.Context, string) error { return nil },
		UsersOnline: func() []realtime.OnlineUser { return []realtime.OnlineUser{{ID: "u1"}} },
	}).Routes(r.mux)
	return r
}

func (r *rig) id(username string) string {
	var id string
	testassert.NoError(r.t, r.db.Get(context.Background(), &id, `SELECT id FROM users WHERE username = ?`, username))
	return id
}

// do sends the request as the named user and decodes a JSON answer.
func (r *rig) do(as, method, path, body string) (int, map[string]any) {
	r.t.Helper()
	req := httptest.NewRequest(method, strings.ReplaceAll(path, "{self}", r.id(as)), strings.NewReader(body))
	var row db.User
	testassert.NoError(r.t, r.db.Get(req.Context(), &row, `SELECT * FROM users WHERE id = ?`, r.id(as)))
	w := httptest.NewRecorder()
	r.mux.ServeHTTP(w, req.WithContext(auth.WithUser(req.Context(), auth.NewPrincipal(row))))
	var doc map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &doc) // text answers decode to nil
	return w.Code, doc
}

func (r *rig) status(as, method, path, body string) int {
	r.t.Helper()
	code, _ := r.do(as, method, path, body)
	return code
}

func TestStatuses(t *testing.T) {
	r := newRig(t)
	for _, c := range []struct {
		name, as, method, path, body string
		want                         int
	}{
		{"admin route for a user", "trial-listener", "GET", "/api/users", "", 403},
		{"online for a user", "trial-listener", "GET", "/api/users/online", "", 403},
		{"keys for a user", "trial-listener", "GET", "/api/api-keys", "", 403},
		{"user missing", "trial-root", "GET", "/api/users/" + missingID, "", 404},
		{"patch missing user with empty body", "trial-root", "PATCH", "/api/users/" + missingID, "", 404},
		{"other user's stats", "trial-finisher", "GET", "/api/users/" + missingID + "/listening-stats", "", 403},
		{"missing user's stats", "trial-root", "GET", "/api/users/" + missingID + "/listening-stats", "", 404},
		{"session missing", "trial-listener", "DELETE", "/api/me/sessions/" + missingID, "", 404},
		{"session malformed", "trial-listener", "DELETE", "/api/me/sessions/not-a-uuid", "", 400},
		{"password keys absent", "trial-listener", "PATCH", "/api/me/password", `{}`, 400},
		{"password of wrong type", "trial-listener", "PATCH", "/api/me/password", `{"password":1,"newPassword":"x"}`, 400},
		{"password wrong", "trial-listener", "PATCH", "/api/me/password", `{"password":"wrong","newPassword":"x"}`, 400},
		{"progress of wrong type", "trial-root", "PATCH", "/api/me/progress/" + bookItem, `{"currentTime":"x"}`, 400},
		{"progress of unknown item", "trial-root", "PATCH", "/api/me/progress/" + missingID, `{}`, 404},
		{"batch empty", "trial-root", "PATCH", "/api/me/progress/batch/update", `[]`, 400},
		{"year too early", "trial-root", "GET", "/api/me/stats/year/1999", "", 400},
		{"bookmark without title", "trial-listener", "POST", "/api/me/item/" + bookItem2 + "/bookmark", `{"time":1}`, 400},
		{"bookmark of unknown item", "trial-listener", "POST", "/api/me/item/" + missingID + "/bookmark", `{"time":1,"title":"x"}`, 404},
		{"bookmark time malformed", "trial-listener", "DELETE", "/api/me/item/" + bookItem2 + "/bookmark/abc", "", 400},
		{"bookmark missing", "trial-listener", "PATCH", "/api/me/item/" + bookItem2 + "/bookmark", `{"time":99,"title":"x"}`, 404},
		{"series action unknown", "trial-listener", "GET", "/api/me/series/" + series + "/nope", "", 404},
		{"podcast progress needs an episode", "trial-listener", "PATCH", "/api/me/progress/" + podcastItem, `{"currentTime":1}`, 400},
		{"item sessions of a podcast need an episode", "trial-listener", "GET", "/api/me/item/listening-sessions/" + podcastItem, "", 404},
		{"huge page size", "trial-listener", "GET", "/api/me/listening-sessions?page=2&itemsPerPage=9223372036854775807", "", 200},
	} {
		if got := r.status(c.as, c.method, c.path, c.body); got != c.want {
			t.Errorf("%s: status %d, want %d", c.name, got, c.want)
		}
	}
}

func TestOnlineUsersAndMe(t *testing.T) {
	r := newRig(t)
	_, doc := r.do("trial-root", "GET", "/api/users/online", "")
	if online, _ := doc["usersOnline"].([]any); len(online) != 1 {
		t.Errorf("online = %v", doc)
	}
	if sessions, ok := doc["openSessions"].([]any); !ok || len(sessions) != 0 {
		t.Errorf("open sessions = %#v, want []", doc["openSessions"])
	}
	_, me := r.do("trial-listener", "GET", "/api/me", "")
	if me["email"] != nil || me["username"] != "trial-listener" || len(me["bookmarks"].([]any)) != 2 {
		t.Errorf("me = %v", me)
	}
}

func TestUserAdministration(t *testing.T) {
	r := newRig(t)
	code, doc := r.do("trial-root", "POST", "/api/users", `{"username":"pat","password":"secret1","isActive":true,"permissions":{"download":false,"update":true},"librariesAccessible":["l1"]}`)
	perms, _ := doc["user"].(map[string]any)["permissions"].(map[string]any)
	if code != 200 || perms["download"] != false || perms["update"] != true {
		t.Fatalf("create: %d %v", code, doc)
	}
	if len(r.events) != 1 || r.events[0].audience != events.Admins || r.events[0].name != "user_added" {
		t.Errorf("events = %v", r.events)
	}
	if got := r.status("trial-root", "POST", "/api/users", `{"username":"pat","password":"x"}`); got != 400 {
		t.Errorf("duplicate name: %d", got)
	}
	if got := r.status("trial-root", "POST", "/api/users", `{"username":"PAT","password":"x"}`); got != 400 {
		t.Errorf("case-insensitive duplicate name on create: %d", got)
	}
	if got := r.status("trial-root", "POST", "/api/users", `{"username":"z","password":"x","type":"root"}`); got != 400 {
		t.Errorf("root type: %d", got)
	}
	// An admin patch tells the acting admin, not the edited user; null permissions and email are no-ops.
	r.events = nil
	id := r.id("pat")
	if got := r.status("trial-root", "PATCH", "/api/users/"+id, `{"token":"x"}`); got != 400 {
		t.Errorf("read-only key: %d", got)
	}
	if got := r.status("trial-root", "PATCH", "/api/users/"+id, `{"bookmarks":null}`); got != 400 {
		t.Errorf("null read-only key: %d", got)
	}
	code, doc = r.do("trial-root", "PATCH", "/api/users/"+id, `{"email":null,"permissions":null,"isActive":false,"itemTagsSelected":["a"]}`)
	user, _ := doc["user"].(map[string]any)
	if code != 200 || user["isActive"] != false || user["email"] != nil || len(user["itemTagsSelected"].([]any)) != 1 || user["librariesAccessible"].([]any)[0] != "l1" {
		t.Errorf("update: %d %v", code, doc)
	}
	if len(r.events) != 1 || r.events[0].audience != r.id("trial-root") || r.events[0].name != "user_updated" {
		t.Errorf("update events = %v", r.events)
	}
	if got := r.status("trial-root", "PATCH", "/api/users/"+r.id("trial-root"), `{"username":"pat"}`); got != 400 {
		t.Errorf("taken name: %d", got)
	}
	if got := r.status("trial-root", "PATCH", "/api/users/"+r.id("trial-root"), `{"username":"Pat"}`); got != 400 {
		t.Errorf("case-insensitive taken name on update: %d", got)
	}
	admin := r.id("trial-root")
	if got := r.status("trial-root", "DELETE", "/api/users/"+admin, ""); got != 400 {
		t.Errorf("delete self: %d", got)
	}
	if got := r.status("trial-root", "DELETE", "/api/users/"+id, ""); got != 200 {
		t.Errorf("delete: %d", got)
	}
}

func TestDeleteUserDetachesSessionsAndRemovesPlaylists(t *testing.T) {
	r := newRig(t)
	if got := r.status("trial-root", "DELETE", "/api/users/{self}", ""); got != 400 {
		t.Fatalf("self: %d", got)
	}
	listener := r.id("trial-listener")
	if got := r.status("trial-root", "DELETE", "/api/users/"+listener, ""); got != 200 {
		t.Fatalf("delete: %d", got)
	}
	var playlists, owned, orphans int
	for query, dest := range map[string]*int{
		`SELECT COUNT(*) FROM playlists`:                                 &playlists,
		`SELECT COUNT(*) FROM playbackSessions WHERE userId IS NOT NULL`: &owned,
		`SELECT COUNT(*) FROM playbackSessions WHERE userId IS NULL`:     &orphans,
	} {
		testassert.NoError(t, r.db.Get(context.Background(), dest, query))
	}
	if playlists != 0 || owned != 0 || orphans != 7 {
		t.Errorf("playlists %d owned %d orphans %d", playlists, owned, orphans)
	}
}

func TestAPIKeys(t *testing.T) {
	r := newRig(t)
	listener := r.id("trial-listener")
	code, doc := r.do("trial-root", "POST", "/api/api-keys", `{"name":"k1","userId":"`+listener+`","isActive":true,"expiresIn":3600}`)
	key, _ := doc["apiKey"].(map[string]any)
	if code != 200 || key["apiKey"] == "" || key["isActive"] != true || key["expiresAt"] == nil || key["user"].(map[string]any)["username"] != "trial-listener" {
		t.Fatalf("create: %d %v", code, doc)
	}
	for _, omitted := range []string{"createdByUser", "description", "lastUsedAt", "permissions"} {
		if _, present := key[omitted]; present {
			t.Errorf("create must omit %q: %v", omitted, key)
		}
	}
	for _, body := range []string{`{"name":"k"}`, `{"name":"k","userId":"` + missingID + `"}`, `{"name":"k","userId":"` + listener + `","expiresIn":0}`} {
		if got := r.status("trial-root", "POST", "/api/api-keys", body); got != 400 {
			t.Errorf("%s: %d", body, got)
		}
	}
	id := key["id"].(string)
	code, doc = r.do("trial-root", "PATCH", "/api/api-keys/"+id, `{"isActive":false,"userId":"`+r.id("trial-finisher")+`"}`)
	if key = doc["apiKey"].(map[string]any); code != 200 || key["isActive"] != false || key["user"].(map[string]any)["username"] != "trial-finisher" {
		t.Errorf("update: %d %v", code, doc)
	}
	if _, present := key["createdByUser"]; present {
		t.Errorf("update must omit createdByUser: %v", key)
	}
	if _, list := r.do("trial-root", "GET", "/api/api-keys", ""); len(list["apiKeys"].([]any)) != 1 {
		t.Errorf("list = %v", list)
	}
	if r.status("trial-root", "DELETE", "/api/api-keys/"+id, "") != 200 || r.status("trial-root", "DELETE", "/api/api-keys/"+id, "") != 404 {
		t.Error("delete once, then 404")
	}
}

func TestDeleteAPIKeyOnlyRootTouchesRoot(t *testing.T) {
	r := newRig(t)
	if code, _ := r.do("trial-root", "POST", "/api/users", `{"username":"subadmin","password":"secret1","type":"admin","isActive":true}`); code != 200 {
		t.Fatalf("create subadmin: %d", code)
	}
	rootID := r.id("trial-root")
	code, doc := r.do("trial-root", "POST", "/api/api-keys", `{"name":"root-key","userId":"`+rootID+`","isActive":true}`)
	if code != 200 {
		t.Fatalf("create root key: %d %v", code, doc)
	}
	rootKeyID := doc["apiKey"].(map[string]any)["id"].(string)

	if got := r.status("subadmin", "DELETE", "/api/api-keys/"+rootKeyID, ""); got != 403 {
		t.Fatalf("non-root admin deleting root's API key: status %d, want 403", got)
	}
	if got := r.status("trial-root", "DELETE", "/api/api-keys/"+rootKeyID, ""); got != 200 {
		t.Fatalf("root deleting own API key after blocked attempt: status %d, want 200", got)
	}
}

func TestYearStatsBucketsUTCMonthUnderNegativeLocalOffset(t *testing.T) {
	origLocal := time.Local
	time.Local = time.FixedZone("UTC-5", -5*3600)
	t.Cleanup(func() { time.Local = origLocal })

	r := newRig(t)
	rootID := r.id("trial-root")
	if _, err := r.db.Exec(context.Background(), `INSERT INTO playbackSessions (id, userId, mediaItemId, mediaItemType, displayTitle, timeListening, mediaMetadata, createdAt, updatedAt)
		VALUES ('sess-jan1-utc', ?, 'book-1', 'book', 'Jan 1 Book', 120, '{}', '2025-01-01 02:00:00.000 +00:00', '2025-01-01 02:05:00.000 +00:00')`, rootID); err != nil {
		t.Fatal(err)
	}
	code, year := r.do("trial-root", "GET", "/api/me/stats/year/2025", "")
	if code != 200 {
		t.Fatalf("year stats status = %d, want 200 (%v)", code, year)
	}
	if got := year["totalListeningSessions"]; got != float64(1) {
		t.Fatalf("totalListeningSessions = %v, want 1", got)
	}
	best, _ := year["mostListenedMonth"].(map[string]any)
	if best == nil || best["month"] != float64(0) || best["time"] != float64(120) {
		t.Fatalf("mostListenedMonth = %#v, want {month:0, time:120}", year["mostListenedMonth"])
	}
}

func TestProgressAndBookmarkEvents(t *testing.T) {
	r := newRig(t)
	body := `[{"libraryItemId":"` + bookItem2 + `","currentTime":5},{"libraryItemId":"` + missingID + `"}]`
	if got := r.status("trial-listener", "PATCH", "/api/me/progress/batch/update", body); got != 200 || len(r.events) != 1 {
		t.Errorf("batch: %d, events %v", got, r.events)
	}
	r.events = nil
	if got := r.status("trial-listener", "PATCH", "/api/me/progress/batch/update", `[{"libraryItemId":"`+missingID+`"}]`); got != 200 || len(r.events) != 0 {
		t.Errorf("batch of refused updates: %d, events %v", got, r.events)
	}
	code, saved := r.do("trial-listener", "POST", "/api/me/item/"+bookItem2+"/bookmark", `{"time":12.5,"title":"here"}`)
	if code != 200 || saved["title"] != "here" || saved["time"] != 12.5 {
		t.Fatalf("bookmark: %d %v", code, saved)
	}
	if _, again := r.do("trial-listener", "POST", "/api/me/item/"+bookItem2+"/bookmark", `{"time":12.5,"title":"there"}`); again["title"] != "there" || again["createdAt"] != saved["createdAt"] {
		t.Errorf("retitle = %v", again)
	}
	if _, doc := r.do("trial-listener", "GET", "/api/me/bookmarks/"+bookItem2, ""); len(doc["bookmarks"].([]any)) != 1 {
		t.Errorf("bookmarks = %v", doc)
	}
	if got := r.status("trial-listener", "DELETE", "/api/me/item/"+bookItem2+"/bookmark/12.5", ""); got != 200 {
		t.Errorf("delete bookmark: %d", got)
	}
	if last := r.events[len(r.events)-1]; last.name != "user_updated" || last.audience != r.id("trial-listener") {
		t.Errorf("last event = %v", last)
	}
}

func TestSeriesVisibility(t *testing.T) {
	r := newRig(t)
	for _, c := range []struct {
		action string
		hidden int
		events int
	}{
		{"remove-from-continue-listening", 1, 1}, {"remove-from-continue-listening", 1, 1},
		{"readd-to-continue-listening", 0, 2}, {"readd-to-continue-listening", 0, 2},
	} {
		_, doc := r.do("trial-listener", "GET", "/api/me/series/"+series+"/"+c.action, "")
		if got := len(doc["seriesHideFromContinueListening"].([]any)); got != c.hidden || len(r.events) != c.events {
			t.Errorf("%s: hidden %d events %d, want %d and %d", c.action, got, len(r.events), c.hidden, c.events)
		}
	}
}

func TestListeningStatsAndYear(t *testing.T) {
	r := newRig(t)
	_, stats := r.do("trial-listener", "GET", "/api/me/listening-stats", "")
	items := stats["items"].(map[string]any)
	if stats["totalTime"] == nil || len(items) == 0 || len(stats["recentSessions"].([]any)) != 7 {
		t.Errorf("stats = %v", stats)
	}
	if _, empty := r.do("trial-root", "GET", "/api/me/stats/year/2026", ""); empty["topAuthors"] == nil || empty["mostListenedMonth"] != nil || empty["totalListeningSessions"] != float64(0) {
		t.Errorf("empty year = %v", empty)
	}
	_, year := r.do("trial-listener", "GET", "/api/me/stats/year/2026", "")
	if year["totalListeningSessions"].(float64) < 3 || year["numBooksListened"].(float64) < 1 {
		t.Errorf("year = %v", year)
	}
}

func TestTopRanksRoundedSumsAndTiesByKey(t *testing.T) {
	got := top(totals[string]{"b": 10.4, "a": 10.4, "c": 10.6, "d": 1}, 3, "name")
	raw, _ := json.Marshal(got)
	if string(raw) != `[{"name":"c","time":11},{"name":"a","time":10},{"name":"b","time":10}]` {
		t.Errorf("top = %s", raw)
	}
	if raw, _ := json.Marshal(top(totals[int]{}, 1, "month")); string(raw) != `[]` {
		t.Errorf("empty top = %s", raw)
	}
}

func TestItemsInProgress(t *testing.T) {
	r := newRig(t)
	_, doc := r.do("trial-listener", "GET", "/api/me/items-in-progress", "")
	items := doc["libraryItems"].([]any)
	if len(items) < 3 { // two rows of the podcast and the books in progress stay distinct
		t.Fatalf("items = %d", len(items))
	}
	sawPodcast := false
	for _, it := range items {
		m := it.(map[string]any)
		if m["progressLastUpdate"] == nil {
			t.Errorf("item without progressLastUpdate: %v", it)
		}
		if m["mediaType"] == "podcast" {
			sawPodcast = true
			media := m["media"].(map[string]any)
			if media["numEpisodes"].(float64) < 1 || media["size"].(float64) <= 0 {
				t.Errorf("podcast media totals missing: %v", media)
			}
		}
	}
	if !sawPodcast {
		t.Error("expected at least one in-progress podcast item")
	}
	if _, one := r.do("trial-listener", "GET", "/api/me/items-in-progress?limit=1", ""); len(one["libraryItems"].([]any)) != 1 {
		t.Errorf("limit = %v", one)
	}
}

func TestEreaderDevices(t *testing.T) {
	r := newRig(t)
	self := r.id("trial-listener")
	device := `{"name":"k","email":"k@x.org","availabilityOption":"specificUsers","users":["` + self + `"]}`
	if _, err := r.db.Exec(context.Background(), `UPDATE users SET permissions = json_set(permissions, '$.createEreader', json('false')) WHERE id = ?`, self); err != nil {
		t.Fatal(err)
	}
	if got := r.status("trial-listener", "POST", "/api/me/ereader-devices", `{"ereaderDevices":[`+device+`]}`); got != 403 {
		t.Errorf("without createEreader: %d, want 403", got)
	}
	if _, err := r.db.Exec(context.Background(), `UPDATE users SET permissions = json_set(permissions, '$.createEreader', json('true')) WHERE id = ?`, self); err != nil {
		t.Fatal(err)
	}
	if got := r.status("trial-listener", "POST", "/api/me/ereader-devices", `{"ereaderDevices":[`+device+`,`+device+`]}`); got != 400 {
		t.Errorf("duplicate names: %d", got)
	}
	if got := r.status("trial-listener", "POST", "/api/me/ereader-devices", `{"ereaderDevices":[{"name":"k","email":"k@x.org","availabilityOption":"specificUsers","users":["other"]}]}`); got != 400 {
		t.Errorf("other user: %d", got)
	}
	code, doc := r.do("trial-listener", "POST", "/api/me/ereader-devices", `{"ereaderDevices":[`+device+`]}`)
	if code != 200 || len(doc["ereaderDevices"].([]any)) != 1 || r.events[len(r.events)-1].name != "ereader-devices-updated" {
		t.Errorf("save: %d %v", code, doc)
	}
}

func TestChangePasswordSetsRefreshCookieAndNullsGraceColumns(t *testing.T) {
	r := newRig(t)
	listenerID := r.id("trial-listener")
	// Seed a session with non-NULL grace columns to ensure password change nulls them.
	if _, err := r.db.Exec(context.Background(), `INSERT INTO sessions (id, refreshToken, expiresAt, lastRefreshToken, lastRefreshTokenExpiresAt, createdAt, updatedAt, userId)
		VALUES ('s1', 'tok-1', '2099-01-01 00:00:00.000 +00:00', 'tok-0', '2099-01-01 00:00:00.000 +00:00', '2026-01-01 00:00:00.000 +00:00', '2026-01-01 00:00:00.000 +00:00', ?)`, listenerID); err != nil {
		t.Fatal(err)
	}
	hash, err := auth.HashPassword("shelf")
	testassert.NoError(t, err)
	if _, err := r.db.Exec(context.Background(), `UPDATE users SET pash = ? WHERE id = ?`, hash, listenerID); err != nil {
		t.Fatal(err)
	}
	var row db.User
	testassert.NoError(t, r.db.Get(context.Background(), &row, `SELECT * FROM users WHERE id = ?`, listenerID))
	req := httptest.NewRequest("PATCH", "/api/me/password", strings.NewReader(`{"password":"shelf","newPassword":"new-shelf"}`))
	req.Header.Set("x-refresh-token", "tok-1")
	w := httptest.NewRecorder()
	r.mux.ServeHTTP(w, req.WithContext(auth.WithUser(req.Context(), auth.NewPrincipal(row))))
	testassert.RequireStatus(t, w, 200)
	var hasCookie bool
	for _, c := range w.Result().Cookies() {
		if c.Name == "refresh_token" && c.Value != "" && c.Value != "tok-1" {
			hasCookie = true
		}
	}
	if !hasCookie {
		t.Fatalf("expected rotated refresh_token cookie, got %+v", w.Result().Cookies())
	}
	var nullCount int
	if err := r.db.Get(context.Background(), &nullCount, `SELECT COUNT(*) FROM sessions WHERE id = 's1' AND lastRefreshToken IS NULL AND lastRefreshTokenExpiresAt IS NULL`); err != nil || nullCount != 1 {
		t.Fatalf("expected NULL grace columns, count=%d err=%v", nullCount, err)
	}
}

func TestGetUserRedactsRootTokenForAdmin(t *testing.T) {
	r := newRig(t)
	rootID := r.id("trial-root")
	code, created := r.do("trial-root", "POST", "/api/users", `{"username":"subadmin","password":"secret1","type":"admin","isActive":true}`)
	if code != 200 {
		t.Fatalf("create admin: %d %v", code, created)
	}
	code, rootAsRoot := r.do("trial-root", "GET", "/api/users/"+rootID, "")
	if code != 200 {
		t.Fatalf("root getUser: %d %v", code, rootAsRoot)
	}
	rootToken, _ := rootAsRoot["token"].(string)
	if rootToken == "" {
		t.Fatalf("expected root to see its own non-empty token, got %v", rootAsRoot["token"])
	}
	code, rootAsAdmin := r.do("subadmin", "GET", "/api/users/"+rootID, "")
	if code != 200 {
		t.Fatalf("admin getUser: %d %v", code, rootAsAdmin)
	}
	if tok, ok := rootAsAdmin["token"].(string); !ok || tok != "" {
		t.Fatalf("expected empty token for non-root admin, got %#v", rootAsAdmin["token"])
	}
}

func TestChangePasswordRollsBackOnSessionInvalidationFailure(t *testing.T) {
	r := newRig(t)
	listenerID := r.id("trial-listener")
	hash, err := auth.HashPassword("shelf")
	testassert.NoError(t, err)
	if _, err := r.db.Exec(context.Background(), `UPDATE users SET pash = ? WHERE id = ?`, hash, listenerID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec(context.Background(), `INSERT INTO sessions (id, refreshToken, expiresAt, createdAt, updatedAt, userId)
		VALUES ('s-other', 'tok-other', '2099-01-01 00:00:00.000 +00:00', '2026-01-01 00:00:00.000 +00:00', '2026-01-01 00:00:00.000 +00:00', ?)`, listenerID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec(context.Background(), `CREATE TRIGGER fail_session_delete BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'session delete failed'); END`); err != nil {
		t.Fatal(err)
	}

	if code := r.status("trial-listener", "PATCH", "/api/me/password", `{"password":"shelf","newPassword":"new-shelf"}`); code != 500 {
		t.Fatalf("status = %d, want 500", code)
	}
	var gotPash string
	testassert.NoError(t, r.db.Get(context.Background(), &gotPash, `SELECT pash FROM users WHERE id = ?`, listenerID))
	if gotPash != hash {
		t.Fatal("password update was not rolled back when InvalidateUserSessions failed")
	}
}

func TestUpdateUserAtomicityAndUserChanged(t *testing.T) {
	t.Run("rolls back credential change and skips userChanged on session invalidation failure", func(t *testing.T) {
		d := dbtest.Fixture(t)
		var userChangedCalls int
		emit := events.Emitter(func(string, string, any) {})
		cfg := config.Config{JWTSecret: "user-test-secret"}
		st, err := settings.NewStore(context.Background(), d, func(string) string { return "" }, t.TempDir())
		testassert.NoError(t, err)
		a, err := auth.New(d, st, emit, cfg)
		testassert.NoError(t, err)
		mux := http.NewServeMux()
		New(d, a, st, emit, playback.New(d, st, cfg, emit), Deps{
			UserChanged: func(context.Context, string) error {
				userChangedCalls++
				return nil
			},
			UsersOnline: func() []realtime.OnlineUser { return nil },
		}).Routes(mux)

		var root, listener db.User
		testassert.NoError(t, d.Get(context.Background(), &root, `SELECT * FROM users WHERE username = 'trial-root'`))
		testassert.NoError(t, d.Get(context.Background(), &listener, `SELECT * FROM users WHERE username = 'trial-listener'`))
		if _, err := d.Exec(context.Background(), `INSERT INTO sessions (id, refreshToken, expiresAt, createdAt, updatedAt, userId)
			VALUES ('s-1', 'tok-1', '2099-01-01 00:00:00.000 +00:00', '2026-01-01 00:00:00.000 +00:00', '2026-01-01 00:00:00.000 +00:00', ?)`, listener.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(context.Background(), `CREATE TRIGGER fail_session_delete BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'session delete failed'); END`); err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest("PATCH", "/api/users/"+listener.ID, strings.NewReader(`{"username":"renamed-listener"}`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req.WithContext(auth.WithUser(req.Context(), auth.NewPrincipal(root))))
		testassert.RequireStatus(t, w, 500)
		var gotUsername string
		testassert.NoError(t, d.Get(context.Background(), &gotUsername, `SELECT username FROM users WHERE id = ?`, listener.ID))
		if gotUsername != "trial-listener" {
			t.Fatalf("username = %q, want trial-listener (rolled back)", gotUsername)
		}
		if userChangedCalls != 0 {
			t.Fatalf("userChangedCalls = %d, want 0 on rollback", userChangedCalls)
		}
	})

	t.Run("calls userChanged on successful commit", func(t *testing.T) {
		d := dbtest.Fixture(t)
		var changedIDs []string
		emit := events.Emitter(func(string, string, any) {})
		cfg := config.Config{JWTSecret: "user-test-secret"}
		st, err := settings.NewStore(context.Background(), d, func(string) string { return "" }, t.TempDir())
		testassert.NoError(t, err)
		a, err := auth.New(d, st, emit, cfg)
		testassert.NoError(t, err)
		mux := http.NewServeMux()
		New(d, a, st, emit, playback.New(d, st, cfg, emit), Deps{
			UserChanged: func(_ context.Context, id string) error {
				changedIDs = append(changedIDs, id)
				return nil
			},
			UsersOnline: func() []realtime.OnlineUser { return nil },
		}).Routes(mux)

		var root, listener db.User
		testassert.NoError(t, d.Get(context.Background(), &root, `SELECT * FROM users WHERE username = 'trial-root'`))
		testassert.NoError(t, d.Get(context.Background(), &listener, `SELECT * FROM users WHERE username = 'trial-listener'`))
		req := httptest.NewRequest("PATCH", "/api/users/"+listener.ID, strings.NewReader(`{"isActive":false}`))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req.WithContext(auth.WithUser(req.Context(), auth.NewPrincipal(root))))
		testassert.RequireStatus(t, w, 200)
		if len(changedIDs) != 1 || changedIDs[0] != listener.ID {
			t.Fatalf("changedIDs = %v, want [%s]", changedIDs, listener.ID)
		}
	})
}

func TestOnlyRootDeletesRootAPIKey(t *testing.T) {
	r := newRig(t)
	root, listener := r.id("trial-root"), r.id("trial-listener")
	if _, err := r.db.Exec(context.Background(), `UPDATE users SET type = 'admin' WHERE id = ?`, listener); err != nil {
		t.Fatal(err)
	}
	_, doc := r.do("trial-root", "POST", "/api/api-keys", `{"name":"rk","userId":"`+root+`","isActive":true}`)
	rootKey := doc["apiKey"].(map[string]any)["id"].(string)
	if got := r.status("trial-listener", "DELETE", "/api/api-keys/"+rootKey, ""); got != 403 {
		t.Errorf("admin deleting root key: %d", got)
	}
	_, doc = r.do("trial-root", "POST", "/api/api-keys", `{"name":"ok","userId":"`+listener+`","isActive":true}`)
	orphan := doc["apiKey"].(map[string]any)["id"].(string)
	if _, err := r.db.Exec(context.Background(), `UPDATE apiKeys SET userId = NULL WHERE id = ?`, orphan); err != nil {
		t.Fatal(err)
	}
	if got := r.status("trial-listener", "DELETE", "/api/api-keys/"+orphan, ""); got != 200 {
		t.Errorf("orphan key: %d", got)
	}
	if got := r.status("trial-root", "DELETE", "/api/api-keys/"+rootKey, ""); got != 200 {
		t.Errorf("root deleting root key: %d", got)
	}
}

func TestEreaderSaveKeepsSharedDevices(t *testing.T) {
	r := newRig(t)
	self := r.id("trial-listener")
	// v2.39.0 MeController.updateUserEReaderDevices needs createEreader.
	if _, err := r.db.Exec(context.Background(), `UPDATE users SET permissions = json_set(permissions, '$.createEreader', json('true')) WHERE id = ?`, self); err != nil {
		t.Fatal(err)
	}
	_, err := r.st.UpdateEmail(context.Background(), func(e *settings.Email) error {
		e.EreaderDevices = []settings.EreaderDevice{{Name: "shared", Email: "s@x.org", AvailabilityOption: "guestOrUp", Users: []string{"stale"}}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	device := `{"name":"mine","email":"k@x.org","availabilityOption":"specificUsers","users":["` + self + `"]}`
	if got := r.status("trial-listener", "POST", "/api/me/ereader-devices", `{"ereaderDevices":[`+device+`]}`); got != 200 {
		t.Fatalf("save: %d", got)
	}
	if got := r.status("trial-listener", "POST", "/api/me/ereader-devices", `{"ereaderDevices":[]}`); got != 200 {
		t.Fatalf("clear: %d", got)
	}
	_, doc := r.do("trial-listener", "POST", "/api/me/ereader-devices", `{"ereaderDevices":[]}`)
	list, _ := doc["ereaderDevices"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["name"] != "shared" {
		t.Errorf("shared device lost: %v", doc)
	}
}
