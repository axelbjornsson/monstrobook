package playback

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
	"monstrobook/internal/ids"
	"monstrobook/internal/media"
	"monstrobook/internal/settings"
	"monstrobook/internal/testassert"
)

// Fixture ids (the upstream-created install of internal/contracttest).
const (
	rootID     = "c2eedd44-2b7f-44cf-a18f-2687b798c386"
	listenerID = "f6af59cf-3988-45fe-b0ad-81420a953f9d"
	finisherID = "7c538a8f-9711-47bd-89e4-8d0139473dcf"
	novelItem  = "91bb63f7-97c9-4230-8fd0-1dfd994977ea" // 45 s, one .m4b
	novelBook  = "85ab0f32-b17f-4c9a-883e-a61e260f1e46"
	sagaItem   = "b3c61dfc-dd4b-47ee-8998-0340c1228f52" // 60.186123 s, one .mp3, listener progress at 27.5
	sagaBook   = "5e33de11-3e94-4c51-87d8-d06d2928ac38"
	podcast    = "eeb6224f-1316-40c8-b8bf-00804cc90436"
	episode1   = "c2b5b947-590f-4fe7-a9cd-ef18855a1ddb"
	episode2   = "68794f9c-22d7-4591-baa0-8e0efd559a7e"
)

type emitted struct{ Audience, Event string }

type env struct {
	*Handler
	d       *db.DB
	streams string
	media   string
	mu      sync.Mutex
	sent    []emitted
	payload map[string]any // the last payload per event name
}

func (e *env) record(audience, event string, payload any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sent = append(e.sent, emitted{audience, event})
	if e.payload == nil {
		e.payload = map[string]any{}
	}
	e.payload[event] = payload
}

func (e *env) events(name string) (n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, s := range e.sent {
		if s.Event == name {
			n++
		}
	}
	return n
}

func (e *env) lastEvent() emitted {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sent[len(e.sent)-1]
}

// newEnv is a Handler over a copy of the fixture whose audio files are one real
// file, with a fake ffmpeg that only sleeps.
func newEnv(t *testing.T) *env {
	t.Helper()
	d := dbtest.Fixture(t)
	media := filepath.Join(t.TempDir(), "a.bin")
	testassert.NoError(t, os.WriteFile(media, make([]byte, 4096), 0600))
	ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
	testassert.NoError(t, os.WriteFile(ffmpeg, []byte("#!/bin/sh\nexec sleep 30\n"), 0700))
	t.Setenv("FFMPEG_PATH", ffmpeg)
	ctx := context.Background()
	var books []db.Book
	testassert.NoError(t, d.Select(ctx, &books, `SELECT * FROM books`))
	for _, b := range books {
		for i := range b.AudioFiles.V {
			b.AudioFiles.V[i].Metadata.Path = media
		}
		testassert.NoError(t, d.Update(ctx, "books", &b, "audioFiles"))
	}
	var episodes []db.PodcastEpisode
	testassert.NoError(t, d.Select(ctx, &episodes, `SELECT * FROM podcastEpisodes`))
	for _, e := range episodes {
		e.AudioFile.V.Metadata.Path = media
		testassert.NoError(t, d.Update(ctx, "podcastEpisodes", &e, "audioFile"))
	}
	store, err := settings.NewStore(ctx, d, func(string) string { return "" }, t.TempDir())
	testassert.NoError(t, err)
	e := &env{d: d, media: media}
	cfg := config.Config{MetadataPath: t.TempDir()}
	e.streams = cfg.Dirs().Streams
	e.Handler = New(d, store, cfg, e.record)
	t.Cleanup(e.Close)
	return e
}

func (e *env) serve(t *testing.T, userID, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	ctx := context.Background()
	if userID != "" {
		var row db.User
		testassert.NoError(t, e.d.Get(ctx, &row, `SELECT * FROM users WHERE id = ?`, userID))
		ctx = auth.WithUser(ctx, auth.NewPrincipal(row))
	}
	mux := http.NewServeMux()
	e.Routes(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx))
	return w
}

func (e *env) expect(t *testing.T, want int, userID, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := e.serve(t, userID, method, path, body)
	testassert.RequireStatus(t, w, want, "%s %s", method, path)
	return w
}

func decode(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	return out
}

// startDirect starts a direct-play session for the listener and returns its id.
func (e *env) startDirect(t *testing.T, item string) string {
	t.Helper()
	w := e.expect(t, 200, listenerID, "POST", "/api/items/"+item+"/play", `{"forceDirectPlay":true,"mediaPlayer":"test"}`)
	id, _ := decode(t, w)["id"].(string)
	if id == "" {
		t.Fatalf("no session id: %s", w.Body.String())
	}
	return id
}

func (e *env) openIDs(t *testing.T) []string {
	t.Helper()
	var body struct {
		Sessions []struct {
			ID   string `json:"id"`
			User struct {
				Username string `json:"username"`
			} `json:"user"`
		} `json:"sessions"`
	}
	testassert.NoError(t, json.Unmarshal(e.expect(t, 200, rootID, "GET", "/api/sessions/open", "").Body.Bytes(), &body))
	ids := []string{}
	for _, s := range body.Sessions {
		ids = append(ids, s.ID)
	}
	return ids
}

// row reads one value of the single-row query.
func (e *env) row(t *testing.T, dest any, query string, args ...any) {
	t.Helper()
	if err := e.d.Get(context.Background(), dest, query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func (e *env) count(t *testing.T, query string, args ...any) (n int) {
	t.Helper()
	e.row(t, &n, query, args...)
	return n
}

func TestTranscodeAudioCodec(t *testing.T) {
	file := func(codec, mime string) db.AudioFile { return db.AudioFile{Codec: &codec, MimeType: mime} }
	for name, tc := range map[string]struct {
		files []db.AudioFile
		want  string
	}{
		"aac in mp4 copies":   {[]db.AudioFile{file("aac", "audio/mp4")}, "copy"},
		"flac":                {[]db.AudioFile{file("flac", "audio/flac")}, "aac"},
		"opus":                {[]db.AudioFile{file("opus", "audio/ogg")}, "aac"},
		"ac3":                 {[]db.AudioFile{file("ac3", "audio/ac3")}, "aac"},
		"first track decides": {[]db.AudioFile{file("aac", "audio/mp4"), file("flac", "audio/flac")}, "copy"},
		"no files":            {nil, "copy"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := transcodeAudioCodec(tc.files); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDirectPlayRangeOwnershipAndProgress(t *testing.T) {
	e := newEnv(t)
	w := e.expect(t, 200, listenerID, "POST", "/api/items/"+sagaItem+"/play", `{"mediaPlayer":"test","forceDirectPlay":true,"deviceInfo":{"deviceId":"device-one","clientName":"test"}}`)
	session := decode(t, w)
	id, _ := session["id"].(string)
	if session["playMethod"] != float64(0) || session["startTime"] != 27.5 || session["bookId"] != sagaBook || session["episodeId"] != nil || session["libraryItem"] == nil {
		t.Fatalf("session = %v, want direct play resuming at 27.5 of the book", session)
	}
	if got := e.lastEvent(); got != (emitted{"@admins", "user_stream_update"}) {
		t.Fatalf("event = %+v", got)
	}
	var announced struct {
		Session map[string]any `json:"session"`
	}
	raw, _ := json.Marshal(e.payload["user_stream_update"])
	_ = json.Unmarshal(raw, &announced)
	if item, present := announced.Session["libraryItem"]; !present || item != nil {
		t.Fatalf("the admin event carries libraryItem %v (present %v), want an explicit null", item, present)
	}

	r := httptest.NewRequest("GET", "/public/session/"+id+"/track/1", nil)
	r.Header.Set("Range", "bytes=100-199")
	ranged := httptest.NewRecorder()
	mux := http.NewServeMux()
	e.Routes(mux)
	mux.ServeHTTP(ranged, r)
	if ranged.Code != http.StatusPartialContent || ranged.Body.Len() != 100 || !strings.HasPrefix(ranged.Header().Get("Content-Range"), "bytes 100-199/") {
		t.Fatalf("range = %d %q len %d", ranged.Code, ranged.Header().Get("Content-Range"), ranged.Body.Len())
	}

	e.expect(t, 403, finisherID, "GET", "/api/session/"+id, "")
	e.expect(t, 200, rootID, "GET", "/api/session/"+id, "")
	e.expect(t, 200, listenerID, "POST", "/api/session/"+id+"/sync", `{"currentTime":50,"timeListened":5,"duration":100}`)
	if got := e.lastEvent(); got != (emitted{listenerID, "user_item_progress_updated"}) {
		t.Fatalf("event = %+v", got)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM playbackSessions WHERE id = ? AND timeListening = 5`, id); n != 1 {
		t.Fatalf("session not stored: %d", n)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM mediaProgresses WHERE userId = ? AND mediaItemId = ? AND currentTime = 50 AND duration = 100`, listenerID, sagaBook); n != 1 {
		t.Fatalf("progress not stored: %d", n)
	}
	e.expect(t, 200, listenerID, "POST", "/api/session/"+id+"/close", `{}`)
	if got := e.lastEvent(); got != (emitted{listenerID, "user_session_closed"}) {
		t.Fatalf("event = %+v", got)
	}
	if n := e.events("user_stream_update"); n != 2 {
		t.Fatalf("user_stream_update sent %d times, want 2 (start + close)", n)
	}
	raw, _ = json.Marshal(e.payload["user_stream_update"])
	_ = json.Unmarshal(raw, &announced)
	if announced.Session == nil || announced.Session["id"] != id {
		t.Fatalf("close user_stream_update session = %v, want %s (emitted before remove)", announced.Session, id)
	}
	e.expect(t, 404, "", "GET", "/public/session/"+id+"/track/1", "")
}

func TestStoredSessionOmitsAdminAndLiveFields(t *testing.T) {
	e := newEnv(t)
	var rows []db.PlaybackSession
	testassert.NoError(t, e.d.Select(context.Background(), &rows, `SELECT * FROM playbackSessions ORDER BY updatedAt DESC`))
	sessions, err := e.SessionsOf(context.Background(), rows)
	testassert.NoError(t, err)
	if len(sessions) == 0 {
		t.Fatal("expected fixture playback sessions")
	}
	raw, err := json.Marshal(sessions[0])
	testassert.NoError(t, err)
	var got map[string]any
	testassert.NoError(t, json.Unmarshal(raw, &got))
	for _, forbidden := range []string{"audioTracks", "coverAspectRatio", "lastSave", "mediaItemShareId", "shareSessionId", "stream", "user", "libraryItem"} {
		if _, present := got[forbidden]; present {
			t.Errorf("stored HistorySession unexpectedly includes %q", forbidden)
		}
	}
	if _, ok := got["deviceInfo"]; !ok {
		t.Errorf("stored HistorySession lacks deviceInfo")
	}
}

func TestDeviceDescriptionAndPodcastLocalSessionNulls(t *testing.T) {
	cases := map[string]struct {
		info deviceInfo
		want string
	}{
		"unset":          {deviceInfo{}, "null null / null"},
		"partial ua":     {deviceInfo{OSName: "Linux", BrowserName: "Chrome"}, "Linux null / Chrome"},
		"mobile ios":     {deviceInfo{Model: "iPhone", ClientVersion: "1.0"}, "iPhone / v1.0"},
		"mobile android": {deviceInfo{Model: "Pixel 8", SDKVersion: "34", ClientVersion: "0.9"}, "Pixel 8 SDK 34 / v0.9"},
	}
	for name, tc := range cases {
		if got := tc.info.description(); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}

	e := newEnv(t)
	id := e.startDirect(t, novelItem)
	e.expect(t, 200, listenerID, "POST", "/api/session/"+id+"/sync", `{"currentTime":5,"timeListened":2}`)
	raw, _ := json.Marshal(e.payload["user_item_progress_updated"])
	var ev struct {
		DeviceDescription string `json:"deviceDescription"`
	}
	testassert.NoError(t, json.Unmarshal(raw, &ev))
	if ev.DeviceDescription != "null null / null" {
		t.Fatalf("deviceDescription = %q, want %q", ev.DeviceDescription, "null null / null")
	}

	// Admin closing another user's session emits user_stream_update for the session owner.
	e.expect(t, 200, rootID, "POST", "/api/session/"+id+"/close", `{}`)
	raw, _ = json.Marshal(e.payload["user_stream_update"])
	var closeAnnounce map[string]any
	testassert.NoError(t, json.Unmarshal(raw, &closeAnnounce))
	if closeAnnounce["id"] != listenerID {
		t.Fatalf("admin closing listener session emitted user id = %v, want %s", closeAnnounce["id"], listenerID)
	}
	if sess, _ := closeAnnounce["session"].(map[string]any); sess == nil || sess["id"] != id {
		t.Fatalf("admin closing listener session emitted session = %v, want %s", closeAnnounce["session"], id)
	}

	// Local podcast episode session without displayTitle/displayAuthor uses libraryItem.title and NULL displayAuthor.
	podSessID := "55555555-5555-4555-8555-555555555555"
	batchBody := fmt.Sprintf(`{"deviceInfo":{"clientName":"OracleOffline","clientVersion":"1.0","deviceId":"pod-dev"},"sessions":[{"id":%q,"libraryItemId":%q,"episodeId":%q,"mediaType":"podcast","playMethod":0,"mediaPlayer":"exo-player","timeListening":15,"startTime":10,"currentTime":25,"duration":180,"startedAt":1800000200000,"updatedAt":1800000215000}]}`,
		podSessID, podcast, episode1)
	e.expect(t, 200, listenerID, "POST", "/api/session/local-all", batchBody)
	var stored struct {
		Title      *string `db:"displayTitle"`
		AuthorType string  `db:"authorType"`
	}
	e.row(t, &stored, `SELECT displayTitle, typeof(displayAuthor) AS authorType FROM playbackSessions WHERE id = ?`, podSessID)
	if db.Val(stored.Title) != "Fixture Cast" {
		t.Errorf("podcast local displayTitle = %q, want %q", db.Val(stored.Title), "Fixture Cast")
	}
	if stored.AuthorType != "null" {
		t.Errorf("podcast local displayAuthor typeof = %q, want %q", stored.AuthorType, "null")
	}
}

func TestPlayRefusals(t *testing.T) {
	e := newEnv(t)
	body := `{"forceDirectPlay":true}`
	e.expect(t, 404, listenerID, "POST", "/api/items/nope/play", body)
	e.expect(t, 404, listenerID, "POST", "/api/items/bf4f5bac-080b-465e-adf0-1a3ea5018ac6/play", body) // no audio files
	e.expect(t, 404, listenerID, "POST", "/api/items/"+podcast+"/play", body)                          // podcast without an episode
	e.expect(t, 404, listenerID, "POST", "/api/items/"+podcast+"/play/nope", body)
	e.expect(t, 404, listenerID, "POST", "/api/items/"+sagaItem+"/play/"+episode1, body)
	e.expect(t, 400, listenerID, "POST", "/api/items/"+sagaItem+"/play", `{"forceDirectPlay":"yes"}`)
	if _, err := e.d.Exec(context.Background(), `UPDATE users SET permissions = json_set(permissions, '$.accessAllLibraries', json('false')) WHERE id = ?`, finisherID); err != nil {
		t.Fatal(err)
	}
	e.expect(t, 403, finisherID, "POST", "/api/items/"+sagaItem+"/play", body)
	if got := e.openIDs(t); len(got) != 0 {
		t.Fatalf("a refused play left open sessions %v", got)
	}
}

func TestSessionOpenSyncCloseLifecycle(t *testing.T) {
	e := newEnv(t)
	id := e.startDirect(t, novelItem)
	if got := e.openIDs(t); len(got) != 1 || got[0] != id {
		t.Fatalf("open = %v", got)
	}
	e.expect(t, 403, finisherID, "POST", "/api/session/"+id+"/sync", `{"currentTime":1,"timeListened":1}`)
	e.expect(t, 404, listenerID, "GET", "/api/sessions/open", "")
	for _, body := range []string{`{"currentTime":-1,"timeListened":1}`, `{"currentTime":1}`, `{"timeListened":1}`, `{"currentTime":1,"timeListened":-2}`} {
		e.expect(t, 400, listenerID, "POST", "/api/session/"+id+"/sync", body)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM playbackSessions WHERE id = ?`, id); n != 0 {
		t.Fatal("a rejected sync stored the session")
	}
	e.expect(t, 200, listenerID, "POST", "/api/session/"+id+"/sync", `{"currentTime":1.5,"timeListened":2,"duration":45}`)
	e.expect(t, 200, listenerID, "POST", "/api/session/"+id+"/sync", `{"currentTime":2,"timeListened":3,"duration":45}`)
	e.expect(t, 200, listenerID, "POST", "/api/session/"+id+"/close", `{"currentTime":2.5,"timeListened":1}`)
	var stored struct {
		TimeListening float64 `db:"timeListening"`
		CurrentTime   float64 `db:"currentTime"`
	}
	e.row(t, &stored, `SELECT timeListening, currentTime FROM playbackSessions WHERE id = ?`, id)
	if stored.TimeListening != 6 || stored.CurrentTime != 2.5 {
		t.Fatalf("stored %+v, want 6 and 2.5", stored)
	}
	if got := e.openIDs(t); len(got) != 0 {
		t.Fatalf("open after close = %v", got)
	}
	for _, step := range [][2]string{{"GET", "/api/session/" + id}, {"POST", "/api/session/" + id + "/sync"}, {"POST", "/api/session/" + id + "/close"}} {
		e.expect(t, 404, listenerID, step[0], step[1], `{"currentTime":1,"timeListened":1}`)
	}
	if n := e.events("user_session_closed"); n != 1 {
		t.Fatalf("user_session_closed sent %d times", n)
	}
}

func TestCloseWithoutSyncDataSavesOnlyListenedSessions(t *testing.T) {
	e := newEnv(t)
	silent := e.startDirect(t, novelItem)
	e.expect(t, 200, listenerID, "POST", "/api/session/"+silent+"/close", ``)
	listened := e.startDirect(t, novelItem)
	e.expect(t, 200, listenerID, "POST", "/api/session/"+listened+"/sync", `{"currentTime":1,"timeListened":2}`)
	e.expect(t, 200, listenerID, "POST", "/api/session/"+listened+"/close", ``)
	if e.count(t, `SELECT COUNT(*) FROM playbackSessions WHERE id = ?`, silent) != 0 || e.count(t, `SELECT COUNT(*) FROM playbackSessions WHERE id = ? AND timeListening = 2`, listened) != 1 {
		t.Fatal("only the listened session should be stored")
	}
}

func TestHandlerCloseForgetsOpenSessions(t *testing.T) {
	e := newEnv(t)
	a, b := e.startDirect(t, novelItem), e.startDirect(t, sagaItem)
	e.Close()
	if got := e.openIDs(t); len(got) != 0 {
		t.Fatalf("open after Close = %v", got)
	}
	for _, id := range []string{a, b} {
		e.expect(t, 404, listenerID, "POST", "/api/session/"+id+"/sync", `{"currentTime":1,"timeListened":1}`)
	}
}

func TestOpenSessionsAndSessionOf(t *testing.T) {
	e := newEnv(t)
	id := e.startDirect(t, novelItem)
	listing, ok := e.OpenSessions().([]Session)
	if !ok || len(listing) != 1 || listing[0].ID != id || listing[0].User == nil || listing[0].User.Username != "trial-listener" || listing[0].LibraryItem != nil {
		t.Fatalf("OpenSessions = %+v", e.OpenSessions())
	}
	if e.SessionOf(listenerID) == nil || e.SessionOf(rootID) != nil {
		t.Fatalf("SessionOf = %v / %v, want the listener's session and an untyped nil", e.SessionOf(listenerID), e.SessionOf(rootID))
	}
}

func TestConcurrentSyncsAreSafe(t *testing.T) {
	e := newEnv(t)
	id := e.startDirect(t, novelItem)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.serve(t, listenerID, "POST", "/api/session/"+id+"/sync", fmt.Sprintf(`{"currentTime":%d,"timeListened":1}`, i+1))
			e.serve(t, rootID, "GET", "/api/sessions/open", "")
		}()
	}
	wg.Wait()
	s, _ := e.get(id)
	if s.TimeListening != 8 {
		t.Fatalf("timeListening = %v, want the 8 syncs added", s.TimeListening)
	}
}

func TestEpisodeSessionWritesEpisodeProgress(t *testing.T) {
	e := newEnv(t)
	w := e.expect(t, 200, listenerID, "POST", "/api/items/"+podcast+"/play/"+episode2, `{"forceDirectPlay":true}`)
	id := decode(t, w)["id"].(string)
	e.expect(t, 200, listenerID, "POST", "/api/session/"+id+"/sync", `{"currentTime":2,"timeListened":2,"duration":4}`)
	var progress struct {
		Current  float64 `db:"currentTime"`
		Duration float64 `db:"duration"`
		Finished bool    `db:"isFinished"`
	}
	query := `SELECT currentTime, duration, isFinished FROM mediaProgresses WHERE userId = ? AND mediaItemId = ?`
	e.row(t, &progress, query, listenerID, episode2)                           // the fixture's finished row, restarted by the sync
	if progress.Current != 2 || progress.Duration != 4 || !progress.Finished { // 2 s left, under the library's 10 s
		t.Fatalf("after sync %+v", progress)
	}
	e.expect(t, 200, listenerID, "POST", "/api/session/"+id+"/close", `{"currentTime":17,"timeListened":1}`)
	e.row(t, &progress, query, listenerID, episode2)
	if progress.Current != 17 || progress.Duration != 18.076735 || !progress.Finished { // the close has no duration: the session's 18.07 s applies
		t.Fatalf("after close %+v", progress)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM playbackSessions WHERE id = ? AND mediaItemType = 'podcastEpisode' AND mediaItemId = ? AND timeListening = 3`, id, episode2); n != 1 {
		t.Fatal("episode session row missing")
	}
}

func TestPodcastEpisodeTrackZeroFallback(t *testing.T) {
	e := newEnv(t)
	w := e.expect(t, 200, listenerID, "POST", "/api/items/"+podcast+"/play/"+episode1, `{"forceDirectPlay":true}`)
	id := decode(t, w)["id"].(string)
	e.expect(t, 200, "", "GET", "/public/session/"+id+"/track/0", "")
	e.expect(t, 404, "", "GET", "/public/session/"+id+"/track/2", "")
	e.expect(t, 400, "", "GET", "/public/session/"+id+"/track/x", "")
	e.expect(t, 405, "", "POST", "/public/session/"+id+"/track/1", "")
}

func TestDeviceRowIsWrittenFromClientDeviceInfo(t *testing.T) {
	e := newEnv(t)
	play := func(info string) {
		t.Helper()
		e.expect(t, 200, listenerID, "POST", "/api/items/"+novelItem+"/play", `{"forceDirectPlay":true,"deviceInfo":`+info+`}`)
	}
	type device struct {
		ClientName    string  `db:"clientName"`
		ClientVersion string  `db:"clientVersion"`
		DeviceName    *string `db:"deviceName"`
		DeviceVersion *string `db:"deviceVersion"`
		ExtraData     string  `db:"extraData"`
	}
	read := func(deviceID string) (d device) {
		t.Helper()
		e.row(t, &d, `SELECT clientName, clientVersion, deviceName, deviceVersion, extraData FROM devices WHERE deviceId = ?`, deviceID)
		return d
	}
	play(`{"deviceId":"dev-1","manufacturer":"Google","model":"Pixel 8","sdkVersion":34,"clientName":"Abs Android","clientVersion":"0.9.79","bogus":"x"}`)
	d := read("dev-1")
	if d.ClientName != "Abs Android" || d.ClientVersion != "0.9.79" || db.Val(d.DeviceName) != "Google Pixel 8" || db.Val(d.DeviceVersion) != "34" || d.ExtraData != `{"manufacturer":"Google","model":"Pixel 8"}` {
		t.Errorf("android device = %+v", d)
	}
	play(`{"deviceId":"dev-2","clientName":"Abs iOS","model":"iPhone"}`)
	d = read("dev-2")
	if d.ClientVersion != "3.0.1" || db.Val(d.DeviceName) != "Unknown iPhone" || d.DeviceVersion != nil {
		t.Errorf("ios device = %+v", d)
	}
	play(`{"deviceId":"dev-3"}`)
	if d = read("dev-3"); d.ExtraData != `{}` || d.ClientName != "Unknown" {
		t.Errorf("empty device = %+v", d)
	}
	before := e.count(t, `SELECT COUNT(*) FROM devices`)
	play(`{"deviceId":"dev-1","clientName":"Abs Android","sdkVersion":34}`)
	play(`{"clientName":"Abs Web"}`) // no deviceId: a new row known by its own id
	if after := e.count(t, `SELECT COUNT(*) FROM devices`); after != before+1 {
		t.Errorf("device rows %d -> %d, want one new row", before, after)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM devices WHERE clientName = 'Abs Web' AND id = deviceId`); n != 1 {
		t.Errorf("a client without deviceId should be known by its row id")
	}
}

func TestPersistedMetadataIsTheLegacySubset(t *testing.T) {
	e := newEnv(t)
	id := e.startDirect(t, sagaItem)
	e.expect(t, 200, listenerID, "POST", "/api/session/"+id+"/sync", `{"currentTime":1,"timeListened":1}`)
	var text string
	e.row(t, &text, `SELECT mediaMetadata FROM playbackSessions WHERE id = ?`, id)
	var got map[string]any
	testassert.NoError(t, json.Unmarshal([]byte(text), &got))
	for _, key := range []string{"titleIgnorePrefix", "authorName", "authorNameLF", "narratorName", "seriesName", "descriptionPlain"} {
		if _, found := got[key]; found {
			t.Errorf("persisted metadata has expanded key %q", key)
		}
	}
	for _, key := range []string{"title", "subtitle", "authors", "narrators", "series", "genres", "publishedYear", "publishedDate", "publisher", "description", "isbn", "asin", "language", "explicit", "abridged"} {
		if _, found := got[key]; !found {
			t.Errorf("persisted metadata lacks %q", key)
		}
	}
}

func TestLocalSyncStoresOnceAndRespectsNewerProgress(t *testing.T) {
	e := newEnv(t)
	local := func(current, listened float64, updated int64, extra string) string {
		return fmt.Sprintf(`{"id":"play_local_a","libraryItemId":%q,"currentTime":%v,"timeListening":%v,"startedAt":%d,"updatedAt":%d,"mediaPlayer":"offline"%s}`, sagaItem, current, listened, updated-60000, updated, extra)
	}
	now := time.Now().UnixMilli() + 3600000 // newer than the fixture's progress
	e.expect(t, 200, listenerID, "POST", "/api/session/local", local(20, 5, now, `,"date":"2026-01-05","dayOfWeek":"Monday","displayTitle":"Mine","mediaMetadata":{"title":"Client title"}`))
	var s struct {
		Date, Title, Metadata string
	}
	e.row(t, &s.Date, `SELECT date FROM playbackSessions WHERE displayTitle = 'Mine'`)
	if s.Date != "2026-01-05" {
		t.Fatalf("a new local session keeps the client's date, got %q", s.Date)
	}
	e.row(t, &s.Metadata, `SELECT mediaMetadata FROM playbackSessions WHERE displayTitle = 'Mine'`)
	if !strings.Contains(s.Metadata, `"title":"Client title"`) || !strings.Contains(s.Metadata, `"authors"`) {
		t.Fatalf("metadata = %s, want the client's title over the item's other keys", s.Metadata)
	}
	e.expect(t, 200, listenerID, "POST", "/api/session/local", local(30, 9, now+10000, `,"displayTitle":"Replaced"`))
	var id string
	e.row(t, &id, `SELECT id FROM playbackSessions WHERE displayTitle = 'Mine'`)
	if id == "play_local_a" || e.count(t, `SELECT COUNT(*) FROM playbackSessions WHERE timeListening = 9 AND currentTime = 30 AND displayTitle = 'Mine'`) != 1 {
		t.Fatalf("a repeat should update only the progress fields of the row stored under a server id (%q)", id)
	}
	e.row(t, &s.Date, `SELECT date FROM playbackSessions WHERE id = ?`, id)
	if s.Date != time.UnixMilli(now+10000).Format("2006-01-02") {
		t.Fatalf("an update recomputes the day from updatedAt, got %q", s.Date)
	}
	var position float64
	progress := `SELECT currentTime FROM mediaProgresses WHERE userId = ? AND mediaItemId = ?`
	e.row(t, &position, progress, listenerID, sagaBook)
	if position != 30 {
		t.Fatalf("progress = %v, want 30", position)
	}
	e.expect(t, 200, listenerID, "POST", "/api/session/local", local(5, 1, 1000, ``)) // older than the stored progress
	e.row(t, &position, progress, listenerID, sagaBook)
	if position != 30 {
		t.Fatalf("a stale upload moved the progress to %v", position)
	}
	if e.count(t, `SELECT COUNT(*) FROM playbackSessions WHERE id = ? AND timeListening = 9 AND currentTime = 30`, id) != 1 {
		t.Fatalf("a stale replay overwrote the stored playbackSessions row %q", id)
	}
	if w := e.expect(t, 500, listenerID, "POST", "/api/session/local", `{"id":"x","libraryItemId":"nope"}`); !strings.Contains(w.Body.String(), "Media item not found") {
		t.Fatalf("body %q", w.Body.String())
	}
	e.expect(t, 400, listenerID, "POST", "/api/session/local", `[`)
}

func TestLocalAllReportsEachSessionAndAcceptsStringTimestamps(t *testing.T) {
	e := newEnv(t)
	now := time.Now().UnixMilli() + 3600000
	body := fmt.Sprintf(`{"sessions":[
		"junk",
		{"id":"play_local_one","libraryItemId":%[1]q,"currentTime":7,"timeListening":3,"startedAt":"%[2]d","updatedAt":"%[3]d"},
		{"id":"fixed","libraryItemId":"nope"},
		{"id":"play_local_one","libraryItemId":%[1]q,"currentTime":8,"timeListening":4,"updatedAt":%[4]d},
		{"id":"play_local_old","libraryItemId":%[1]q,"currentTime":1,"timeListening":1,"updatedAt":1000}
	]}`, sagaItem, now-1000, now, now+60000)
	var res struct {
		Results []struct {
			ID             *string `json:"id"`
			Success        bool    `json:"success"`
			ProgressSynced *bool   `json:"progressSynced"`
			Error          string  `json:"error"`
		} `json:"results"`
	}
	testassert.NoError(t, json.Unmarshal(e.expect(t, 200, listenerID, "POST", "/api/session/local-all", body).Body.Bytes(), &res))
	r := res.Results
	if len(r) != 5 {
		t.Fatalf("results %+v", r)
	}
	if r[0].Success || r[0].Error != "Media item not found" || r[0].ID != nil {
		t.Errorf("junk entry %+v", r[0])
	}
	if !r[1].Success || r[1].ID == nil || strings.HasPrefix(*r[1].ID, "play_local_") || !*r[1].ProgressSynced {
		t.Errorf("first %+v", r[1])
	}
	if r[2].Success || r[2].ID == nil || *r[2].ID != "fixed" {
		t.Errorf("unknown item %+v", r[2])
	}
	if !r[3].Success || *r[3].ID != *r[1].ID {
		t.Errorf("repeat %+v should reuse the server id", r[3])
	}
	if !r[4].Success || *r[4].ProgressSynced {
		t.Errorf("stale %+v should be stored without moving progress", r[4])
	}
	var created string
	e.row(t, &created, `SELECT createdAt FROM playbackSessions WHERE id = ?`, *r[1].ID)
	if want := time.UnixMilli(now - 1000).UTC().Format("2006-01-02 15:04:05"); !strings.HasPrefix(created, want) {
		t.Errorf("createdAt = %q, want %q: string timestamps are epoch milliseconds", created, want)
	}
}

func TestHistoryListingSortsFiltersAndDeletes(t *testing.T) {
	e := newEnv(t)
	e.expect(t, 404, listenerID, "GET", "/api/sessions", "")
	var page struct {
		Total, NumPages, Page, ItemsPerPage int
		UserID                              string
		Sessions                            []map[string]any
	}
	get := func(q string) {
		t.Helper()
		page = struct {
			Total, NumPages, Page, ItemsPerPage int
			UserID                              string
			Sessions                            []map[string]any
		}{}
		testassert.NoError(t, json.Unmarshal(e.expect(t, 200, rootID, "GET", "/api/sessions"+q, "").Body.Bytes(), &page))
	}
	get("?sort=createdAt&desc=1&itemsPerPage=3&page=1")
	if page.Total != 7 || page.NumPages != 3 || page.Page != 1 || page.ItemsPerPage != 3 || len(page.Sessions) != 3 || page.UserID != "" {
		t.Fatalf("page %+v", page)
	}
	get("?user=" + rootID)
	if page.Total != 0 || page.UserID != rootID || len(page.Sessions) != 0 {
		t.Fatalf("filtered page %+v", page)
	}
	get("?itemsPerPage=0&page=-3&sort=bogus")
	if page.ItemsPerPage != 10 || page.Page != 0 || len(page.Sessions) != 7 {
		t.Fatalf("defaults %+v", page)
	}
	first := page.Sessions[0]
	if _, present := first["audioTracks"]; !present || first["user"] == nil || first["deviceInfo"] == nil {
		t.Fatalf("session %v lacks the user fields", first)
	}
	e.expect(t, 403, listenerID, "DELETE", "/api/sessions/legacy-null-0001", "")
	e.expect(t, 404, rootID, "DELETE", "/api/sessions/nope", "")
	e.expect(t, 200, rootID, "DELETE", "/api/sessions/legacy-null-0001", "")
	e.expect(t, 403, listenerID, "POST", "/api/sessions/batch/delete", `{"sessions":["legacy-null-0002"]}`)
	for _, bad := range []string{`{"sessions":[]}`, `{"sessions":["x y"]}`, `{`} {
		if w := e.expect(t, 400, rootID, "POST", "/api/sessions/batch/delete", bad); !strings.Contains(w.Body.String(), `"sessions" array`) {
			t.Errorf("message %q", w.Body.String())
		}
	}
	e.expect(t, 200, rootID, "POST", "/api/sessions/batch/delete", `{"sessions":["f166755e-ad8c-4334-adb9-eea51bc07c18","ab27584f-2573-49d1-99d9-5baf7ce82c80"]}`)
	if n := e.count(t, `SELECT COUNT(*) FROM playbackSessions`); n != 4 {
		t.Fatalf("%d sessions left, want 4", n)
	}
	id := e.startDirect(t, novelItem)
	e.expect(t, 200, listenerID, "POST", "/api/session/"+id+"/sync", `{"currentTime":1,"timeListened":1}`)
	e.expect(t, 200, rootID, "DELETE", "/api/sessions/"+id, "")
	if got := e.openIDs(t); len(got) != 0 {
		t.Fatalf("deleting a stored session should close it, open: %v", got)
	}
}

// HLS ------------------------------------------------------------------

func (e *env) startTranscoded(t *testing.T) (id, dir string) {
	t.Helper()
	if !media.FFmpegAvailable() {
		t.Fatal("fake ffmpeg unavailable")
	}
	w := e.expect(t, 200, listenerID, "POST", "/api/items/"+sagaItem+"/play", `{"forceTranscode":true}`)
	id = decode(t, w)["id"].(string)
	dir = filepath.Join(e.streams, id)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("stream directory missing: %v", err)
	}
	return id, dir
}

func (e *env) streamOf(id string) *stream {
	s, _ := e.get(id)
	return s.stream
}

func waitIdle(t *testing.T, st *stream, segmentStart int) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		st.mu.Lock()
		idle, at, state := st.state != streamResetting, st.segmentStart, st.state
		st.mu.Unlock()
		if idle && at == segmentStart {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("restart did not finish: state=%d segmentStart=%d, want %d", state, at, segmentStart)
		}
	}
}

func TestTranscodedSessionServesPlaylistAndRemovesStreamOnClose(t *testing.T) {
	e := newEnv(t)
	id, dir := e.startTranscoded(t)
	w := e.expect(t, 200, "", "GET", "/hls/"+id+"/output.m3u8", "")
	if !strings.Contains(w.Body.String(), "#EXTM3U") || !strings.Contains(w.Body.String(), "output-10.ts") || w.Header().Get("Content-Type") != "application/vnd.apple.mpegurl" {
		t.Fatalf("playlist %q", w.Body.String())
	}
	e.expect(t, 400, "", "GET", "/hls/"+id+"/secret.json", "")
	e.expect(t, 405, "", "POST", "/hls/"+id+"/output.m3u8", "")
	e.expect(t, 302, "", "GET", "/public/session/"+id+"/track/1", "")
	session := decode(t, e.expect(t, 200, listenerID, "GET", "/api/session/"+id, ""))
	if tracks, _ := session["audioTracks"].([]any); len(tracks) != 1 || tracks[0].(map[string]any)["mimeType"] != "application/vnd.apple.mpegurl" {
		t.Fatalf("tracks = %v", session["audioTracks"])
	}
	e.expect(t, 200, listenerID, "POST", "/api/session/"+id+"/close", `{}`)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("stream directory survived close: %v", err)
	}
	e.expect(t, 404, "", "GET", "/hls/"+id+"/output.m3u8", "")
}

func TestHandlerCloseRemovesStreams(t *testing.T) {
	e := newEnv(t)
	_, a := e.startTranscoded(t)
	_, b := e.startTranscoded(t)
	e.Close()
	for _, dir := range []string{a, b} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s survived Close: %v", dir, err)
		}
	}
}

func TestMissingSegmentsResetOnlyWhenFarFromTheTranscode(t *testing.T) {
	e := newEnv(t)
	id, dir := e.startTranscoded(t)
	st := e.streamOf(id)
	testassert.NoError(t, os.WriteFile(filepath.Join(dir, "output-1.ts"), []byte("segment"), 0600))
	e.expect(t, 404, "", "GET", "/hls/"+id+"/output-11.ts", "") // 10 beyond the frontier: not yet
	if n := e.events("stream_reset"); n != 0 {
		t.Fatalf("%d resets for a segment exactly 10 ahead", n)
	}
	e.expect(t, 404, "", "GET", "/hls/"+id+"/output-12.ts", "")
	e.expect(t, 404, "", "GET", "/hls/"+id+"/output-12.ts", "") // already in flight: announced once
	if n := e.events("stream_reset"); n != 1 {
		t.Fatalf("%d resets, want 1", n)
	}
	payload, ok := e.payload["stream_reset"].(streamReset)
	if !ok || payload.StartTime != 72 || payload.StreamID != id {
		t.Fatalf("payload %#v", e.payload["stream_reset"])
	}
	waitIdle(t, st, 7) // sent to 72 s, started 30 s earlier: 42 s = segment 7
	if playlist, err := os.ReadFile(filepath.Join(dir, "output.m3u8")); err != nil || !strings.Contains(string(playlist), "output-10.ts") {
		t.Fatalf("the full playlist must survive a reset: %v", err)
	}
}

func TestBackwardResetAtSegmentZeroIsSilent(t *testing.T) {
	e := newEnv(t)
	root := t.TempDir()
	testassert.NoError(t, os.WriteFile(filepath.Join(root, "files.txt"), nil, 0600))
	st := &stream{root: root, startTime: 42, segmentStart: 2, state: streamComplete}
	e.add(&session{Session: Session{ID: "zero", UserID: listenerID}, stream: st})
	e.expect(t, 404, "", "GET", "/hls/zero/output-0.ts", "")
	waitIdle(t, st, 0)
	if n := e.events("stream_reset"); n != 0 {
		t.Fatalf("stream_reset sent %d times for segment zero (upstream suppresses a zero start)", n)
	}
	st.stop("zero")
}

func TestCleanupOrphanStreams(t *testing.T) {
	root := t.TempDir()
	orphan := filepath.Join(root, "1c7c9087-d713-4417-80d6-c82d14ca98ac")
	other := filepath.Join(root, "keep-me")
	for _, dir := range []string{orphan, other} {
		testassert.NoError(t, os.MkdirAll(dir, 0700))
	}
	testassert.NoError(t, CleanupOrphanStreams(root))
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Errorf("orphan stream kept: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("a directory that is not a session id was removed: %v", err)
	}
}

func TestLocalSyncCrossUserIDORAndAccess(t *testing.T) {
	e := newEnv(t)
	now := time.Now().UnixMilli() + 3600000
	sharedUUID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	body := fmt.Sprintf(`{"id":%q,"libraryItemId":%q,"currentTime":12,"timeListening":5,"startedAt":%d,"updatedAt":%d}`, sharedUUID, novelItem, now-1000, now)
	e.expect(t, 200, listenerID, "POST", "/api/session/local", body)

	// Another user cannot overwrite listenerID's session via /api/session/local or /api/session/local-all.
	hijack := fmt.Sprintf(`{"id":%q,"libraryItemId":%q,"currentTime":99,"timeListening":99,"startedAt":%d,"updatedAt":%d}`, sharedUUID, novelItem, now-1000, now+5000)
	if w := e.expect(t, 403, finisherID, "POST", "/api/session/local", hijack); w.Body.String() != "Unauthorized" {
		t.Fatalf("local cross-user hijack body = %q, want %q", w.Body.String(), "Unauthorized")
	}
	var owner string
	var cur float64
	e.row(t, &owner, `SELECT userId FROM playbackSessions WHERE id = ?`, sharedUUID)
	e.row(t, &cur, `SELECT currentTime FROM playbackSessions WHERE id = ?`, sharedUUID)
	if owner != listenerID || cur != 12 {
		t.Fatalf("session overwritten: owner=%q cur=%v", owner, cur)
	}

	batch := fmt.Sprintf(`{"sessions":[%s]}`, hijack)
	var res struct {
		Results []localResult `json:"results"`
	}
	testassert.NoError(t, json.Unmarshal(e.expect(t, 200, finisherID, "POST", "/api/session/local-all", batch).Body.Bytes(), &res))
	if len(res.Results) != 1 || res.Results[0].Success || res.Results[0].StatusCode != 403 || res.Results[0].Error != "Unauthorized" {
		t.Fatalf("local-all cross-user hijack result = %+v, want statusCode 403 Unauthorized", res.Results)
	}

	// An admin may sync another user's session (PlaybackSessionManager.js:207):
	// the row keeps its owner and the progress lands on the admin.
	adminSync := fmt.Sprintf(`{"id":%q,"libraryItemId":%q,"currentTime":42,"timeListening":7,"startedAt":%d,"updatedAt":%d}`, sharedUUID, novelItem, now-1000, now+6000)
	e.expect(t, 200, rootID, "POST", "/api/session/local", adminSync)
	e.row(t, &owner, `SELECT userId FROM playbackSessions WHERE id = ?`, sharedUUID)
	e.row(t, &cur, `SELECT currentTime FROM playbackSessions WHERE id = ?`, sharedUUID)
	if owner != listenerID || cur != 42 {
		t.Fatalf("admin sync: owner=%q cur=%v, want %q 42", owner, cur, listenerID)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM mediaProgresses WHERE userId = ? AND currentTime = 42`, rootID); n != 1 {
		t.Fatalf("admin sync stored %d progress rows for the admin, want 1", n)
	}

	// Same play_local_* client id from two users maps to distinct server session ids.
	localA := fmt.Sprintf(`{"id":"play_local_same","libraryItemId":%q,"currentTime":10,"timeListening":2,"updatedAt":%d}`, novelItem, now)
	localB := fmt.Sprintf(`{"id":"play_local_same","libraryItemId":%q,"currentTime":20,"timeListening":3,"updatedAt":%d}`, novelItem, now)
	e.expect(t, 200, listenerID, "POST", "/api/session/local", localA)
	e.expect(t, 200, finisherID, "POST", "/api/session/local", localB)
	if n := e.count(t, `SELECT COUNT(*) FROM playbackSessions WHERE id IN (SELECT id FROM playbackSessions WHERE timeListening IN (2, 3))`); n != 2 {
		t.Fatalf("expected 2 separate sessions for play_local_same across 2 users, got %d", n)
	}

	// Restricted user without library access cannot sync local session for that item.
	if _, err := e.d.Exec(context.Background(), `UPDATE users SET permissions = json_set(permissions, '$.accessAllLibraries', json('false')) WHERE id = ?`, finisherID); err != nil {
		t.Fatal(err)
	}
	deniedBody := fmt.Sprintf(`{"id":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","libraryItemId":%q,"currentTime":5,"timeListening":1,"updatedAt":%d}`, novelItem, now)
	if w := e.expect(t, 403, finisherID, "POST", "/api/session/local", deniedBody); w.Body.String() != "User does not have access to this library item" {
		t.Fatalf("unauthorized local sync body = %q, want %q", w.Body.String(), "User does not have access to this library item")
	}
	var deniedBatchRes struct {
		Results []localResult `json:"results"`
	}
	testassert.NoError(t, json.Unmarshal(e.expect(t, 200, finisherID, "POST", "/api/session/local-all", fmt.Sprintf(`{"sessions":[%s]}`, deniedBody)).Body.Bytes(), &deniedBatchRes))
	if len(deniedBatchRes.Results) != 1 || deniedBatchRes.Results[0].Success || deniedBatchRes.Results[0].StatusCode != 403 || deniedBatchRes.Results[0].Error != "User does not have access to this library item" {
		t.Fatalf("local-all unauthorized result = %+v, want statusCode 403 access error", deniedBatchRes.Results)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM playbackSessions WHERE id = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb'`); n != 0 {
		t.Fatalf("unauthorized local sync created session row")
	}

	// Deterministic UUIDv5 mapping is idempotent across restarts and high cardinality.
	fresh := newEnv(t)
	id1, err := e.localSessionID(listenerID, "play_local_same")
	testassert.NoError(t, err)
	id2, err := fresh.localSessionID(listenerID, "play_local_same")
	testassert.NoError(t, err)
	if id1 != id2 || !ids.Valid(id1) || id1[14] != '5' {
		t.Fatalf("localSessionID = %q / %q, want identical valid UUIDv5", id1, id2)
	}
	otherUserID, err := e.localSessionID(finisherID, "play_local_same")
	testassert.NoError(t, err)
	if otherUserID == id1 {
		t.Fatalf("different users got identical localSessionID %q", id1)
	}
	for i := range 10050 {
		got, err := e.localSessionID(listenerID, fmt.Sprintf("play_local_%d", i))
		if err != nil || !ids.Valid(got) {
			t.Fatalf("high-cardinality localSessionID %d: %q %v", i, got, err)
		}
	}
}

func TestDeleteHistoryOwnership(t *testing.T) {
	e := newEnv(t)
	if _, err := e.d.Exec(context.Background(), `UPDATE users SET permissions = json_set(permissions, '$.delete', json('true')) WHERE id = ?`, finisherID); err != nil {
		t.Fatal(err)
	}
	// finisherID cannot delete listenerID's stored session even with CanDelete().
	e.expect(t, 403, finisherID, "DELETE", "/api/sessions/legacy-null-0001", "")
	if n := e.count(t, `SELECT COUNT(*) FROM playbackSessions WHERE id = 'legacy-null-0001'`); n != 1 {
		t.Fatalf("listener session was deleted by non-owner")
	}
	// finisherID can delete their own session.
	ownID := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	now := time.Now().UnixMilli()
	e.expect(t, 200, finisherID, "POST", "/api/session/local", fmt.Sprintf(`{"id":%q,"libraryItemId":%q,"currentTime":5,"timeListening":2,"updatedAt":%d}`, ownID, novelItem, now))
	e.expect(t, 200, finisherID, "DELETE", "/api/sessions/"+ownID, "")
	if n := e.count(t, `SELECT COUNT(*) FROM playbackSessions WHERE id = ?`, ownID); n != 0 {
		t.Fatalf("own session was not deleted")
	}
	// Admin can delete listenerID's session.
	e.expect(t, 200, rootID, "DELETE", "/api/sessions/legacy-null-0001", "")
}

func TestIdleSessionReapingAndActivityRefresh(t *testing.T) {
	if defaultIdleTTL != 36*time.Hour {
		t.Fatalf("defaultIdleTTL = %v, want 36h", defaultIdleTTL)
	}
	base := newEnv(t)
	store, err := settings.NewStore(context.Background(), base.d, func(string) string { return "" }, t.TempDir())
	testassert.NoError(t, err)
	cfg := config.Config{MetadataPath: t.TempDir()}
	e := &env{d: base.d, media: base.media, streams: cfg.Dirs().Streams}
	e.Handler = newHandler(base.d, store, cfg, e.record, 50*time.Millisecond, 10*time.Millisecond)
	t.Cleanup(e.Close)

	id1 := e.startDirect(t, novelItem)
	id2 := e.startDirect(t, sagaItem)

	// Keep id1 active via getSession / track while id2 goes idle.
	for range 4 {
		time.Sleep(20 * time.Millisecond)
		e.expect(t, 200, listenerID, "GET", "/api/session/"+id1, "")
		e.expect(t, 200, "", "GET", "/public/session/"+id1+"/track/1", "")
	}
	if _, ok := e.get(id1); !ok {
		t.Fatalf("active session %s was reaped despite activity", id1)
	}
	if _, ok := e.get(id2); ok {
		t.Fatalf("idle session %s was not reaped", id2)
	}
	if e.events("user_session_closed") < 1 {
		t.Fatalf("expected user_session_closed event for reaped session")
	}

	// Now let id1 go idle and verify reaper closes it too.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := e.get(id1); !ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("session %s was not reaped after becoming idle", id1)
}

func TestLocalSyncStaleReplayAndTimestampHandling(t *testing.T) {
	e := newEnv(t)

	// 1. Replaying an older payload for an already-closed session id preserves
	// both playbackSessions and mediaProgresses, returns 200 with progressSynced=false,
	// and does not emit user_item_progress_updated.
	closedID := e.startDirect(t, sagaItem)
	e.expect(t, 200, listenerID, "POST", "/api/session/"+closedID+"/sync", `{"currentTime":40,"timeListened":7,"duration":60}`)
	e.expect(t, 200, listenerID, "POST", "/api/session/"+closedID+"/close", `{}`)

	var storedSess struct {
		CurrentTime   float64 `db:"currentTime"`
		TimeListening float64 `db:"timeListening"`
		UpdatedAt     db.Time `db:"updatedAt"`
	}
	e.row(t, &storedSess, `SELECT currentTime, timeListening, updatedAt FROM playbackSessions WHERE id = ?`, closedID)
	var storedProg struct {
		CurrentTime float64 `db:"currentTime"`
		UpdatedAt   db.Time `db:"updatedAt"`
	}
	e.row(t, &storedProg, `SELECT currentTime, updatedAt FROM mediaProgresses WHERE userId = ? AND mediaItemId = ?`, listenerID, sagaBook)

	eventsBefore := e.events("user_item_progress_updated")
	staleLocal := fmt.Sprintf(`{"id":%q,"libraryItemId":%q,"currentTime":5,"timeListening":1,"startedAt":%d,"updatedAt":%d}`,
		closedID, sagaItem, storedSess.UpdatedAt.Millis()-20000, storedSess.UpdatedAt.Millis()-10000)
	e.expect(t, 200, listenerID, "POST", "/api/session/local", staleLocal)

	staleAll := fmt.Sprintf(`{"sessions":[{"id":%q,"libraryItemId":%q,"currentTime":8,"timeListening":2,"startedAt":%d,"updatedAt":%d}]}`,
		closedID, sagaItem, storedSess.UpdatedAt.Millis()-15000, storedSess.UpdatedAt.Millis()-5000)
	var allRes struct {
		Results []localResult `json:"results"`
	}
	testassert.NoError(t, json.Unmarshal(e.expect(t, 200, listenerID, "POST", "/api/session/local-all", staleAll).Body.Bytes(), &allRes))
	if len(allRes.Results) != 1 || !allRes.Results[0].Success || allRes.Results[0].ProgressSynced == nil || *allRes.Results[0].ProgressSynced {
		t.Fatalf("stale replay local-all result = %+v, want success=true progressSynced=false", allRes.Results)
	}
	if got := e.events("user_item_progress_updated"); got != eventsBefore {
		t.Fatalf("stale replay emitted user_item_progress_updated (%d -> %d)", eventsBefore, got)
	}

	var afterSess struct {
		CurrentTime   float64 `db:"currentTime"`
		TimeListening float64 `db:"timeListening"`
		UpdatedAt     db.Time `db:"updatedAt"`
	}
	e.row(t, &afterSess, `SELECT currentTime, timeListening, updatedAt FROM playbackSessions WHERE id = ?`, closedID)
	if afterSess.CurrentTime != storedSess.CurrentTime || afterSess.TimeListening != storedSess.TimeListening || afterSess.UpdatedAt.Millis() != storedSess.UpdatedAt.Millis() {
		t.Fatalf("stale replay modified playbackSessions: got %+v (ms=%d), want %+v (ms=%d)",
			afterSess, afterSess.UpdatedAt.Millis(), storedSess, storedSess.UpdatedAt.Millis())
	}
	var afterProg struct {
		CurrentTime float64 `db:"currentTime"`
		UpdatedAt   db.Time `db:"updatedAt"`
	}
	e.row(t, &afterProg, `SELECT currentTime, updatedAt FROM mediaProgresses WHERE userId = ? AND mediaItemId = ?`, listenerID, sagaBook)
	if afterProg.CurrentTime != storedProg.CurrentTime || afterProg.UpdatedAt.Millis() != storedProg.UpdatedAt.Millis() {
		t.Fatalf("stale replay modified mediaProgresses: got %+v, want %+v", afterProg, storedProg)
	}

	// 2. Uploading a local session with startedAt set and updatedAt omitted uses
	// startedAt rather than now, and does not overwrite newer progress.
	startedOnlyID := "11111111-1111-4111-8111-111111111111"
	olderStarted := storedProg.UpdatedAt.Millis() - 120000
	startedOnlyBody := fmt.Sprintf(`{"sessions":[{"id":%q,"libraryItemId":%q,"currentTime":3,"timeListening":2,"startedAt":%d}]}`,
		startedOnlyID, sagaItem, olderStarted)
	testassert.NoError(t, json.Unmarshal(e.expect(t, 200, listenerID, "POST", "/api/session/local-all", startedOnlyBody).Body.Bytes(), &allRes))
	if len(allRes.Results) != 1 || !allRes.Results[0].Success || allRes.Results[0].ProgressSynced == nil || *allRes.Results[0].ProgressSynced {
		t.Fatalf("startedAt-only result = %+v, want success=true progressSynced=false", allRes.Results)
	}
	var gotUpdated db.Time
	e.row(t, &gotUpdated, `SELECT updatedAt FROM playbackSessions WHERE id = ?`, startedOnlyID)
	if gotUpdated.Millis() != olderStarted {
		t.Fatalf("updatedAt = %d, want startedAt fallback %d", gotUpdated.Millis(), olderStarted)
	}
	e.row(t, &afterProg, `SELECT currentTime, updatedAt FROM mediaProgresses WHERE userId = ? AND mediaItemId = ?`, listenerID, sagaBook)
	if afterProg.CurrentTime != storedProg.CurrentTime || afterProg.UpdatedAt.Millis() != storedProg.UpdatedAt.Millis() {
		t.Fatalf("startedAt-only stale upload moved progress: got %+v, want %+v", afterProg, storedProg)
	}

	// 3. Stringified float updatedAt (e.g. "1700000000000.0") is parsed accurately.
	floatID := "22222222-2222-4222-8222-222222222222"
	floatBody := fmt.Sprintf(`{"id":%q,"libraryItemId":%q,"currentTime":4,"timeListening":2,"startedAt":"1699999940000.0","updatedAt":"1700000000000.0"}`,
		floatID, sagaItem)
	e.expect(t, 200, listenerID, "POST", "/api/session/local", floatBody)
	var floatTimes struct {
		CreatedAt db.Time `db:"createdAt"`
		UpdatedAt db.Time `db:"updatedAt"`
	}
	e.row(t, &floatTimes, `SELECT createdAt, updatedAt FROM playbackSessions WHERE id = ?`, floatID)
	if floatTimes.CreatedAt.Millis() != 1699999940000 || floatTimes.UpdatedAt.Millis() != 1700000000000 {
		t.Fatalf("stringified float timestamps = (%d, %d), want (1699999940000, 1700000000000)",
			floatTimes.CreatedAt.Millis(), floatTimes.UpdatedAt.Millis())
	}

	// 4. Two past offline sessions for a book with NO prior mediaProgress:
	// uploading T1 first preserves T1 on creation so T2 (newer than T1, still < now)
	// succeeds with progressSynced=true and updates progress to T2.
	if n := e.count(t, `SELECT COUNT(*) FROM mediaProgresses WHERE userId = ? AND mediaItemId = ?`, rootID, novelBook); n != 0 {
		t.Fatalf("expected no prior progress for rootID/novelBook, found %d", n)
	}
	now := time.Now().UnixMilli()
	t1 := now - 2*int64(time.Hour/time.Millisecond)
	t2 := now - int64(time.Hour/time.Millisecond)
	past1 := fmt.Sprintf(`{"sessions":[{"id":"33333333-3333-4333-8333-333333333333","libraryItemId":%q,"currentTime":10,"timeListening":10,"startedAt":%d,"updatedAt":%d}]}`,
		novelItem, t1-10000, t1)
	testassert.NoError(t, json.Unmarshal(e.expect(t, 200, rootID, "POST", "/api/session/local-all", past1).Body.Bytes(), &allRes))
	if len(allRes.Results) != 1 || !allRes.Results[0].Success || allRes.Results[0].ProgressSynced == nil || !*allRes.Results[0].ProgressSynced {
		t.Fatalf("past session T1 result = %+v, want success=true progressSynced=true", allRes.Results)
	}

	past2 := fmt.Sprintf(`{"sessions":[{"id":"44444444-4444-4444-8444-444444444444","libraryItemId":%q,"currentTime":25,"timeListening":15,"startedAt":%d,"updatedAt":%d}]}`,
		novelItem, t2-15000, t2)
	testassert.NoError(t, json.Unmarshal(e.expect(t, 200, rootID, "POST", "/api/session/local-all", past2).Body.Bytes(), &allRes))
	if len(allRes.Results) != 1 || !allRes.Results[0].Success || allRes.Results[0].ProgressSynced == nil || !*allRes.Results[0].ProgressSynced {
		t.Fatalf("past session T2 result = %+v, want success=true progressSynced=true", allRes.Results)
	}
	var novelProg struct {
		CurrentTime float64 `db:"currentTime"`
		UpdatedAt   db.Time `db:"updatedAt"`
	}
	e.row(t, &novelProg, `SELECT currentTime, updatedAt FROM mediaProgresses WHERE userId = ? AND mediaItemId = ?`, rootID, novelBook)
	if novelProg.CurrentTime != 25 || novelProg.UpdatedAt.Millis() != t2 {
		t.Fatalf("novelBook progress = %+v (ms=%d), want currentTime=25 updatedAt=%d", novelProg, novelProg.UpdatedAt.Millis(), t2)
	}
}

func TestTrackRangeEdgeCases(t *testing.T) {
	e := newEnv(t)
	id := e.startDirect(t, novelItem)
	info, err := os.Stat(e.media)
	testassert.NoError(t, err)
	size := info.Size()
	mux := http.NewServeMux()
	e.Routes(mux)

	cases := map[string]struct {
		rangeHeader string
		wantStatus  int
		wantRange   string
		wantLen     int
	}{
		"open-ended": {
			rangeHeader: "bytes=100-",
			wantStatus:  http.StatusPartialContent,
			wantRange:   fmt.Sprintf("bytes 100-%d/%d", size-1, size),
			wantLen:     int(size - 100),
		},
		"end-past-eof": {
			rangeHeader: "bytes=100-99999999",
			wantStatus:  http.StatusPartialContent,
			wantRange:   fmt.Sprintf("bytes 100-%d/%d", size-1, size),
			wantLen:     int(size - 100),
		},
		"suffix": {
			rangeHeader: "bytes=-50",
			wantStatus:  http.StatusPartialContent,
			wantRange:   fmt.Sprintf("bytes %d-%d/%d", size-50, size-1, size),
			wantLen:     50,
		},
		"start-at-eof": {
			rangeHeader: fmt.Sprintf("bytes=%d-", size),
			wantStatus:  http.StatusRequestedRangeNotSatisfiable,
			wantRange:   fmt.Sprintf("bytes */%d", size),
		},
		"start-past-eof": {
			rangeHeader: fmt.Sprintf("bytes=%d-", size+10),
			wantStatus:  http.StatusRequestedRangeNotSatisfiable,
			wantRange:   fmt.Sprintf("bytes */%d", size),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/public/session/"+id+"/track/1", nil)
			req.Header.Set("Range", tc.rangeHeader)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (Content-Range=%q)", rec.Code, tc.wantStatus, rec.Header().Get("Content-Range"))
			}
			if gotRange := rec.Header().Get("Content-Range"); gotRange != tc.wantRange {
				t.Fatalf("Content-Range = %q, want %q", gotRange, tc.wantRange)
			}
			if tc.wantStatus == http.StatusPartialContent && rec.Body.Len() != tc.wantLen {
				t.Fatalf("body len = %d, want %d", rec.Body.Len(), tc.wantLen)
			}
		})
	}
}

func TestAdminCloseSessionEmitsOwnerStreamUpdate(t *testing.T) {
	e := newEnv(t)
	listenerSessionID := e.startDirect(t, novelItem)
	// Admin also opens a separate session to ensure admin's user/session is not emitted.
	w := e.expect(t, 200, rootID, "POST", "/api/items/"+sagaItem+"/play", `{"forceDirectPlay":true,"mediaPlayer":"test"}`)
	adminSessionID, _ := decode(t, w)["id"].(string)
	if adminSessionID == "" || adminSessionID == listenerSessionID {
		t.Fatalf("unexpected admin session id %q", adminSessionID)
	}

	e.expect(t, 200, rootID, "POST", "/api/session/"+listenerSessionID+"/close", `{}`)
	e.mu.Lock()
	raw, err := json.Marshal(e.payload["user_stream_update"])
	e.mu.Unlock()
	testassert.NoError(t, err)
	var announced struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Type     string `json:"type"`
		Session  *struct {
			ID     string `json:"id"`
			UserID string `json:"userId"`
		} `json:"session"`
	}
	testassert.NoError(t, json.Unmarshal(raw, &announced))
	if announced.ID != listenerID || announced.Type != "user" {
		t.Fatalf("user_stream_update user = %+v, want listener %s", announced, listenerID)
	}
	if announced.Session == nil || announced.Session.ID != listenerSessionID || announced.Session.UserID != listenerID {
		t.Fatalf("user_stream_update session = %+v, want %s for %s", announced.Session, listenerSessionID, listenerID)
	}
}

func TestHandlerCloseRejectsNewSessions(t *testing.T) {
	e := newEnv(t)
	e.Handler.Close()
	if e.Handler.add(&session{Session: Session{ID: "late-session"}}) {
		t.Fatal("add succeeded after Handler.Close()")
	}
	if _, ok := e.Handler.get("late-session"); ok {
		t.Fatal("late session was stored after Handler.Close()")
	}
}

func TestApplySyncRollbackOnDBError(t *testing.T) {
	e := newEnv(t)
	id := e.startDirect(t, novelItem)
	ctx := context.Background()
	if _, err := e.d.Exec(ctx, `CREATE TRIGGER fail_progress_insert BEFORE INSERT ON mediaProgresses BEGIN SELECT RAISE(ABORT, 'injected failure'); END; CREATE TRIGGER fail_progress_update BEFORE UPDATE ON mediaProgresses BEGIN SELECT RAISE(ABORT, 'injected failure'); END;`); err != nil {
		t.Fatal(err)
	}
	e.expect(t, 500, listenerID, "POST", "/api/session/"+id+"/sync", `{"currentTime":15,"timeListened":5}`)
	if n := e.count(t, `SELECT COUNT(*) FROM playbackSessions WHERE id = ?`, id); n != 0 {
		t.Fatalf("playbackSessions was not rolled back on progress failure: count=%d", n)
	}
	s, ok := e.get(id)
	if !ok || s.TimeListening != 0 || s.CurrentTime != 0 {
		t.Fatalf("in-memory session mutated on failed sync: ok=%v timeListening=%v currentTime=%v", ok, s.TimeListening, s.CurrentTime)
	}
	if n := e.events("user_item_progress_updated"); n != 0 {
		t.Fatalf("emitted %d progress events on rolled-back sync", n)
	}
	if _, err := e.d.Exec(ctx, `DROP TRIGGER fail_progress_insert; DROP TRIGGER fail_progress_update;`); err != nil {
		t.Fatal(err)
	}
	e.expect(t, 200, listenerID, "POST", "/api/session/"+id+"/sync", `{"currentTime":15,"timeListened":5}`)
	var tl float64
	e.row(t, &tl, `SELECT timeListening FROM playbackSessions WHERE id = ?`, id)
	if tl != 5 {
		t.Fatalf("retry double-counted timeListening: got %v, want 5", tl)
	}
	s, _ = e.get(id)
	if s.TimeListening != 5 || s.CurrentTime != 15 {
		t.Fatalf("session after retry = (%v, %v), want (5, 15)", s.TimeListening, s.CurrentTime)
	}
}

func TestProgressWriteStalenessGuardInsideTx(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tNew := time.Now().UnixMilli() + 60000
	tOld := tNew - 30000
	if _, applied, err := e.progress.applyTrusted(ctx, rootID, Update{
		LibraryItemID: novelItem, Duration: Set(45.0), CurrentTime: db.Ptr(30.0), LastUpdate: &tNew,
	}); err != nil || !applied {
		t.Fatalf("seed applyTrusted: applied=%v err=%v", applied, err)
	}

	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = e.progress.applyTrusted(ctx, rootID, Update{
				LibraryItemID: novelItem, Duration: Set(45.0), CurrentTime: db.Ptr(2.0), LastUpdate: &tOld,
			})
		}()
	}
	wg.Wait()

	var stored struct {
		CurrentTime float64 `db:"currentTime"`
		UpdatedAt   db.Time `db:"updatedAt"`
	}
	e.row(t, &stored, `SELECT currentTime, updatedAt FROM mediaProgresses WHERE userId = ? AND mediaItemId = ?`, rootID, novelBook)
	if stored.CurrentTime != 30 || stored.UpdatedAt.Millis() != tNew {
		t.Fatalf("stale concurrent writes regressed progress: got (%v, %d), want (30, %d)", stored.CurrentTime, stored.UpdatedAt.Millis(), tNew)
	}
}

func TestCloseSessionConcurrentDoubleCloseAndLatestState(t *testing.T) {
	e := newEnv(t)
	id := e.startDirect(t, novelItem)
	e.expect(t, 200, listenerID, "POST", "/api/session/"+id+"/sync", `{"currentTime":20,"timeListened":7}`)

	codes := make(chan int, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes <- e.serve(t, listenerID, "POST", "/api/session/"+id+"/close", "").Code
		}()
	}
	wg.Wait()
	close(codes)
	var got200, got404 int
	for code := range codes {
		switch code {
		case 200:
			got200++
		case 404:
			got404++
		default:
			t.Fatalf("unexpected close status %d", code)
		}
	}
	if got200 != 1 || got404 != 1 {
		t.Fatalf("concurrent close statuses: 200=%d 404=%d, want 1 and 1", got200, got404)
	}
	if n := e.events("user_session_closed"); n != 1 {
		t.Fatalf("user_session_closed = %d, want 1", n)
	}
	var stored struct {
		CurrentTime   float64 `db:"currentTime"`
		TimeListening float64 `db:"timeListening"`
	}
	e.row(t, &stored, `SELECT currentTime, timeListening FROM playbackSessions WHERE id = ?`, id)
	if stored.CurrentTime != 20 || stored.TimeListening != 7 {
		t.Fatalf("stored = %+v, want currentTime=20 timeListening=7", stored)
	}
}

func TestDeleteHistoryAndBatchDeleteSQLiteFirst(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := e.startDirect(t, novelItem)
	e.expect(t, 200, listenerID, "POST", "/api/session/"+id+"/sync", `{"currentTime":3,"timeListened":2}`)

	if _, err := e.d.Exec(ctx, `CREATE TRIGGER fail_session_delete BEFORE DELETE ON playbackSessions BEGIN SELECT RAISE(ABORT, 'injected delete failure'); END;`); err != nil {
		t.Fatal(err)
	}
	e.expect(t, 500, rootID, "DELETE", "/api/sessions/"+id, "")
	e.expect(t, 500, rootID, "POST", "/api/sessions/batch/delete", fmt.Sprintf(`{"sessions":[%q]}`, id))
	if open := e.openIDs(t); len(open) != 1 || open[0] != id {
		t.Fatalf("failed SQLite delete still removed open session: %v", open)
	}
	if n := e.events("user_session_closed"); n != 0 {
		t.Fatalf("failed SQLite delete emitted user_session_closed %d times", n)
	}

	if _, err := e.d.Exec(ctx, `DROP TRIGGER fail_session_delete;`); err != nil {
		t.Fatal(err)
	}
	e.expect(t, 200, rootID, "POST", "/api/sessions/batch/delete", fmt.Sprintf(`{"sessions":[%q]}`, id))
	if open := e.openIDs(t); len(open) != 0 {
		t.Fatalf("batch delete left open session: %v", open)
	}
	if n := e.events("user_session_closed"); n != 1 {
		t.Fatalf("user_session_closed = %d, want 1", n)
	}
}

func TestOpenSessionsIncludesShareSessions(t *testing.T) {
	e := newEnv(t)
	e.SetShareSessions(func() []any {
		return []any{map[string]any{"id": "share-sess-1", "mediaType": "book"}}
	})
	w := e.expect(t, 200, rootID, "GET", "/api/sessions/open", "")
	var resp struct {
		Sessions      []Session        `json:"sessions"`
		ShareSessions []map[string]any `json:"shareSessions"`
	}
	testassert.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	if len(resp.ShareSessions) != 1 || resp.ShareSessions[0]["id"] != "share-sess-1" {
		t.Fatalf("shareSessions = %+v, want [share-sess-1]", resp.ShareSessions)
	}
}
