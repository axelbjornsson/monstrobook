package share

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/db/dbtest"
	"monstrobook/internal/ids"
	"monstrobook/internal/testassert"
)

const (
	rootID   = "c2eedd44-2b7f-44cf-a18f-2687b798c386"
	listener = "f6af59cf-3988-45fe-b0ad-81420a953f9d"
	itemMid  = "7baea19e-3334-416f-b862-0cb7499e5006"
	bookMid  = "5c5badbc-e141-4fbc-8a5b-31c1ba7d33af"
)

type event struct{ audience, name string }

type env struct {
	t      *testing.T
	h      *Handler
	d      *db.DB
	mux    *http.ServeMux
	events []event
	media  string
}

// newEnv mounts the handler on a copy of the fixture install whose book
// "The Middle" has a real audio file.
func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, d: dbtest.Fixture(t), mux: http.NewServeMux(), media: filepath.Join(t.TempDir(), "The Middle.flac")}
	testassert.NoError(t, os.WriteFile(e.media, []byte("audio-data"), 0o600))
	var files string
	testassert.NoError(t, e.d.Get(t.Context(), &files, `SELECT audioFiles FROM books WHERE id = ?`, bookMid))
	var parsed []map[string]any
	_ = json.Unmarshal([]byte(files), &parsed) // the fixture holds valid JSON
	parsed[0]["metadata"].(map[string]any)["path"] = e.media
	patched, _ := json.Marshal(parsed)
	e.exec(`UPDATE books SET audioFiles = ? WHERE id = ?`, string(patched), bookMid)
	e.exec(`UPDATE libraryFolders SET path = ? WHERE libraryId = (SELECT libraryId FROM libraryItems WHERE id = ?)`, filepath.Dir(e.media), itemMid)
	e.exec(`UPDATE libraryItems SET path = ?, isFile = 1, relPath = 'The Middle.flac' WHERE id = ?`, e.media, itemMid)
	e.h = New(e.d, func(audience, name string, _ any) { e.events = append(e.events, event{audience, name}) }, "")
	e.h.Routes(e.mux)
	return e
}

func (e *env) exec(query string, args ...any) {
	e.t.Helper()
	if _, err := e.d.Exec(e.t.Context(), query, args...); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) count(table string) (n int) {
	e.t.Helper()
	testassert.NoError(e.t, e.d.Get(e.t.Context(), &n, `SELECT COUNT(*) FROM `+table))
	return n
}

// do sends a request as user ("" is anonymous), with an optional cookie.
func (e *env) do(user, method, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	e.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "abs.example"
	if cookie != nil {
		r.AddCookie(cookie)
	}
	ctx := r.Context()
	if user != "" {
		var row db.User
		testassert.NoError(e.t, e.d.Get(ctx, &row, `SELECT * FROM users WHERE id = ?`, user))
		ctx = auth.WithUser(ctx, auth.NewPrincipal(row))
	}
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, r.WithContext(ctx))
	return w
}

func (e *env) share(slug string, downloadable bool) {
	e.t.Helper()
	body := `{"slug":"` + slug + `","expiresAt":0,"mediaItemType":"book","mediaItemId":"` + bookMid + `","isDownloadable":` + map[bool]string{true: "true", false: "false"}[downloadable] + `}`
	e.exec(`DELETE FROM mediaItemShares`)
	testassert.RequireStatus(e.t, e.do(rootID, "POST", "/api/share/mediaitem", body, nil), 201, "create share")
}

func (e *env) closed() (n int) {
	for _, ev := range e.events {
		if ev.name == "share_closed" && ev.audience == "@admins" {
			n++
		}
	}
	return n
}

func TestFeedOpenListPublicRefresh(t *testing.T) {
	e := newEnv(t)
	body := `{"serverAddress":"https://abs.example","slug":"mid","metadataDetails":{"ownerName":"Owner","preventIndexing":false}}`
	testassert.RequireStatus(t,
		e.do(listener, "POST", "/api/feeds/item/"+itemMid+"/open", body, nil),
		403, "non-admin open")
	testassert.RequireStatus(t, e.do(rootID, "POST", "/api/feeds/item/"+itemMid+"/open", body, nil), 200, "open")
	testassert.RequireStatus(t, e.do(rootID, "POST", "/api/feeds/item/"+itemMid+"/open", body, nil), 400, "duplicate slug")
	if w := e.do(rootID, "GET", "/api/feeds", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"slug":"mid"`) {
		t.Fatalf("list = %d %s", w.Code, w.Body)
	}
	xml := e.do("", "GET", "/feed/mid", "", nil)
	if xml.Code != 200 || !strings.Contains(xml.Body.String(), "<title><![CDATA[The Middle]]></title>") || !strings.Contains(xml.Body.String(), "http://abs.example/feed/mid/item/") {
		t.Fatalf("feed = %d %s", xml.Code, xml.Body)
	}
	var episode string
	testassert.NoError(t, e.d.Get(t.Context(), &episode, `SELECT id FROM feedEpisodes WHERE feedId = (SELECT id FROM feeds WHERE slug = 'mid')`))
	if w := e.do("", "GET", "/feed/mid/item/"+episode+"/media.flac", "", nil); w.Code != 200 || w.Body.String() != "audio-data" {
		t.Fatalf("media = %d %q", w.Code, w.Body)
	}
	testassert.RequireStatus(t, e.do("", "GET", "/feed/mid/item/nope/media.flac", "", nil), 404, "unknown episode")
	// A changed book refreshes the feed and its episode keeps its id.
	later := db.FromMillis(time.Now().Add(time.Hour).UnixMilli())
	e.exec(`UPDATE books SET title = 'Renamed', updatedAt = ? WHERE id = ?`, later, bookMid)
	if w := e.do("", "GET", "/feed/mid", "", nil); !strings.Contains(w.Body.String(), "<title><![CDATA[Renamed]]></title>") {
		t.Fatalf("refreshed feed: %s", w.Body)
	}
	var kept string
	if err := e.d.Get(t.Context(), &kept, `SELECT id FROM feedEpisodes WHERE feedId = (SELECT id FROM feeds WHERE slug = 'mid')`); err != nil || kept != episode {
		t.Fatalf("episode id %q, want %q (%v)", kept, episode, err)
	}
	var feedID string
	_ = e.d.Get(t.Context(), &feedID, `SELECT id FROM feeds WHERE slug = 'mid'`)
	before := e.count("feedEpisodes")
	if w := e.do(rootID, "POST", "/api/feeds/"+feedID+"/close", "", nil); w.Code != 200 || e.count("feedEpisodes") != before-1 {
		t.Fatalf("close = %d, episodes %d -> %d", w.Code, before, e.count("feedEpisodes"))
	}
}

func TestShareSessionProgressTrackDownload(t *testing.T) {
	e := newEnv(t)
	e.share("pub", true)
	w := e.do("", "GET", "/public/share/pub?t=4", "", nil)
	if w.Code != 200 || len(w.Result().Cookies()) == 0 {
		t.Fatalf("get = %d %s", w.Code, w.Body)
	}
	cookie := w.Result().Cookies()[0]
	var got struct {
		PlaybackSession struct {
			CurrentTime float64 `json:"currentTime"`
			AudioTracks []struct {
				Metadata *struct{} `json:"metadata"`
			} `json:"audioTracks"`
		} `json:"playbackSession"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got.PlaybackSession.CurrentTime != 4 {
		t.Fatalf("session %s", w.Body)
	}
	testassert.RequireStatus(t,
		e.do("", "PATCH", "/public/share/pub/progress", `{"currentTime":999}`, cookie),
		204, "progress")
	testassert.RequireStatus(t,
		e.do("", "PATCH", "/public/share/pub/progress", `{"currentTime":1}`, nil),
		404, "progress without cookie")
	again := e.do("", "GET", "/public/share/pub", "", cookie)
	if !strings.Contains(again.Body.String(), `"currentTime":30`) { // clamped to the 30 s duration
		t.Fatalf("clamped session %s", again.Body)
	}
	for _, path := range []string{"/track/1", "/download"} {
		if w := e.do("", "GET", "/public/share/pub"+path, "", cookie); w.Code != 200 || w.Body.String() != "audio-data" {
			t.Fatalf("%s = %d %q", path, w.Code, w.Body)
		}
	}
	testassert.RequireStatus(t, e.do("", "GET", "/public/share/pub/track/9", "", cookie), 404, "unknown track")
	e.share("nodl", false)
	cookie = e.do("", "GET", "/public/share/nodl", "", nil).Result().Cookies()[0]
	testassert.RequireStatus(t,
		e.do("", "GET", "/public/share/nodl/download", "", cookie),
		403, "download of a non-downloadable share")
}

func TestShareExpiryClosesOnceOnEveryRoute(t *testing.T) {
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "", ""}, {"GET", "/cover", ""}, {"GET", "/track/1", ""}, {"GET", "/download", ""}, {"PATCH", "/progress", `{"currentTime":3}`},
	} {
		e := newEnv(t)
		e.share("soon", true)
		cookie := e.do("", "GET", "/public/share/soon", "", nil).Result().Cookies()[0]
		e.exec(`UPDATE mediaItemShares SET expiresAt = ?`, db.FromMillis(time.Now().Add(-time.Minute).UnixMilli()))
		for range 2 {
			testassert.RequireStatus(t,
				e.do("", tc.method, "/public/share/soon"+tc.path, tc.body, cookie),
				404, "%s: expired", tc.path)
		}
		if e.count("mediaItemShares") != 0 || e.closed() != 1 {
			t.Fatalf("%s: shares left %d, share_closed %d", tc.path, e.count("mediaItemShares"), e.closed())
		}
	}
}

func TestShareDeleteClosesSessions(t *testing.T) {
	e := newEnv(t)
	e.share("gone", true)
	cookie := e.do("", "GET", "/public/share/gone", "", nil).Result().Cookies()[0]
	var id string
	_ = e.d.Get(t.Context(), &id, `SELECT id FROM mediaItemShares`)
	testassert.RequireStatus(t, e.do(listener, "DELETE", "/api/share/mediaitem/"+id, "", nil), 403, "non-admin delete")
	if w := e.do(rootID, "DELETE", "/api/share/mediaitem/"+id, "", nil); w.Code != 204 || e.closed() != 1 {
		t.Fatalf("delete = %d, closed %d", w.Code, e.closed())
	}
	e.share("gone", true)
	testassert.RequireStatus(t,
		e.do("", "GET", "/public/share/gone/download", "", cookie),
		404, "old session on a re-created share")
}

func TestShareCreateValidationAndDates(t *testing.T) {
	e := newEnv(t)
	create := func(body string) *httptest.ResponseRecorder {
		return e.do(rootID, "POST", "/api/share/mediaitem", body, nil)
	}
	for body, want := range map[string]int{
		`{"expiresAt":0,"mediaItemType":"book","mediaItemId":"` + bookMid + `"}`:                                       400,
		`{"slug":"a","mediaItemType":"book","mediaItemId":"` + bookMid + `"}`:                                          400,
		`{"slug":"a","expiresAt":0,"mediaItemType":"playlist","mediaItemId":"x"}`:                                      400,
		`{"slug":"a","expiresAt":0,"mediaItemType":"book","mediaItemId":"nope"}`:                                       404,
		`{"slug":"trial-share-novel","expiresAt":0,"mediaItemType":"book","mediaItemId":"` + bookMid + `"}`:            409,
		`{"slug":"a","expiresAt":4102444800000,"mediaItemType":"book","mediaItemId":"` + bookMid + `"}`:                409, // already shared
		`{"slug":"past","expiresAt":1000,"mediaItemType":"book","mediaItemId":"54374ca2-e3c2-4121-93eb-4b0d806b241f"}`: 201,
	} {
		testassert.CheckStatus(t, create(body), want, "%s", body)
	}
	if e.count("mediaItemShares") != 2 { // the fixture's two; the expired one is never stored
		t.Fatalf("shares = %d", e.count("mediaItemShares"))
	}
	e.exec(`DELETE FROM mediaItemShares`)
	w := create(`{"slug":"iso","expiresAt":4102444800000,"mediaItemType":"book","mediaItemId":"` + bookMid + `"}`)
	iso := regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$`)
	var share map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &share)
	for _, key := range []string{"createdAt", "updatedAt", "expiresAt"} {
		if s, _ := share[key].(string); !iso.MatchString(s) {
			t.Errorf("%s = %v, want an ISO string", key, share[key])
		}
	}
	if share["expiresAt"] != "2100-01-01T00:00:00.000Z" {
		t.Errorf("expiresAt = %v", share["expiresAt"])
	}
}

func TestSharePlaybackSessionIDIsSeparateFromCookie(t *testing.T) {
	e := newEnv(t)
	e.share("sess-id", false)
	cookieVal := "11111111-1111-4111-8111-111111111111"
	cookie := &http.Cookie{Name: sessionCookie, Value: cookieVal}

	w := e.do("", "GET", "/public/share/sess-id", "", cookie)
	testassert.RequireStatus(t, w, 200, "get")
	var got struct {
		PlaybackSession struct {
			ID         string `json:"id"`
			DeviceInfo struct {
				DeviceID string `json:"deviceId"`
			} `json:"deviceInfo"`
		} `json:"playbackSession"`
	}
	testassert.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	if !ids.ValidV4(got.PlaybackSession.ID) || got.PlaybackSession.ID == cookieVal {
		t.Fatalf("playbackSession.id = %q, want fresh random v4 UUID != %q", got.PlaybackSession.ID, cookieVal)
	}
	if got.PlaybackSession.DeviceInfo.DeviceID != cookieVal {
		t.Fatalf("deviceInfo.deviceId = %q, want %q", got.PlaybackSession.DeviceInfo.DeviceID, cookieVal)
	}

	// Reusing the same cookie returns the same open playbackSession.
	again := e.do("", "GET", "/public/share/sess-id", "", cookie)
	var second struct {
		PlaybackSession struct {
			ID string `json:"id"`
		} `json:"playbackSession"`
	}
	_ = json.Unmarshal(again.Body.Bytes(), &second)
	if second.PlaybackSession.ID != got.PlaybackSession.ID {
		t.Fatalf("reused cookie session id = %q, want %q", second.PlaybackSession.ID, got.PlaybackSession.ID)
	}
	if cookies := w.Result().Cookies(); len(cookies) == 0 || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie SameSite = %v, want SameSiteLaxMode", cookies)
	}
}

func TestShareSessionCapacityAndTTLEviction(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	store := &sessions{
		ttl:  time.Hour,
		max:  3,
		now:  func() time.Time { return now },
		byID: map[string]*session{},
	}

	// Fill to capacity: s1 at t=0, s2 at t=10m, s3 at t=20m.
	store.put(session{shareSessionID: "s1", ID: "p1"})
	now = now.Add(10 * time.Minute)
	store.put(session{shareSessionID: "s2", ID: "p2"})
	now = now.Add(10 * time.Minute)
	store.put(session{shareSessionID: "s3", ID: "p3"})

	// Touch s1 so s2 becomes the oldest lastSeen.
	now = now.Add(5 * time.Minute)
	if _, ok := store.get("s1"); !ok {
		t.Fatal("s1 missing before expiry")
	}

	// Inserting s4 at capacity evicts s2 (oldest lastSeen).
	now = now.Add(5 * time.Minute)
	store.put(session{shareSessionID: "s4", ID: "p4"})
	if len(store.byID) != 3 {
		t.Fatalf("len(byID) = %d, want 3", len(store.byID))
	}
	if _, ok := store.get("s2"); ok {
		t.Fatal("expected oldest session s2 to be evicted")
	}
	for _, id := range []string{"s1", "s3", "s4"} {
		if _, ok := store.get(id); !ok {
			t.Fatalf("expected %s to remain", id)
		}
	}

	// Advance past TTL: expired sessions are pruned first on put when full, and rejected on get/update.
	now = now.Add(2 * time.Hour)
	store.put(session{shareSessionID: "s5", ID: "p5"})
	if len(store.byID) != 1 {
		t.Fatalf("expected expired s1, s3, s4 to be pruned on put, got len=%d", len(store.byID))
	}
	if _, ok := store.get("s1"); ok {
		t.Fatal("expired session s1 was returned by get")
	}
	// Advance past TTL again while below capacity: get/update still rejects and deletes expired entry.
	now = now.Add(2 * time.Hour)
	if _, ok := store.get("s5"); ok {
		t.Fatal("expired session s5 was returned by get")
	}
	if len(store.byID) != 0 {
		t.Fatalf("expected expired s5 to be deleted on get, got len=%d", len(store.byID))
	}
}

func TestCreateSharePurgesExpiredConflictAndDropsSessions(t *testing.T) {
	e := newEnv(t)
	e.share("exp-slug", true)
	cookie := e.do("", "GET", "/public/share/exp-slug", "", nil).Result().Cookies()[0]
	if len(e.h.OpenSessions()) != 1 {
		t.Fatalf("expected 1 open share session")
	}

	// Expire the share in DB, then re-create a share for the same item and slug.
	e.exec(`UPDATE mediaItemShares SET expiresAt = ? WHERE slug = 'exp-slug'`, db.FromMillis(time.Now().Add(-time.Minute).UnixMilli()))
	body := `{"slug":"exp-slug","expiresAt":0,"mediaItemType":"book","mediaItemId":"` + bookMid + `","isDownloadable":false}`
	testassert.RequireStatus(t, e.do(rootID, "POST", "/api/share/mediaitem", body, nil), 201, "re-creating expired share")
	if e.closed() != 1 {
		t.Fatalf("share_closed = %d, want 1", e.closed())
	}
	if got := e.h.OpenSessions(); len(got) != 0 {
		t.Fatalf("expired share session not dropped: %+v", got)
	}
	// Old cookie no longer resumes the old session (a fresh session ID is created for the new share).
	w2 := e.do("", "GET", "/public/share/exp-slug", "", cookie)
	if w2.Code != 200 || len(e.h.OpenSessions()) != 1 {
		t.Fatalf("re-opening new share = %d, open=%d", w2.Code, len(e.h.OpenSessions()))
	}

	// Rollback check: if another live conflict fails the transaction, the expired share is NOT purged or announced closed.
	otherBook := "54374ca2-e3c2-4121-93eb-4b0d806b241f"
	liveBody := `{"slug":"live-slug","expiresAt":0,"mediaItemType":"book","mediaItemId":"` + otherBook + `","isDownloadable":false}`
	testassert.RequireStatus(t, e.do(rootID, "POST", "/api/share/mediaitem", liveBody, nil), 201, "create live share")
	e.exec(`UPDATE mediaItemShares SET expiresAt = ? WHERE slug = 'exp-slug'`, db.FromMillis(time.Now().Add(-time.Minute).UnixMilli()))
	closedBefore := e.closed()
	conflictBody := `{"slug":"live-slug","expiresAt":0,"mediaItemType":"book","mediaItemId":"` + bookMid + `","isDownloadable":false}`
	testassert.RequireStatus(t, e.do(rootID, "POST", "/api/share/mediaitem", conflictBody, nil), 409, "live slug conflict")
	if e.closed() != closedBefore {
		t.Fatalf("rolled-back createShare emitted share_closed")
	}
	if len(e.h.OpenSessions()) != 1 {
		t.Fatalf("rolled-back createShare dropped in-memory session")
	}
}

func TestDeleteShareAndCloseFeedTransactions(t *testing.T) {
	e := newEnv(t)
	testassert.RequireStatus(t,
		e.do(rootID, "DELETE", "/api/share/mediaitem/missing-id", "", nil),
		404, "delete missing share")
	testassert.RequireStatus(t, e.do(rootID, "POST", "/api/feeds/missing-id/close", "", nil), 404, "close missing feed")
	if e.closed() != 0 {
		t.Fatalf("share_closed = %d, want 0", e.closed())
	}

	e.share("tx-share", false)
	var shareID string
	_ = e.d.Get(t.Context(), &shareID, `SELECT id FROM mediaItemShares WHERE slug = 'tx-share'`)
	_ = e.do("", "GET", "/public/share/tx-share", "", nil)
	e.exec(`CREATE TRIGGER fail_share_del BEFORE DELETE ON mediaItemShares BEGIN SELECT RAISE(ABORT, 'fail'); END;`)
	testassert.RequireStatus(t,
		e.do(rootID, "DELETE", "/api/share/mediaitem/"+shareID, "", nil),
		500, "delete share with trigger")
	if e.closed() != 0 || len(e.h.OpenSessions()) != 1 {
		t.Fatalf("failed deleteShare emitted share_closed or dropped session")
	}
	e.exec(`DROP TRIGGER fail_share_del;`)
	if w := e.do(rootID, "DELETE", "/api/share/mediaitem/"+shareID, "", nil); w.Code != 204 || e.closed() != 1 {
		t.Fatalf("delete share = %d, closed=%d", w.Code, e.closed())
	}

	feedBody := `{"serverAddress":"https://abs.example","slug":"tx-feed","metadataDetails":{"ownerName":"Owner","preventIndexing":false}}`
	testassert.RequireStatus(t, e.do(rootID, "POST", "/api/feeds/item/"+itemMid+"/open", feedBody, nil), 200, "open feed")
	var feedID string
	_ = e.d.Get(t.Context(), &feedID, `SELECT id FROM feeds WHERE slug = 'tx-feed'`)
	e.exec(`CREATE TRIGGER fail_feed_del BEFORE DELETE ON feeds BEGIN SELECT RAISE(ABORT, 'fail'); END;`)
	testassert.RequireStatus(t,
		e.do(rootID, "POST", "/api/feeds/"+feedID+"/close", "", nil),
		500, "close feed with trigger")
	for _, ev := range e.events {
		if ev.name == "rss_feed_closed" {
			t.Fatalf("failed closeFeed emitted rss_feed_closed")
		}
	}
	e.exec(`DROP TRIGGER fail_feed_del;`)
	testassert.RequireStatus(t, e.do(rootID, "POST", "/api/feeds/"+feedID+"/close", "", nil), 200, "close feed")
	var feedClosed int
	for _, ev := range e.events {
		if ev.name == "rss_feed_closed" {
			feedClosed++
		}
	}
	if feedClosed != 1 {
		t.Fatalf("rss_feed_closed = %d, want 1", feedClosed)
	}
}

func TestShareProgressRejectsCrossShareCookieAndOpenSessions(t *testing.T) {
	e := newEnv(t)
	e.exec(`DELETE FROM mediaItemShares`)
	testassert.RequireStatus(t,
		e.do(rootID, "POST", "/api/share/mediaitem", `{"slug":"share-a","expiresAt":0,"mediaItemType":"book","mediaItemId":"`+bookMid+`"}`, nil),
		201, "create share-a")
	otherBook := "54374ca2-e3c2-4121-93eb-4b0d806b241f"
	testassert.RequireStatus(t,
		e.do(rootID, "POST", "/api/share/mediaitem", `{"slug":"share-b","expiresAt":0,"mediaItemType":"book","mediaItemId":"`+otherBook+`"}`, nil),
		201, "create share-b")
	cookieA := e.do("", "GET", "/public/share/share-a?t=5", "", nil).Result().Cookies()[0]

	// Using share A's cookie against share B's progress endpoint must fail 404 and leave A untouched.
	testassert.RequireStatus(t,
		e.do("", "PATCH", "/public/share/share-b/progress", `{"currentTime":20}`, cookieA),
		404, "cross-share progress")
	open := e.h.OpenSessions()
	if len(open) != 1 {
		t.Fatalf("OpenSessions len = %d, want 1", len(open))
	}
	sess, ok := open[0].(session)
	if !ok || sess.CurrentTime != 5 {
		t.Fatalf("OpenSessions[0] = %+v, want CurrentTime=5", open[0])
	}
}

func TestShareFolderDownloadStaysInsideTheLibrary(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.flac"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE libraryItems SET path = ?, isFile = 0 WHERE id = ?`, dir, itemMid)
	e.share("dir", true)
	cookie := e.do("", "GET", "/public/share/dir", "", nil).Result().Cookies()[0]
	if w := e.do("", "GET", "/public/share/dir/download", "", cookie); w.Code != 404 {
		t.Fatalf("folder outside the library = %d", w.Code)
	}
	e.exec(`UPDATE libraryFolders SET path = ? WHERE libraryId = (SELECT libraryId FROM libraryItems WHERE id = ?)`, dir, itemMid)
	w := e.do("", "GET", "/public/share/dir/download", "", cookie)
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if w.Code != 200 || err != nil || len(zr.File) != 1 || zr.File[0].Name != "a.flac" {
		t.Fatalf("folder inside the library = %d %v", w.Code, err)
	}
	// Single-file share outside the library must also be refused.
	outside := filepath.Join(t.TempDir(), "secret.flac")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE libraryItems SET path = ?, isFile = 1 WHERE id = ?`, outside, itemMid)
	if w := e.do("", "GET", "/public/share/dir/download", "", cookie); w.Code != 404 {
		t.Fatalf("single file outside the library = %d, want 404", w.Code)
	}
}

func TestShareCookieSecureOnHTTPS(t *testing.T) {
	e := newEnv(t)
	e.share("pub", false)
	for _, tc := range []struct {
		proto string
		want  bool
	}{{"", false}, {"https", true}} {
		r := httptest.NewRequest("GET", "/public/share/pub", nil)
		if tc.proto != "" {
			r.Header.Set("X-Forwarded-Proto", tc.proto)
		}
		w := httptest.NewRecorder()
		e.mux.ServeHTTP(w, r)
		cookies := w.Result().Cookies()
		if w.Code != 200 || len(cookies) == 0 || cookies[0].Secure != tc.want {
			t.Errorf("proto %q: code %d cookies %v, want Secure=%v", tc.proto, w.Code, cookies, tc.want)
		}
	}
}

func TestWriteEpisodesDuplicateFilePath(t *testing.T) {
	e := newEnv(t)
	h := New(e.d, nil, "")
	ctx := t.Context()
	now := db.Now()
	feed := db.Feed{ID: "feed-1", Slug: db.Ptr("s"), CreatedAt: now, UpdatedAt: now}
	if err := e.d.Insert(ctx, "feeds", &feed); err != nil {
		t.Fatal(err)
	}
	mk := func(path *string) episodeSource { return episodeSource{FeedEpisode: db.FeedEpisode{FilePath: path}} }
	same := db.Ptr("/a/1.mp3")
	src := &source{episodes: []episodeSource{mk(same), mk(same), mk(nil), mk(nil)}}
	for range 2 { // the second run matches the rows written by the first
		var old []db.FeedEpisode
		if err := e.d.Select(ctx, &old, `SELECT * FROM feedEpisodes WHERE feedId = ?`, feed.ID); err != nil {
			t.Fatal(err)
		}
		rows, err := h.writeEpisodes(ctx, feed, src, old)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, r := range rows {
			if seen[r.ID] {
				t.Fatalf("duplicate episode id %s", r.ID)
			}
			seen[r.ID] = true
		}
	}
}
