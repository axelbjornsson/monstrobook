package podcast

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/config"
	"monstrobook/internal/db"
	"monstrobook/internal/db/dbtest"
	"monstrobook/internal/events"
	"monstrobook/internal/filterdata"
	"monstrobook/internal/item"
	"monstrobook/internal/settings"
	"monstrobook/internal/testassert"
)

const (
	testItem    = "eeb6224f-1316-40c8-b8bf-00804cc90436"
	testPod     = "a477b353-4058-4b9e-8399-49781256fc24"
	testFolder  = "707e28b2-414a-4996-be70-fbfcdb687727"
	testLib     = "61d2b487-8714-4575-ad70-147fd4ee924b"
	testEpisode = "c2b5b947-590f-4fe7-a9cd-ef18855a1ddb"
)

type event struct {
	event   string
	payload any
}

type note struct {
	event string
	data  map[string]any
}

// rig is a Handler over a copy of the fixture install whose podcast folder is a
// temporary directory.
type rig struct {
	h       *Handler
	filters *filterdata.Cache
	d       *db.DB
	root    string
	events  chan event
	notes   chan note
}

func newRig(t *testing.T) *rig {
	t.Helper()
	t.Setenv("SSRF_REQUEST_FILTER_WHITELIST", "127.0.0.1")
	r := &rig{d: dbtest.Fixture(t), filters: filterdata.NewCache(), root: t.TempDir(), events: make(chan event, 256), notes: make(chan note, 16)}
	for _, q := range []string{
		"UPDATE libraryItems SET path='" + r.root + "' WHERE mediaType='podcast'",
		"UPDATE libraryFolders SET path='" + r.root + "' WHERE id='" + testFolder + "'",
	} {
		if _, err := r.d.Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	st, err := settings.NewStore(context.Background(), r.d, os.Getenv, t.TempDir())
	testassert.NoError(t, err)
	r.h = New(r.d, st, r.filters, config.Config{MaxFailedEpisodeChecks: 2}, func(_, name string, payload any) {
		select {
		case r.events <- event{name, payload}:
		default:
		}
	}, func(_ context.Context, name string, data map[string]any) error {
		r.notes <- note{name, data}
		return nil
	}, func(_ context.Context, changes []item.PlaylistChange) {
		for _, c := range changes {
			name := "playlist_updated"
			if c.Removed {
				name = "playlist_removed"
			}
			select {
			case r.events <- event{name, c.Playlist.ID}:
			default:
			}
		}
	})
	t.Cleanup(r.h.Close)
	return r
}

// serve sends a request through the routes as the named fixture user.
func (r *rig) serve(t *testing.T, username, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var row db.User
	testassert.NoError(t, r.d.Get(context.Background(), &row, `SELECT * FROM users WHERE username=?`, username))
	mux := http.NewServeMux()
	r.h.Routes(mux)
	req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(auth.WithUser(context.Background(), auth.NewPrincipal(row)))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func (r *rig) sql(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := r.d.Exec(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) count(t *testing.T, query string) int {
	t.Helper()
	var n int
	testassert.NoError(t, r.d.Get(context.Background(), &n, query))
	return n
}

// waitEvent returns the next event with the name, skipping others.
func (r *rig) waitEvent(t *testing.T, name string) any {
	t.Helper()
	for {
		select {
		case e := <-r.events:
			if e.event == name {
				return e.payload
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no %s event", name)
		}
	}
}

func (r *rig) idle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if q, cur := r.h.EpisodeDownloads(testItem); len(q) == 0 && cur == nil {
			return
		}
		time.Sleep(2 * time.Millisecond) // polling a condition, not a delay
	}
	t.Fatal("downloads never went idle")
}

// episodeServer serves a tone per path; a gated path blocks until its channel
// closes or the client goes away.
type episodeServer struct {
	*httptest.Server
	mu        sync.Mutex
	gates     map[string]chan struct{}
	requested []string
	hits      chan string
	cancelled chan string
}

func newEpisodeServer(t *testing.T) *episodeServer {
	s := &episodeServer{gates: map[string]chan struct{}{}, hits: make(chan string, 16), cancelled: make(chan string, 4)}
	tone := testToneWAV(.25)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requested = append(s.requested, r.URL.Path)
		gate := s.gates[r.URL.Path]
		s.mu.Unlock()
		s.hits <- r.URL.Path
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				s.cancelled <- r.URL.Path
				return
			}
		}
		if strings.Contains(r.URL.Path, "bad") {
			http.Error(w, "fixture failure", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(tone)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *episodeServer) gate(path string) chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := make(chan struct{})
	s.gates[path] = g
	return g
}

func (s *episodeServer) hit(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-s.hits:
		if got != want {
			t.Fatalf("server saw %s, want %s", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("server never saw %s", want)
	}
}

func (s *episodeServer) requests() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.requested, ",")
}

func (r *rig) download(t *testing.T, s *episodeServer, titlesToPaths ...string) {
	t.Helper()
	type epReq struct {
		Title     string    `json:"title"`
		Enclosure enclosure `json:"enclosure"`
	}
	var eps []epReq
	for i := 0; i < len(titlesToPaths); i += 2 {
		eps = append(eps, epReq{Title: titlesToPaths[i], Enclosure: enclosure{URL: s.URL + titlesToPaths[i+1]}})
	}
	body, _ := json.Marshal(eps)
	testassert.RequireStatus(t,
		r.serve(t, "trial-root", "POST", "/api/podcasts/"+testItem+"/download-episodes", string(body)),
		200, "download-episodes")
}

func TestDownloadsRunOneAtATimeInQueueOrder(t *testing.T) {
	r, srv := newRig(t), newEpisodeServer(t)
	ga, gb, gc := srv.gate("/a.wav"), srv.gate("/b.wav"), srv.gate("/c.wav")
	r.download(t, srv, "A", "/a.wav", "B", "/b.wav", "C", "/c.wav")
	srv.hit(t, "/a.wav")
	queued, current := r.h.EpisodeDownloads(testItem)
	if len(queued) != 2 || queued[0].URL != srv.URL+"/b.wav" || current == nil || current.URL != srv.URL+"/a.wav" || current.StartedAt == nil {
		t.Fatalf("queued %+v current %+v", queued, current)
	}
	r.download(t, srv, "A again", "/a.wav", "B again", "/b.wav") // already running or queued
	if queued, _ = r.h.EpisodeDownloads(testItem); len(queued) != 2 {
		t.Fatalf("duplicates were queued: %+v", queued)
	}
	close(ga)
	srv.hit(t, "/b.wav")
	close(gb)
	srv.hit(t, "/c.wav")
	close(gc)
	r.idle(t)
	if got := srv.requests(); got != "/a.wav,/b.wav,/c.wav" {
		t.Errorf("request order = %s", got)
	}
	if n := r.count(t, `SELECT COUNT(*) FROM podcastEpisodes`); n != 6 {
		t.Errorf("episode rows = %d, want 6", n)
	}
	if n := r.count(t, `SELECT numEpisodes FROM podcasts`); n != 6 {
		t.Errorf("numEpisodes = %d, want 6", n)
	}
}

func TestClearQueueDropsWaitingDownloadsOnly(t *testing.T) {
	r, srv := newRig(t), newEpisodeServer(t)
	ga := srv.gate("/a.wav")
	r.download(t, srv, "A", "/a.wav", "B", "/b.wav")
	srv.hit(t, "/a.wav")
	testassert.RequireStatus(t,
		r.serve(t, "trial-listener", "GET", "/api/podcasts/"+testItem+"/clear-queue", ""),
		403, "listener clear-queue")
	testassert.RequireStatus(t,
		r.serve(t, "trial-root", "GET", "/api/podcasts/"+testItem+"/clear-queue", ""),
		200, "clear-queue")
	if got := r.waitEvent(t, "episode_download_queue_cleared"); got != testItem {
		t.Errorf("cleared payload = %v", got)
	}
	if q, cur := r.h.EpisodeDownloads(testItem); len(q) != 0 || cur == nil {
		t.Fatalf("after clear queued %+v current %+v", q, cur)
	}
	close(ga)
	r.idle(t)
	if got := srv.requests(); got != "/a.wav" {
		t.Errorf("requests = %s", got)
	}
}

func TestFailedDownloadIsReportedAndQueueContinues(t *testing.T) {
	r, srv := newRig(t), newEpisodeServer(t)
	r.download(t, srv, "Bad", "/bad.wav", "Good", "/good.wav")
	first := r.waitEvent(t, "episode_download_finished")
	if v, _ := json.Marshal(first); !strings.Contains(string(v), `"failed":true`) || !strings.Contains(string(v), `"isFinished":true`) {
		t.Fatalf("failed download = %s", v)
	}
	r.waitEvent(t, "episode_download_finished")
	r.idle(t)
	if n := r.count(t, `SELECT COUNT(*) FROM podcastEpisodes`); n != 4 {
		t.Errorf("episode rows = %d, want 4 (only Good added)", n)
	}
}

func TestCloseCancelsRunningDownloadAndDropsQueue(t *testing.T) {
	r, srv := newRig(t), newEpisodeServer(t)
	srv.gate("/a.wav") // never released: only cancellation ends the request
	r.download(t, srv, "A", "/a.wav", "B", "/b.wav")
	srv.hit(t, "/a.wav")
	r.h.Close()
	r.h.Close()
	select {
	case <-srv.cancelled:
	default:
		select {
		case <-srv.cancelled:
		case <-time.After(5 * time.Second):
			t.Fatal("Close left the running download's request open")
		}
	}
	if got := srv.requests(); got != "/a.wav" {
		t.Errorf("requests after Close = %s", got)
	}
}

func TestRescheduleFollowsAutoDownloadSettings(t *testing.T) {
	r := newRig(t)
	next := func() []time.Time {
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local)
		var out []time.Time
		for _, e := range r.h.cron.Entries() {
			out = append(out, e.Schedule.Next(base))
		}
		return out
	}
	set := func(auto int, schedule string) {
		r.sql(t, `UPDATE podcasts SET autoDownloadEpisodes=?,autoDownloadSchedule=? WHERE id=?`, auto, schedule, testPod)
		r.h.Reschedule(context.Background(), testItem)
	}
	at := func(h, m int) time.Time { return time.Date(2026, 1, 1, h, m, 0, 0, time.Local) }
	if got := next(); len(got) != 0 {
		t.Fatalf("entries before configuration: %v", got)
	}
	set(1, "30 2 * * *")
	if got := next(); len(got) != 1 || !got[0].Equal(at(2, 30)) {
		t.Fatalf("after enabling: %v", got)
	}
	set(1, "0 5 * * *")
	if got := next(); len(got) != 1 || !got[0].Equal(at(5, 0)) {
		t.Fatalf("after changing: %v", got)
	}
	set(1, "not a cron")
	set(0, "15 1 * * *")
	if got := next(); len(got) != 0 {
		t.Fatalf("entries left: %v", got)
	}
}

func (r *rig) wantNote(t *testing.T, event string, numFailed int) {
	t.Helper()
	select {
	case n := <-r.notes:
		if n.event != event || n.data["numFailed"] != numFailed {
			t.Fatalf("notification = %+v, want %s #%d", n, event, numFailed)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no %s notification", event)
	}
}

// Failed checks count in a row; a good check resets the count, and the
// maxFailedChecks-th failure disables auto-download.
func TestFailedFeedChecksDisableAutoDownload(t *testing.T) {
	r := newRig(t)
	var mu sync.Mutex
	healthy := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		ok := healthy
		mu.Unlock()
		if !ok {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(feedXML(feedItem("Old", "old", "Mon, 02 Jan 2006 15:04:05 GMT", "/old.wav"))))
	}))
	defer srv.Close()
	r.sql(t, `UPDATE podcasts SET feedURL=?,autoDownloadEpisodes=1 WHERE id=?`, srv.URL, testPod)
	setHealthy := func(v bool) { mu.Lock(); healthy = v; mu.Unlock() }
	r.h.runScheduled(testItem)
	r.wantNote(t, "onRSSFeedFailed", 1)
	setHealthy(true)
	r.h.runScheduled(testItem)
	setHealthy(false)
	r.h.runScheduled(testItem)
	r.wantNote(t, "onRSSFeedFailed", 1) // the healthy check reset the count
	if r.count(t, `SELECT autoDownloadEpisodes FROM podcasts`) != 1 {
		t.Fatal("auto-download disabled too early")
	}
	r.h.runScheduled(testItem)
	r.wantNote(t, "onRSSFeedDisabled", 2)
	if r.count(t, `SELECT autoDownloadEpisodes FROM podcasts`) != 0 {
		t.Fatal("auto-download still on")
	}
}

func TestScheduledRunDownloadsNewEpisodesAndNotifies(t *testing.T) {
	r, srv := newRig(t), newEpisodeServer(t)
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.ReplaceAll(feedXML(feedItem("Fresh", "g1", "Mon, 02 Mar 2099 10:00:00 GMT", "/fresh.wav")), "EPIS", srv.URL)))
	}))
	defer feed.Close()
	r.sql(t, `UPDATE podcasts SET feedURL=?,autoDownloadEpisodes=1 WHERE id=?`, feed.URL, testPod)
	r.h.runScheduled(testItem)
	r.waitEvent(t, "episode_added")
	r.wantNoteEvent(t, "onPodcastEpisodeDownloaded")
	r.idle(t)
	var guid string
	if err := r.d.Get(context.Background(), &guid, `SELECT json_extract(extraData,'$.guid') FROM podcastEpisodes WHERE title='Fresh'`); err != nil || guid != "g1" {
		t.Fatalf("guid = %q, %v", guid, err)
	}
	r.h.runScheduled(testItem) // nothing new now
	time.Sleep(100 * time.Millisecond)
	if n := r.count(t, `SELECT COUNT(*) FROM podcastEpisodes WHERE title='Fresh'`); n != 1 {
		t.Fatalf("Fresh downloaded %d times", n)
	}
}

func (r *rig) wantNoteEvent(t *testing.T, event string) {
	t.Helper()
	select {
	case n := <-r.notes:
		if n.event != event {
			t.Fatalf("notification = %s, want %s", n.event, event)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no %s notification", event)
	}
}

func TestEpisodePatchAndDelete(t *testing.T) {
	r := newRig(t)
	path := "/api/podcasts/" + testItem + "/episode/" + testEpisode
	title := func() string {
		var s string
		testassert.NoError(t, r.d.Get(context.Background(), &s, `SELECT COALESCE(title,'<null>') FROM podcastEpisodes WHERE id=?`, testEpisode))
		return s
	}
	for _, tc := range []struct {
		body, title string
		events      int
	}{
		{`{}`, "Pilot Episode", 0},
		{`{"title":"Pilot Episode"}`, "Pilot Episode", 0},
		{`{"chapters":[{"title":"bad"}]}`, "Pilot Episode", 0},             // no start
		{`{"chapters":[{"title":"","start":2}]}`, "Pilot Episode", 0},      // empty title
		{`{"chapters":[{"title":"intro","start":0}]}`, "Pilot Episode", 1}, // start 0 is valid since v2.39.0
		{`{"enclosure":{"url":"http://x/e.mp3","length":"12.7"}}`, "Pilot Episode", 1},
		{`{"title":"","description":"<p>x</p><script>bad</script>","chapters":[{"title":"part","start":1}]}`, "", 1},
	} {
		if w := r.serve(t, "trial-root", "PATCH", path, tc.body); w.Code != 200 || strings.Contains(w.Body.String(), "<script>") {
			t.Fatalf("%s: %d %s", tc.body, w.Code, w.Body)
		}
		if got := title(); got != tc.title && !(tc.title == "" && got == "") {
			t.Fatalf("%s: title %q", tc.body, got)
		}
		if got := len(r.events); got != tc.events {
			t.Fatalf("%s: %d events, want %d", tc.body, got, tc.events)
		}
		for len(r.events) > 0 {
			<-r.events
		}
	}
	testassert.CheckStatus(t, r.serve(t, "trial-root", "PATCH", path, `{"title":3}`), 400, "wrong type")
	testassert.CheckStatus(t, r.serve(t, "trial-listener", "PATCH", path, `{"title":"x"}`), 403, "listener patch")
	if w := r.serve(t, "trial-listener", "GET", path, ""); w.Code != 200 || strings.Contains(w.Body.String(), "audioTrack") {
		t.Errorf("listener get = %d %s", w.Code, w.Body)
	}
	testassert.RequireStatus(t, r.serve(t, "trial-root", "DELETE", path, ""), 200, "delete")
	if n := r.count(t, `SELECT COUNT(*) FROM podcastEpisodes`); n != 2 {
		t.Errorf("episodes after delete = %d", n)
	}
	if n := r.count(t, `SELECT numEpisodes FROM podcasts`); n != 2 {
		t.Errorf("numEpisodes = %d", n)
	}
	var files []db.LibraryFile
	var raw db.JSON[[]db.LibraryFile]
	testassert.NoError(t, r.d.Get(context.Background(), &raw, `SELECT libraryFiles FROM libraryItems WHERE id=?`, testItem))
	files = raw.V
	if len(files) != 3 {
		t.Errorf("libraryFiles after delete = %d, want 3", len(files))
	}
	testassert.CheckStatus(t, r.serve(t, "trial-root", "DELETE", path, ""), 404, "second delete")
}

func TestCreatePodcast(t *testing.T) {
	r := newRig(t)
	body := func(path, extra string) string {
		return `{"libraryId":"` + testLib + `","folderId":"` + testFolder + `","path":"` + path + `","media":{` + extra + `"metadata":{"title":"The New Show","description":"<p>x</p><script>bad</script>","itunesId":12345,"genres":["Arts"]}}}`
	}
	post := func(b string) *httptest.ResponseRecorder { return r.serve(t, "trial-root", "POST", "/api/podcasts", b) }
	w := post(body(r.root+"/New Show", `"autoDownloadEpisodes":true,"autoDownloadSchedule":"5 4 * * *","tags":["weekly"],`))
	if w.Code != 200 || strings.Contains(w.Body.String(), "<script>") {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), `"lastScan"`) || strings.Contains(w.Body.String(), `"scanVersion"`) {
		t.Errorf("create response unexpectedly includes lastScan/scanVersion: %s", w.Body)
	}
	addedEv, _ := json.Marshal(r.waitEvent(t, "item_added"))
	if strings.Contains(string(addedEv), `"lastScan"`) || strings.Contains(string(addedEv), `"scanVersion"`) {
		t.Errorf("item_added unexpectedly includes lastScan/scanVersion: %s", addedEv)
	}
	var numEpisodes int64
	if err := r.d.Get(context.Background(), &numEpisodes, `SELECT numEpisodes FROM podcasts WHERE title='The New Show'`); err != nil || numEpisodes != 0 {
		t.Errorf("numEpisodes = %d, %v, want 0", numEpisodes, err)
	}
	if _, err := os.Stat(filepath.Join(r.root, "New Show")); err != nil {
		t.Errorf("folder not made: %v", err)
	}
	var id string
	if err := r.d.Get(context.Background(), &id, `SELECT itunesId FROM podcasts WHERE title='The New Show'`); err != nil || id != "12345" {
		t.Errorf("itunesId = %q, %v", id, err)
	}
	if len(r.h.cron.Entries()) != 1 {
		t.Errorf("cron entries = %d, want 1", len(r.h.cron.Entries()))
	}
	// The web client sends these inside media (NewModal.vue); upstream reads them there.
	var stored db.Podcast
	testassert.NoError(t, r.d.Get(context.Background(), &stored, `SELECT * FROM podcasts WHERE title='The New Show'`))
	if !bool(stored.AutoDownloadEpisodes) || db.Val(stored.AutoDownloadSchedule) != "5 4 * * *" || !slices.Equal(stored.Tags.V, []string{"weekly"}) {
		t.Errorf("stored auto=%v schedule=%q tags=%v", stored.AutoDownloadEpisodes, db.Val(stored.AutoDownloadSchedule), stored.Tags.V)
	}
	// The same keys at the top level are not part of the protocol and are ignored.
	testassert.RequireStatus(t,
		post(`{"libraryId":"`+testLib+`","folderId":"`+testFolder+`","path":"`+r.root+`/Top Level","autoDownloadEpisodes":true,"media":{"metadata":{"title":"Top Level"}}}`),
		200, "create")
	if n := r.count(t, `SELECT autoDownloadEpisodes FROM podcasts WHERE title='Top Level'`); n != 0 {
		t.Errorf("top-level autoDownloadEpisodes was applied")
	}
	for name, tc := range map[string]struct {
		user, body string
		want       int
	}{
		"duplicate": {"trial-root", body(r.root+"/New Show", ""), 400},
		"outside":   {"trial-root", body(filepath.Dir(r.root)+"/elsewhere", ""), 400},
		"bad cron":  {"trial-root", body(r.root+"/Cron", `"autoDownloadSchedule":"bad",`), 400},
		"not admin": {"trial-listener", body(r.root+"/Nope", ""), 403},
		"no media":  {"trial-root", `{"libraryId":"x"}`, 400},
		"unknown":   {"trial-root", strings.Replace(body(r.root+"/F", ""), testFolder, "none", 1), 404},
		"malformed": {"trial-root", `{`, 400},
	} {
		testassert.CheckStatus(t, r.serve(t, tc.user, "POST", "/api/podcasts", tc.body), tc.want, "%s", name)
	}
	if _, err := os.Stat(filepath.Join(r.root, "Cron")); !os.IsNotExist(err) {
		t.Errorf("rejected podcast left a folder: %v", err)
	}
}

func TestFeedOPMLAndSearchRoutes(t *testing.T) {
	r := newRig(t)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(feedXML(feedItem("Long Road Home", "g", "Mon, 02 Mar 2026 10:00:00 GMT", "/a.wav"), feedItem("Cooking", "h", "Tue, 03 Mar 2026 10:00:00 GMT", "/b.wav"))))
	_ = zw.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(gz.Bytes())
	}))
	defer srv.Close()
	r.sql(t, `UPDATE podcasts SET feedURL=?`, srv.URL)
	w := r.serve(t, "trial-root", "POST", "/api/podcasts/feed", `{"rssFeed":"`+srv.URL+`"}`)
	var out struct{ Podcast feed }
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 || db.Val(out.Podcast.Metadata.Title) != "Fixture Cast" || len(out.Podcast.Episodes) != 2 {
		t.Fatalf("feed = %d %s", w.Code, w.Body)
	}
	if out.Podcast.Metadata.Link != nil || out.Podcast.Metadata.PubDate != nil || out.Podcast.Metadata.Type != nil || out.Podcast.Metadata.Categories == nil || len(out.Podcast.Metadata.Categories) != 0 {
		t.Errorf("feed metadata nullability = %+v", out.Podcast.Metadata)
	}
	for body, want := range map[string]int{`{"rssFeed":"nope"}`: 400, `{"rssFeed":"http://127.0.0.1:1/x"}`: 404} {
		testassert.CheckStatus(t, r.serve(t, "trial-root", "POST", "/api/podcasts/feed", body), want, "%s", body)
	}
	for _, query := range []string{"long+road+home", "Road", "c%C3%B3oking"} {
		w = r.serve(t, "trial-root", "GET", "/api/podcasts/"+testItem+"/search-episode?title="+query, "")
		var found struct {
			Episodes []struct{ Episode feedEpisode }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &found); err != nil || len(found.Episodes) != 1 {
			t.Fatalf("search(%s) = %d %s", query, w.Code, w.Body)
		}
	}
	testassert.CheckStatus(t,
		r.serve(t, "trial-root", "POST", "/api/podcasts/"+testItem+"/match-episodes", `{bad json`),
		400, "match-episodes bad json")
	testassert.CheckStatus(t,
		r.serve(t, "trial-listener", "POST", "/api/podcasts/"+testItem+"/match-episodes", ""),
		403, "match-episodes listener")
	testassert.CheckStatus(t,
		r.serve(t, "trial-root", "POST", "/api/podcasts/"+testItem+"/match-episodes", ""),
		200, "match-episodes empty body")
	r.sql(t, `UPDATE podcasts SET feedURL='http://127.0.0.1:1/x'`)
	if w = r.serve(t, "trial-root", "GET", "/api/podcasts/"+testItem+"/search-episode?title=x", ""); strings.TrimSpace(w.Body.String()) != `{"episodes":null}` {
		t.Errorf("unreadable feed search = %s", w.Body)
	}
	if w = r.serve(t, "trial-root", "GET", "/api/podcasts/"+testItem+"/checknew", ""); strings.TrimSpace(w.Body.String()) != `{"episodes":[]}` {
		t.Errorf("unreadable feed checknew = %s", w.Body)
	}
}

func TestQuickMatchFillsUnmatchedEpisodes(t *testing.T) {
	r := newRig(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(feedXML(feedItem("Pilot Episode", "g", "Mon, 02 Mar 2026 10:00:00 GMT", "/a.wav"), feedItem("Unrelated", "h", "Tue, 03 Mar 2026 10:00:00 GMT", "/b.wav"))))
	}))
	defer srv.Close()
	r.sql(t, `UPDATE podcasts SET feedURL=?`, srv.URL)
	n, err := r.h.QuickMatchEpisodes(context.Background(), testItem, false)
	if err != nil || n != 1 {
		t.Fatalf("matched %d, %v", n, err)
	}
	var row struct {
		URL       string `db:"enclosureURL"`
		Season    string `db:"season"`
		Subtitle  string `db:"subtitle"`
		Published string `db:"publishedAt"`
	}
	testassert.NoError(t, r.d.Get(context.Background(), &row, `SELECT enclosureURL,season,COALESCE(subtitle,'') AS subtitle,publishedAt FROM podcastEpisodes WHERE id=?`, testEpisode))
	url, season, subtitle := row.URL, row.Season, row.Subtitle
	if !strings.HasSuffix(url, "/a.wav") || season != "1" || subtitle != "sub Pilot Episode" {
		t.Errorf("row = %q %q %q", url, season, subtitle)
	}
	if n, err = r.h.QuickMatchEpisodes(context.Background(), testItem, false); err != nil || n != 0 {
		t.Errorf("second run matched %d, %v", n, err)
	}
}

func TestLibraryRoutes(t *testing.T) {
	r := newRig(t)
	get := func(user, path string) *httptest.ResponseRecorder { return r.serve(t, user, "GET", path, "") }
	if w := get("trial-root", "/api/libraries/"+testLib+"/recent-episodes?limit=2&page=0"); w.Code != 200 || strings.Count(w.Body.String(), `"libraryId"`) != 2 {
		t.Errorf("recent = %d %s", w.Code, w.Body)
	}
	testassert.CheckStatus(t,
		get("trial-root", "/api/libraries/51bf3bdf-f246-4f7d-b0a6-9059e4d0ed41/recent-episodes?limit=2"),
		404, "book library recent")
	testassert.CheckStatus(t, get("trial-root", "/api/libraries/none/episode-downloads"), 404, "unknown library")
	testassert.CheckStatus(t,
		get("trial-root", "/api/libraries/"+testLib+"/recent-episodes?limit=-1"),
		400, "negative limit")
	if w := get("trial-root", "/api/libraries/"+testLib+"/episode-downloads"); strings.TrimSpace(w.Body.String()) != `{"queue":[]}` {
		t.Errorf("idle downloads = %s", w.Body)
	}
}

func TestParseOPMLSelectsRSSOutlines(t *testing.T) {
	for name, tc := range map[string]struct {
		doc  string
		want []opmlFeed
	}{
		"flat":   {`<opml><body><outline type="rss" text="One" xmlUrl="https://a.example/1.xml"/><outline type="rss" title="Two" text="x" xmlUrl=" https://a.example/2.xml "/></body></opml>`, []opmlFeed{{"One", "https://a.example/1.xml"}, {"Two", "https://a.example/2.xml"}}},
		"nested": {`<opml><body><outline text="F"><outline type="rss" text="In" xmlUrl="https://a.example/3.xml"/><outline><outline type="RSS" text="Deep" xmlUrl="https://a.example/4.xml"/></outline></outline></body></opml>`, []opmlFeed{{"In", "https://a.example/3.xml"}, {"Deep", "https://a.example/4.xml"}}},
		"skips":  {`<opml><body><outline type="link" xmlUrl="https://a.example/6.xml"/><outline type="rss" text="No url"/></body></opml>`, []opmlFeed{}},
		"latin1": {"<?xml version=\"1.0\" encoding=\"windows-1252\"?><opml><body><outline type=\"rss\" text=\"Caf\xe9\" xmlUrl=\"https://a.example/9.xml\"/></body></opml>", []opmlFeed{{"Café", "https://a.example/9.xml"}}},
		"broken": {`<opml><body><outline type="rss" xmlUrl="https://a.example/8.xml"></body>`, []opmlFeed{}},
		"text":   {`hello`, []opmlFeed{}},
	} {
		if got := parseOPML(tc.doc); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %#v, want %#v", name, got, tc.want)
		}
	}
}

func TestFilterNewSelectsUnseenEpisodesAfterCutoff(t *testing.T) {
	guid, url := "g1", "http://x/seen.mp3"
	it := &item.Item{Podcast: &item.Podcast{Episodes: []item.Episode{
		{PodcastEpisode: db.PodcastEpisode{ExtraData: db.JSON[*db.EpisodeExtra]{V: &db.EpisodeExtra{GUID: &guid}}}},
		{PodcastEpisode: db.PodcastEpisode{EnclosureURL: &url}},
	}}}
	at := func(ms int64) *int64 { return &ms }
	other := "other"
	eps := []feedEpisode{
		{Title: "old", PublishedAt: at(50), Enclosure: enclosure{URL: "u1"}},
		{Title: "undated", Enclosure: enclosure{URL: "u2"}},
		{Title: "known guid", PublishedAt: at(200), GUID: &guid, Enclosure: enclosure{URL: "u3"}},
		{Title: "known url", PublishedAt: at(200), Enclosure: enclosure{URL: url}},
		{Title: "new a", PublishedAt: at(300), GUID: &other, Enclosure: enclosure{URL: "u4"}},
		{Title: "new b", PublishedAt: at(400), Enclosure: enclosure{URL: "u5"}},
		{Title: "new c", PublishedAt: at(500), Enclosure: enclosure{URL: "u6"}},
	}
	titles := func(limit int) (out []string) {
		for _, ep := range filterNew(eps, it, 100, limit) {
			out = append(out, ep.Title)
		}
		return out
	}
	if got := titles(0); !reflect.DeepEqual(got, []string{"new a", "new b", "new c"}) {
		t.Errorf("no limit: %v", got)
	}
	if got := titles(2); !reflect.DeepEqual(got, []string{"new a", "new b"}) {
		t.Errorf("limit 2: %v", got)
	}
}

func TestParseFeedShapesAndSanitizes(t *testing.T) {
	parsed, err := parseFeed([]byte(`<?xml version="1.0"?><rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:content="http://purl.org/rss/1.0/modules/content/"><channel><title>Cast</title><description><![CDATA[<p>Hi <script>x</script><strong>b</strong></p>]]></description><itunes:author>W</itunes:author><itunes:image href="https://e.test/c.jpg"/><itunes:category text="Arts"><itunes:category text="Books"/></itunes:category><item><title>E1</title><content:encoded><![CDATA[<p><a href="javascript:x">l</a></p>]]></content:encoded><itunes:duration>01:02:03</itunes:duration><guid>g</guid><enclosure url="https://e.test/1.mp3" type="audio/mpeg" length="12"/></item><item><title>no audio</title></item></channel></rss>`), "https://e.test/feed")
	testassert.NoError(t, err)
	m := parsed.Metadata
	if db.Val(m.Title) != "Cast" || db.Val(m.Image) != "https://e.test/c.jpg" || db.Val(m.FeedURL) != "https://e.test/feed" || !reflect.DeepEqual(m.Categories, []string{"Arts:Books"}) || strings.Contains(db.Val(m.Description), "script") {
		t.Errorf("metadata = %+v", m)
	}
	if m.Author == nil || *m.Author != "W" || m.Link != nil || m.PubDate != nil || m.Language != nil || m.Explicit != nil || m.Type != nil {
		t.Errorf("metadata pointers = %+v", m)
	}
	if len(parsed.Episodes) != 1 || *parsed.Episodes[0].DurationSeconds != 3723 || strings.Contains(parsed.Episodes[0].Description, "javascript:") || parsed.Episodes[0].Enclosure.Length != "12" {
		t.Errorf("episodes = %+v", parsed.Episodes)
	}
	for _, doc := range []string{`<feed xmlns="http://www.w3.org/2005/Atom"/>`, `<rss version="2.0"><channel><title>x</title></channel></rss>`, `<rss version="2.0"><channel><item><title>a</title></item></channel></rss>`} {
		if _, err := parseFeed([]byte(doc), "u"); err == nil {
			t.Errorf("accepted %s", doc)
		}
	}
}

func TestCreateInvalidatesFilterData(t *testing.T) {
	r := newRig(t)
	genres := func() []string {
		data, err := r.filters.Get(context.Background(), r.d, testLib, "podcast")
		testassert.NoError(t, err)
		return data.Genres
	}
	if slices.Contains(genres(), "Zymurgy") { // also fills the cache
		t.Fatal("genre present before the podcast exists")
	}
	body := `{"libraryId":"` + testLib + `","folderId":"` + testFolder + `","path":"` + r.root + `/Brew","media":{"tags":["fermenting"],"metadata":{"title":"Brew","genres":["Zymurgy"]}}}`
	testassert.RequireStatus(t, r.serve(t, "trial-root", "POST", "/api/podcasts", body), 200, "create")
	if !slices.Contains(genres(), "Zymurgy") {
		t.Error("the filter menu does not show the new podcast's genre")
	}
}

func TestDeleteEpisodeCommitsAtomicallyBeforePlaylistAnnouncement(t *testing.T) {
	r := newRig(t)
	itemState := func() (files int, size int64) {
		var row struct {
			Files db.JSON[[]db.LibraryFile] `db:"libraryFiles"`
			Size  int64                     `db:"size"`
		}
		testassert.NoError(t, r.d.Get(context.Background(), &row, `SELECT libraryFiles, COALESCE(size, 0) AS size FROM libraryItems WHERE id=?`, testItem))
		return len(row.Files.V), row.Size
	}
	initFiles, initSize := itemState()
	if initFiles != 4 {
		t.Fatalf("initial libraryFiles = %d, want 4", initFiles)
	}
	var announcedFiles int
	var announcedSize int64
	origAnnounce := r.h.announcePlaylists
	r.h.announcePlaylists = func(ctx context.Context, changes []item.PlaylistChange) {
		announcedFiles, announcedSize = itemState()
		origAnnounce(ctx, changes)
	}
	testassert.RequireStatus(t,
		r.serve(t, "trial-root", "DELETE", "/api/podcasts/"+testItem+"/episode/"+testEpisode, ""),
		200, "delete")
	if announcedFiles != 3 {
		t.Errorf("libraryFiles at playlist_updated announcement = %d, want 3", announcedFiles)
	}
	if announcedSize >= initSize {
		t.Errorf("size at playlist_updated announcement = %d, want < %d", announcedSize, initSize)
	}
	if afterFiles, _ := itemState(); afterFiles != 3 {
		t.Errorf("libraryFiles after delete = %d, want 3", afterFiles)
	}
	if got := r.waitEvent(t, "playlist_updated"); got != "69178ac8-f7e7-45aa-8b92-d3c0c0524971" {
		t.Errorf("playlist_updated payload = %v, want 69178ac8-f7e7-45aa-8b92-d3c0c0524971", got)
	}
}

func TestStalledEpisodeDownloadTimesOutAndQueueContinues(t *testing.T) {
	r, srv := newRig(t), newEpisodeServer(t)
	r.h.downloadTimeout = 200 * time.Millisecond
	srv.gate("/stalled.wav") // never released: per-episode timeout must unblock the queue
	r.download(t, srv, "Stalled", "/stalled.wav", "Next", "/next.wav")
	r.waitEvent(t, "episode_download_finished")
	r.idle(t)
	if got := srv.requests(); !strings.Contains(got, "/next.wav") {
		t.Fatalf("queued download did not run after stalled download timed out: requests=%s", got)
	}
	if n := r.count(t, `SELECT COUNT(*) FROM podcastEpisodes`); n != 4 {
		t.Errorf("episode rows = %d, want 4 (only Next added)", n)
	}
}

func TestHardDeleteRemovesStoredPath(t *testing.T) {
	r := newRig(t)
	outside := filepath.Join(t.TempDir(), "outside.mp3")
	testassert.NoError(t, os.WriteFile(outside, []byte("delete-me"), 0o600))
	inside := filepath.Join(r.root, "inside.mp3")
	testassert.NoError(t, os.WriteFile(inside, []byte("delete-me"), 0o600))

	setAudioPath := func(epID, path string) {
		var raw db.JSON[db.AudioFile]
		testassert.NoError(t, r.d.Get(context.Background(), &raw, `SELECT audioFile FROM podcastEpisodes WHERE id=?`, epID))
		raw.V.Metadata.Path = path
		encoded, err := json.Marshal(raw.V)
		testassert.NoError(t, err)
		r.sql(t, `UPDATE podcastEpisodes SET audioFile=? WHERE id=?`, string(encoded), epID)
	}

	// Like upstream, the stored path is removed wherever it points.
	setAudioPath(testEpisode, outside)
	testassert.RequireStatus(t,
		r.serve(t, "trial-root", "DELETE", "/api/podcasts/"+testItem+"/episode/"+testEpisode+"?hard=1", ""),
		200, "delete outside")
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatalf("file at stored path survived hard delete: %v", err)
	}

	// Second episode inside item dir must be removed on ?hard=1.
	var secondEp string
	testassert.NoError(t, r.d.Get(context.Background(), &secondEp, `SELECT id FROM podcastEpisodes WHERE podcastId=? LIMIT 1`, testPod))
	setAudioPath(secondEp, inside)
	testassert.RequireStatus(t,
		r.serve(t, "trial-root", "DELETE", "/api/podcasts/"+testItem+"/episode/"+secondEp+"?hard=1", ""),
		200, "delete inside")
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Fatalf("file inside item dir survived hard delete: %v", err)
	}
}

func TestScheduledRunUsesLatestEpisodePubDateOverLastCheck(t *testing.T) {
	r, srv := newRig(t), newEpisodeServer(t)
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.ReplaceAll(feedXML(feedItem("TopOfHour", "top-hour-1", "Mon, 07 Dec 2026 06:00:00 GMT", "/fresh.wav")), "EPIS", srv.URL)))
	}))
	defer feed.Close()
	// Simulate an hourly cron check that ran at 06:00:03 UTC before the 06:00:00
	// episode propagated to the RSS CDN: the next check must still pick it up
	// because the latest downloaded episode is older than 06:00:00.
	r.sql(t, `UPDATE podcasts SET feedURL=?,autoDownloadEpisodes=1,lastEpisodeCheck=? WHERE id=?`, feed.URL, "2026-12-07 06:00:03.000 +00:00", testPod)
	r.h.runScheduled(testItem)
	r.waitEvent(t, "episode_added")
	r.idle(t)
	if n := r.count(t, `SELECT COUNT(*) FROM podcastEpisodes WHERE title='TopOfHour'`); n != 1 {
		t.Fatalf("TopOfHour rows = %d, want 1", n)
	}

	// Without any dated episodes, runScheduled falls back to lastEpisodeCheck.
	r.sql(t, `DELETE FROM podcastEpisodes WHERE podcastId=?`, testPod)
	r.sql(t, `UPDATE podcasts SET lastEpisodeCheck=? WHERE id=?`, "2026-12-07 06:00:03.000 +00:00", testPod)
	r.h.runScheduled(testItem)
	r.idle(t)
	if n := r.count(t, `SELECT COUNT(*) FROM podcastEpisodes WHERE podcastId='`+testPod+`'`); n != 0 {
		t.Fatalf("episodes downloaded despite lastEpisodeCheck cutoff = %d, want 0", n)
	}
}

func TestFetchFeedHonorsConfiguredTimeout(t *testing.T) {
	r := newRig(t)
	r.h.feedTimeout = 40 * time.Millisecond
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		<-req.Context().Done()
	}))
	defer slow.Close()
	if _, err := r.h.fetchFeed(context.Background(), slow.URL); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("fetchFeed err = %v, want context.DeadlineExceeded", err)
	}
}

func TestTrimOldestDeletesMissingFileEpisode(t *testing.T) {
	r := newRig(t)
	r.sql(t, `UPDATE podcasts SET maxEpisodesToKeep=2 WHERE id=?`, testPod)

	// Find the oldest dated episode in the fixture and point its audioFile at a missing path.
	it, err := r.h.load(context.Background(), testItem)
	testassert.NoError(t, err)
	if len(it.Podcast.Episodes) != 3 {
		t.Fatalf("initial episodes = %d, want 3", len(it.Podcast.Episodes))
	}
	oldest := slices.MinFunc(it.Podcast.Episodes, func(a, b item.Episode) int {
		return a.PublishedAt.Compare(b.PublishedAt.Time)
	})
	var raw db.JSON[db.AudioFile]
	testassert.NoError(t, r.d.Get(context.Background(), &raw, `SELECT audioFile FROM podcastEpisodes WHERE id=?`, oldest.ID))
	raw.V.Metadata.Path = filepath.Join(r.root, "already-gone.mp3")
	encoded, err := json.Marshal(raw.V)
	testassert.NoError(t, err)
	r.sql(t, `UPDATE podcastEpisodes SET audioFile=? WHERE id=?`, string(encoded), oldest.ID)

	it, err = r.h.load(context.Background(), testItem)
	testassert.NoError(t, err)
	var watchCalls, unwatchCalls int
	r.h.SetWatchIgnore(func(dir string) func() {
		if dir != r.root {
			t.Errorf("watchIgnore dir = %q, want %q", dir, r.root)
		}
		watchCalls++
		return func() { unwatchCalls++ }
	})

	if err := r.h.trimOldest(context.Background(), it, "just-added"); err != nil {
		t.Fatalf("trimOldest err = %v", err)
	}
	if n := r.count(t, `SELECT COUNT(*) FROM podcastEpisodes WHERE id='`+oldest.ID+`'`); n != 0 {
		t.Errorf("oldest episode row survived ENOENT trim: count=%d", n)
	}
	if n := r.count(t, `SELECT COUNT(*) FROM podcastEpisodes`); n != 2 {
		t.Errorf("episode rows = %d, want 2", n)
	}
	if n := r.count(t, `SELECT numEpisodes FROM podcasts WHERE id='`+testPod+`'`); n != 2 {
		t.Errorf("numEpisodes = %d, want 2", n)
	}
	if watchCalls != 1 || unwatchCalls != 1 {
		t.Errorf("watchIgnore calls = %d, unwatch = %d, want 1/1", watchCalls, unwatchCalls)
	}
}

func TestRunScheduledSkipsOverlapAndIgnoresCloseCancel(t *testing.T) {
	t.Run("overlap", func(t *testing.T) {
		r := newRig(t)
		started := make(chan struct{})
		release := make(chan struct{})
		var mu sync.Mutex
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			hits++
			n := hits
			mu.Unlock()
			if n == 1 {
				close(started)
				<-release
			}
			_, _ = w.Write([]byte(feedXML(feedItem("Old", "old", "Mon, 02 Jan 2006 15:04:05 GMT", "/old.wav"))))
		}))
		defer srv.Close()
		r.sql(t, `UPDATE podcasts SET feedURL=?,autoDownloadEpisodes=1 WHERE id=?`, srv.URL, testPod)

		done := make(chan struct{})
		go func() {
			r.h.runScheduled(testItem)
			close(done)
		}()
		<-started
		// Concurrent check for the same item must be skipped while first is running.
		r.h.runScheduled(testItem)
		close(release)
		<-done

		mu.Lock()
		gotHits := hits
		mu.Unlock()
		if gotHits != 1 {
			t.Errorf("feed server hits = %d, want 1", gotHits)
		}
	})

	t.Run("close cancel", func(t *testing.T) {
		r := newRig(t)
		started := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			close(started)
			<-req.Context().Done()
		}))
		defer srv.Close()
		r.sql(t, `UPDATE podcasts SET feedURL=?,autoDownloadEpisodes=1 WHERE id=?`, srv.URL, testPod)

		done := make(chan struct{})
		go func() {
			r.h.runScheduled(testItem)
			close(done)
		}()
		<-started
		r.h.Close()
		<-done

		select {
		case n := <-r.notes:
			t.Fatalf("unexpected notification on Close cancel: %+v", n)
		default:
		}
		r.h.mu.Lock()
		failedCount := r.h.failed[testItem]
		r.h.mu.Unlock()
		if failedCount != 0 {
			t.Errorf("failed count = %d, want 0", failedCount)
		}
		if r.count(t, `SELECT autoDownloadEpisodes FROM podcasts WHERE id='`+testPod+`'`) != 1 {
			t.Errorf("autoDownloadEpisodes disabled by Close cancel")
		}
	})
}

func TestParseFeedPSCChaptersRequireDuration(t *testing.T) {
	mkFeed := func(durationTag string) []byte {
		return []byte(`<?xml version="1.0"?><rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:psc="http://podlove.org/simple-chapters"><channel><title>Cast</title><item><title>E1</title>` +
			durationTag +
			`<psc:chapters><psc:chapter start="00:00:00" title="Intro"/><psc:chapter start="00:05:00" title="Main"/></psc:chapters>` +
			`<enclosure url="https://e.test/1.mp3" type="audio/mpeg" length="12"/></item></channel></rss>`)
	}

	withoutDur, err := parseFeed(mkFeed(""), "https://e.test/feed")
	testassert.NoError(t, err)
	if got := withoutDur.Episodes[0]; got.DurationSeconds != nil || len(got.Chapters) != 0 {
		t.Errorf("without duration: durationSeconds=%v chapters=%+v, want nil and empty", got.DurationSeconds, got.Chapters)
	}

	withDur, err := parseFeed(mkFeed("<itunes:duration>00:10:00</itunes:duration>"), "https://e.test/feed")
	testassert.NoError(t, err)
	got := withDur.Episodes[0]
	want := []chapter{{ID: 0, Title: "Intro", Start: 0, End: 300}, {ID: 1, Title: "Main", Start: 300, End: 600}}
	if got.DurationSeconds == nil || *got.DurationSeconds != 600 || !reflect.DeepEqual(got.Chapters, want) {
		t.Errorf("with duration: durationSeconds=%v chapters=%+v, want 600 and %+v", got.DurationSeconds, got.Chapters, want)
	}
}

func TestSetWatchIgnoreWrapsEachEpisodeDownload(t *testing.T) {
	r, srv := newRig(t), newEpisodeServer(t)
	var mu sync.Mutex
	var active, ignores, unignores int
	var dirs []string
	var activeOnFinish []int

	r.h.SetWatchIgnore(func(dir string) func() {
		mu.Lock()
		active++
		ignores++
		dirs = append(dirs, dir)
		mu.Unlock()
		return func() {
			mu.Lock()
			active--
			unignores++
			mu.Unlock()
		}
	})
	origEmit := r.h.emit
	r.h.emit = func(audience, name string, payload any) {
		if name == "episode_download_finished" {
			mu.Lock()
			activeOnFinish = append(activeOnFinish, active)
			mu.Unlock()
		}
		origEmit(audience, name, payload)
	}

	r.download(t, srv, "A", "/a.wav", "B", "/b.wav")
	r.waitEvent(t, "episode_download_finished")
	r.waitEvent(t, "episode_download_finished")
	r.idle(t)

	mu.Lock()
	defer mu.Unlock()
	if ignores != 2 || unignores != 2 || active != 0 {
		t.Fatalf("ignores=%d unignores=%d active=%d, want 2/2/0", ignores, unignores, active)
	}
	if !reflect.DeepEqual(activeOnFinish, []int{0, 0}) {
		t.Errorf("active watch ignores at episode_download_finished = %v, want [0 0]", activeOnFinish)
	}
	if !reflect.DeepEqual(dirs, []string{r.root, r.root}) {
		t.Errorf("watchIgnore dirs = %v, want [%s %s]", dirs, r.root, r.root)
	}

	// Clearing with nil must be safe.
	r.h.SetWatchIgnore(nil)
	if unignore := r.h.ignoreWatch(r.root); unignore == nil {
		t.Fatal("ignoreWatch returned nil unignore func")
	} else {
		unignore()
	}
}

func TestRemoveEpisodeHardDeleteIgnoresWatchAndDeletesAfterTx(t *testing.T) {
	r := newRig(t)
	epFile := filepath.Join(r.root, "hard.mp3")
	testassert.NoError(t, os.WriteFile(epFile, []byte("audio-bytes"), 0o644))
	var af db.JSON[db.AudioFile]
	testassert.NoError(t, r.d.Get(context.Background(), &af, `SELECT audioFile FROM podcastEpisodes WHERE id=?`, testEpisode))
	af.V.Metadata.Path = epFile
	rawAF, _ := json.Marshal(af.V)
	r.sql(t, `UPDATE podcastEpisodes SET audioFile=? WHERE id=?`, string(rawAF), testEpisode)

	var active, calls int
	var deletedAfterDB bool
	r.h.SetWatchIgnore(func(dir string) func() {
		calls++
		active++
		var epCount int
		_ = r.d.Get(context.Background(), &epCount, `SELECT COUNT(*) FROM podcastEpisodes WHERE id=?`, testEpisode)
		deletedAfterDB = epCount == 0
		return func() { active-- }
	})

	testassert.RequireStatus(t,
		r.serve(t, "trial-root", "DELETE", "/api/podcasts/"+testItem+"/episode/"+testEpisode+"?hard=1", ""),
		http.StatusOK, "hard delete")
	if calls != 1 || active != 0 {
		t.Fatalf("watchIgnore calls=%d active=%d, want 1/0", calls, active)
	}
	if !deletedAfterDB {
		t.Fatal("file removal started before DB deletion committed")
	}
	if _, err := os.Stat(epFile); !os.IsNotExist(err) {
		t.Fatalf("episode file still exists after hard delete: %v", err)
	}
}

func TestDownloadOneReloadsFreshItemAfterQueueWait(t *testing.T) {
	r, srv := newRig(t), newEpisodeServer(t)
	g := srv.gate("/first.wav")
	r.download(t, srv, "First", "/first.wav", "Second", "/second.wav")
	srv.hit(t, "/first.wav")

	newDir := t.TempDir()
	r.sql(t, `UPDATE libraryItems SET path=? WHERE id=?`, newDir, testItem)
	close(g)

	r.waitEvent(t, "episode_download_finished")
	r.waitEvent(t, "episode_download_finished")
	r.idle(t)

	if _, err := os.Stat(filepath.Join(newDir, "Second.wav")); err != nil {
		t.Fatalf("second episode not downloaded into updated item path %s: %v", newDir, err)
	}
}

func TestCreateDuplicatePathAndClosedOPML(t *testing.T) {
	r := newRig(t)
	dir := filepath.Join(r.root, "DupPod")
	body := `{"libraryId":"` + testLib + `","folderId":"` + testFolder + `","path":"` + dir + `","media":{"metadata":{"title":"DupPod"}}}`

	testassert.RequireStatus(t, r.serve(t, "trial-root", "POST", "/api/podcasts", body), http.StatusOK, "first create")
	testassert.RequireStatus(t,
		r.serve(t, "trial-root", "POST", "/api/podcasts", body),
		http.StatusBadRequest, "duplicate create")
	if n := r.count(t, `SELECT COUNT(*) FROM libraryItems WHERE path='`+filepath.ToSlash(dir)+`'`); n != 1 {
		t.Fatalf("libraryItems count for %s = %d, want 1", dir, n)
	}

	// OPML create after Handler.Close must not emit task_started.
	r.h.Close()
	for len(r.events) > 0 {
		<-r.events
	}
	opmlBody := `{"feeds":["https://example.com/feed.xml"],"libraryId":"` + testLib + `","folderId":"` + testFolder + `"}`
	testassert.RequireStatus(t,
		r.serve(t, "trial-root", "POST", "/api/podcasts/opml/create", opmlBody),
		http.StatusOK, "opml create after Close")
	for len(r.events) > 0 {
		ev := <-r.events
		if ev.event == "task_started" {
			t.Fatalf("task_started emitted after Handler.Close: %+v", ev)
		}
	}
}

func TestRescheduleSerializationAndRemoveSchedule(t *testing.T) {
	r := newRig(t)
	r.sql(t, `UPDATE podcasts SET autoDownloadEpisodes=1, autoDownloadSchedule='*/15 * * * *' WHERE id=?`, testPod)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.h.Reschedule(context.Background(), testItem)
		}()
	}
	wg.Wait()

	r.h.mu.Lock()
	r.h.failed[testItem] = 1
	_, hasEntry := r.h.entries[testItem]
	r.h.mu.Unlock()
	if !hasEntry {
		t.Fatal("expected cron entry after Reschedule")
	}

	r.h.RemoveSchedule(testItem)
	r.h.mu.Lock()
	_, stillEntry := r.h.entries[testItem]
	_, stillFailed := r.h.failed[testItem]
	r.h.mu.Unlock()
	if stillEntry || stillFailed {
		t.Fatalf("RemoveSchedule leaked state: entry=%v failed=%v", stillEntry, stillFailed)
	}

	r.h.Reschedule(context.Background(), testItem)
	r.h.mu.Lock()
	r.h.failed[testItem] = 2
	r.h.mu.Unlock()
	r.h.RemoveLibrarySchedules([]string{testItem})
	r.h.mu.Lock()
	_, stillEntry = r.h.entries[testItem]
	_, stillFailed = r.h.failed[testItem]
	r.h.mu.Unlock()
	if stillEntry || stillFailed {
		t.Fatalf("RemoveLibrarySchedules leaked state: entry=%v failed=%v", stillEntry, stillFailed)
	}
}

func TestQuickMatchEpisodesTransactional(t *testing.T) {
	r := newRig(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = w.Write([]byte(feedXML(
			feedItem("Match One", "g1", "Mon, 01 Jan 2024 00:00:00 GMT", "/m1.wav"),
			feedItem("Match Two", "g2", "Tue, 02 Jan 2024 00:00:00 GMT", "/m2.wav"),
		)))
	}))
	defer srv.Close()

	r.sql(t, `UPDATE podcasts SET feedURL=? WHERE id=?`, srv.URL, testPod)
	const now = "2020-01-01 00:00:00.000 +00:00"
	for _, ep := range []struct{ id, title string }{{"ep-qm-1", "Match One"}, {"ep-qm-2", "Match Two"}} {
		r.sql(t, `INSERT INTO podcastEpisodes(id,podcastId,title,audioFile,chapters,extraData,createdAt,updatedAt) VALUES(?,?,?,'{}','[]','{}',?,?)`, ep.id, testPod, ep.title, now, now)
	}

	n, err := r.h.QuickMatchEpisodes(context.Background(), testItem, false)
	if err != nil || n != 2 {
		t.Fatalf("QuickMatchEpisodes = (%d, %v), want (2, nil)", n, err)
	}
	var matched int
	testassert.NoError(t, r.d.Get(context.Background(), &matched, `SELECT COUNT(*) FROM podcastEpisodes WHERE id IN ('ep-qm-1','ep-qm-2') AND enclosureURL IS NOT NULL`))
	if matched != 2 {
		t.Fatalf("matched episodes in DB = %d, want 2", matched)
	}
}

func TestRegisterPostCommitWarningKeepsAudioFile(t *testing.T) {
	r := newRig(t)
	it, err := r.h.load(context.Background(), testItem)
	testassert.NoError(t, err)
	p := filepath.Join(r.root, "committed.wav")
	testassert.NoError(t, os.WriteFile(p, testToneWAV(0.1), 0o644))
	now := time.Now().UnixMilli()
	d := &download{
		id: "dl-1", itemID: testItem, libraryID: it.LibraryID, auto: true,
		episode: feedEpisode{Title: "Committed", PublishedAt: &now, Enclosure: enclosure{URL: "http://127.0.0.1/committed.wav", Type: "audio/wav"}},
	}
	// Make MaxEpisodesToKeep = 1 and an older episode with invalid path or missing libraryItem won't fail tx;
	// verify normal auto register commits and keeps the audio file on disk.
	if err := r.h.register(d, it, p); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("committed audio file missing: %v", err)
	}
}

// The reused DP rows give the same similarity as fresh ones, whatever ran before.
func TestSubstringSimilarityReusesRows(t *testing.T) {
	var rows [2][]int
	long := normalizeSearch("a very long episode title about something")
	needle := normalizeSearch("episode title")
	substringSimilarity(needle, long, &rows)
	for _, tc := range []struct {
		hay  string
		want float64
	}{{"episode title", 1}, {"ep", 1 - 11.0/13}, {"", 0}, {"xx episode titl", 1 - 1.0/13}} {
		var fresh [2][]int
		got := substringSimilarity(needle, normalizeSearch(tc.hay), &rows)
		if want := substringSimilarity(needle, normalizeSearch(tc.hay), &fresh); got != want {
			t.Errorf("%q: reused %v, fresh %v", tc.hay, got, want)
		}
		if got < tc.want-1e-9 || got > tc.want+1e-9 {
			t.Errorf("%q: %v, want %v", tc.hay, got, tc.want)
		}
	}
}

func TestTagEpisodeFileReadsSeekableInput(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	wav := filepath.Join(dir, "in.wav")
	if err := os.WriteFile(wav, testToneWAV(1), 0o600); err != nil {
		t.Fatal(err)
	}
	// ffmpeg writes the moov atom at the end of an MP4, which it cannot read from a pipe.
	raw := filepath.Join(dir, "raw.m4a")
	if out, err := exec.CommandContext(context.Background(), "ffmpeg", "-y", "-i", wav, "-c:a", "aac", raw).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
	target := filepath.Join(dir, "tagged.m4a")
	it := &item.Item{Podcast: &item.Podcast{}}
	d := &download{episode: feedEpisode{Title: "Trailing moov"}}
	if err := tagEpisodeFile(context.Background(), dir, raw, target, it, d); err != nil {
		t.Fatalf("tagEpisodeFile: %v", err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o644 {
		t.Errorf("tagged mode = %o, want 644", mode)
	}
}

func TestDeleteEpisodeIgnoresEmptyIno(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	var files db.JSON[[]db.LibraryFile]
	if err := r.d.Get(ctx, &files, `SELECT libraryFiles FROM libraryItems WHERE id=?`, testItem); err != nil {
		t.Fatal(err)
	}
	files.V[0].Ino, files.V[1].Ino = "", ""
	encoded, err := json.Marshal(files.V)
	if err != nil {
		t.Fatal(err)
	}
	r.sql(t, `UPDATE libraryItems SET libraryFiles=? WHERE id=?`, string(encoded), testItem)
	it, err := r.h.load(ctx, testItem)
	if err != nil {
		t.Fatal(err)
	}
	ep, ok := episodeOf(it, testEpisode)
	if !ok {
		t.Fatal("test episode not loaded")
	}
	ep.AudioFile.V.Ino = files.V[2].Ino
	if err := r.h.deleteEpisodes(ctx, []episodeGroup{{it, []item.Episode{ep}}}); err != nil {
		t.Fatal(err)
	}
	if err := r.d.Get(ctx, &files, `SELECT libraryFiles FROM libraryItems WHERE id=?`, testItem); err != nil {
		t.Fatal(err)
	}
	if len(files.V) != 3 {
		t.Errorf("libraryFiles after delete = %d, want 3", len(files.V))
	}
	// An empty ino must not drop the entries that have no inode.
	ep.AudioFile.V.Ino = ""
	if err := r.h.deleteEpisodes(ctx, []episodeGroup{{it, []item.Episode{ep}}}); err != nil {
		t.Fatal(err)
	}
	if err := r.d.Get(ctx, &files, `SELECT libraryFiles FROM libraryItems WHERE id=?`, testItem); err != nil {
		t.Fatal(err)
	}
	if len(files.V) != 3 {
		t.Errorf("libraryFiles after empty-ino delete = %d, want 3", len(files.V))
	}
}

func TestTrimOldestRefusesPathsOutsideItemDir(t *testing.T) {
	r := newRig(t)
	outside := filepath.Join(t.TempDir(), "outside.mp3")
	if err := os.WriteFile(outside, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.sql(t, `UPDATE podcasts SET maxEpisodesToKeep=2 WHERE id=?`, testPod)
	r.sql(t, `UPDATE podcastEpisodes SET audioFile=json_set(audioFile,'$.metadata.path',?)`, outside)
	it, err := r.h.load(context.Background(), testItem)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.h.trimOldest(context.Background(), it, "just-added"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("file outside item dir was removed: %v", err)
	}
}

func TestHardDeleteIgnoresWatcher(t *testing.T) {
	r := newRig(t)
	inside := filepath.Join(r.root, "inside.mp3")
	if err := os.WriteFile(inside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.sql(t, `UPDATE podcastEpisodes SET audioFile=json_set(audioFile,'$.metadata.path',?) WHERE id=?`, inside, testEpisode)
	var ignored, released int
	r.h.SetWatchIgnore(func(string) func() {
		ignored++
		return func() { released++ }
	})
	if w := r.serve(t, "trial-root", "DELETE", "/api/podcasts/"+testItem+"/episode/"+testEpisode+"?hard=1", ""); w.Code != 200 {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	if ignored != 1 || released != 1 {
		t.Errorf("watchIgnore calls = %d, release = %d, want 1/1", ignored, released)
	}
}

func TestImportOPMLStopsAfterShutdown(t *testing.T) {
	r := newRig(t)
	r.h.Close()
	r.h.importOPML(opmlCreateRequest{Feeds: []string{"http://127.0.0.1:1/a", "http://127.0.0.1:1/b"}, LibraryID: testLib, FolderID: testFolder}, r.root, events.NewTask("t", "opml-import", struct{}{}))
	for {
		select {
		case n := <-r.notes:
			t.Fatalf("unexpected failure note after shutdown: %s", n.event)
		case e := <-r.events:
			if e.event == "task_started" {
				t.Fatalf("unexpected task started after shutdown")
			}
		default:
			return
		}
	}
}

func TestCreatePodcastNotNullNumEpisodes(t *testing.T) {
	r := newRig(t)
	// Simulate a migrated pre-2.38 database where podcasts.numEpisodes is NOT NULL DEFAULT 0.
	_, err := r.d.Exec(context.Background(), `CREATE TRIGGER enforce_podcasts_num_episodes_not_null
		BEFORE INSERT ON podcasts WHEN NEW.numEpisodes IS NULL
		BEGIN SELECT RAISE(ABORT, 'NOT NULL constraint failed: podcasts.numEpisodes'); END`)
	testassert.NoError(t, err)

	body := `{"libraryId":"` + testLib + `","folderId":"` + testFolder + `","path":"` + r.root + `/Migrated Show","media":{"metadata":{"title":"Migrated Show"}}}`
	w := r.serve(t, "trial-root", "POST", "/api/podcasts", body)
	testassert.RequireStatus(t, w, 200, "create on migrated schema")

	var n int64
	testassert.NoError(t, r.d.Get(context.Background(), &n, `SELECT numEpisodes FROM podcasts WHERE title='Migrated Show'`))
	if n != 0 {
		t.Fatalf("numEpisodes = %d, want 0", n)
	}
}

func TestCreatePodcastDownloadsCover(t *testing.T) {
	tinyPNG := []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xde,
		0x00, 0x00, 0x00, 0x0c, 'I', 'D', 'A', 'T',
		0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0x00, 0x00, 0x03, 0x01, 0x01, 0x00,
		0x18, 0xdd, 0x8d, 0xb0,
		0x00, 0x00, 0x00, 0x00, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cover.png" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(tinyPNG)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	r := newRig(t)
	r.h.client = srv.Client()

	var ignored, released int
	r.h.SetWatchIgnore(func(string) func() {
		ignored++
		return func() { released++ }
	})

	dir := filepath.ToSlash(filepath.Join(r.root, "Cover Show"))
	body := `{"libraryId":"` + testLib + `","folderId":"` + testFolder + `","path":"` + dir + `","media":{"metadata":{"title":"Cover Show","imageUrl":"` + srv.URL + `/cover.png"}}}`
	w := r.serve(t, "trial-root", "POST", "/api/podcasts", body)
	testassert.RequireStatus(t, w, 200, "create with cover")

	wantCover := filepath.ToSlash(filepath.Join(r.root, "Cover Show", "cover.png"))
	if _, err := os.Stat(wantCover); err != nil {
		t.Fatalf("downloaded cover missing at %s: %v", wantCover, err)
	}
	if ignored != 1 || released != 1 {
		t.Errorf("watchIgnore calls = %d, release = %d, want 1/1", ignored, released)
	}

	var storedPod db.Podcast
	testassert.NoError(t, r.d.Get(context.Background(), &storedPod, `SELECT * FROM podcasts WHERE title='Cover Show'`))
	if db.Val(storedPod.CoverPath) != wantCover {
		t.Errorf("podcasts.coverPath = %q, want %q", db.Val(storedPod.CoverPath), wantCover)
	}

	var storedItem db.LibraryItem
	testassert.NoError(t, r.d.Get(context.Background(), &storedItem, `SELECT * FROM libraryItems WHERE title='Cover Show'`))
	if len(storedItem.LibraryFiles.V) != 1 {
		t.Fatalf("libraryFiles count = %d, want 1", len(storedItem.LibraryFiles.V))
	}
	lf := storedItem.LibraryFiles.V[0]
	if lf.FileType != "image" || lf.Metadata.Filename != "cover.png" || lf.Metadata.Ext != "png" || lf.Metadata.Path != wantCover {
		t.Errorf("libraryFiles[0] = %+v, want image cover.png at %s", lf, wantCover)
	}

	var resp struct {
		NumFiles     int              `json:"numFiles"`
		LibraryFiles []db.LibraryFile `json:"libraryFiles"`
		Media        struct {
			CoverPath *string `json:"coverPath"`
		} `json:"media"`
	}
	testassert.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	if resp.NumFiles != 1 || len(resp.LibraryFiles) != 1 || db.Val(resp.Media.CoverPath) != wantCover {
		t.Errorf("response numFiles=%d len(libraryFiles)=%d coverPath=%q", resp.NumFiles, len(resp.LibraryFiles), db.Val(resp.Media.CoverPath))
	}
	addedEv, _ := json.Marshal(r.waitEvent(t, "item_added"))
	if !strings.Contains(string(addedEv), wantCover) {
		t.Errorf("item_added event missing coverPath %q: %s", wantCover, addedEv)
	}

	// Cover download failure must not fail podcast creation.
	failDir := filepath.ToSlash(filepath.Join(r.root, "Missing Cover Show"))
	failBody := `{"libraryId":"` + testLib + `","folderId":"` + testFolder + `","path":"` + failDir + `","media":{"metadata":{"title":"Missing Cover Show","imageUrl":"` + srv.URL + `/missing.png"}}}`
	w2 := r.serve(t, "trial-root", "POST", "/api/podcasts", failBody)
	testassert.RequireStatus(t, w2, 200, "create with failing cover")
	var missingPod db.Podcast
	testassert.NoError(t, r.d.Get(context.Background(), &missingPod, `SELECT * FROM podcasts WHERE title='Missing Cover Show'`))
	if missingPod.CoverPath != nil {
		t.Errorf("expected nil coverPath on failed cover download, got %q", *missingPod.CoverPath)
	}
}
