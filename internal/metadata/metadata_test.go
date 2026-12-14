package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/db/dbtest"
	"monstrobook/internal/testassert"
)

// harness is a Handler over an empty database and the fake upstream.
type harness struct {
	h      *Handler
	mux    *http.ServeMux
	fake   *fakeUpstream
	mu     sync.Mutex
	events []string
}

func (hn *harness) emit(audience, event string, _ any) {
	hn.mu.Lock()
	defer hn.mu.Unlock()
	hn.events = append(hn.events, audience+":"+event)
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	hn := &harness{fake: newFake(t), mux: http.NewServeMux()}
	hn.h = New(dbtest.New(t), hn.emit)
	f := hn.fake.URL
	hn.h.svc = newServices(getter{&http.Client{}}, Endpoints{
		Google: f + "/google/books/v1/volumes", ITunes: f + "/itunes/search", OpenLibrary: f + "/openlibrary", FantLab: f + "/fantlab",
		Audible: f + "/audible/1.0/catalog/products", Audnexus: f + "/nexus", AudiobookCovers: f + "/abc/cover/bytext/",
	})
	hn.h.custom = getter{&http.Client{}} // the fake is on loopback; see TestCustomProvidersAreSSRFGuarded
	hn.h.Routes(hn.mux)
	insertCustom(t, hn.h.d, "c1", "Local", "book", f+"/custom", "Bearer secret")
	return hn
}

func (hn *harness) do(user, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r = r.WithContext(auth.WithUser(r.Context(), auth.NewPrincipal(db.User{ID: "u", Type: &user, IsActive: true})))
	w := httptest.NewRecorder()
	hn.mux.ServeHTTP(w, r)
	return w
}

func decode(t *testing.T, w *httptest.ResponseRecorder) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("body is not JSON: %v: %s", err, w.Body)
	}
	return v
}

// insertCustom seeds a custom provider row.
func insertCustom(t *testing.T, d *db.DB, id, name, mediaType, url, authHeader string) {
	t.Helper()
	now := db.Now()
	if _, err := d.Exec(context.Background(), `INSERT INTO customMetadataProviders(id,name,mediaType,url,authHeaderValue,createdAt,updatedAt) VALUES(?,?,?,?,?,?,?)`, id, name, mediaType, url, authHeader, now, now); err != nil {
		t.Fatal(err)
	}
}

// TestProviderOutputs checks every provider's output for the recorded
// upstream bodies in fakeUpstream. The expected values are written out by hand
// from those bodies and the TS providers (server/providers/*.js).
func TestProviderOutputs(t *testing.T) {
	hn := newHarness(t)
	for _, c := range []struct{ name, path, want string }{
		{"books/google", "/api/search/books?provider=google&title=Title&author=Writer", `[{"author":"A One, B Two","cover":"https://i.test/l.jpg","description":"<b>Desc</b> text","descriptionPlain":"Desc text","genres":["Fiction","Fantasy"],"id":"g1","isbn":"9780000000001","publishedYear":"2020","publisher":"Pub","subtitle":"Sub","title":"Full Book"},{"cover":"https://i.test/z.jpg","id":"g2","isbn":"0000000002","title":"Sparse"}]`},
		{"books/itunes", "/api/search/books?provider=itunes&title=Title&author=Writer", `[{"artistId":222,"author":"X, Y","cover":"https://a.test/600x600bb.jpg","description":"<p>Hello</p>","descriptionPlain":"Hello","genres":["Mystery"],"id":111,"publishedYear":"2019","title":"iTunes Book"},{"author":"Solo","cover":"https://a.test/600.jpg","id":112,"title":"Plain"}]`},
		{"books/openlibrary", "/api/search/books?provider=openlibrary&title=The+Hobbit&author=Tolkien", `[{"author":"Tolkien, Other","cover":"https://covers.openlibrary.org/b/OLID/OL1M-L.jpg","covers":["https://covers.openlibrary.org/b/id/12-L.jpg","https://covers.openlibrary.org/b/id/34-L.jpg"],"description":"Obj <b>desc</b>","descriptionPlain":"Obj desc","edition":"OL1M","first_publish_date":"1937-09-21","id":"OL1W","key":"/works/OL1W","publishedYear":"1937","title":"The Hobbit"}]`},
		{"books/openlibrary-filtered", "/api/search/books?provider=openlibrary&title=Title&author=Writer", `[]`},
		{"books/audiobookcovers", "/api/search/books?provider=audiobookcovers&title=Title&author=Writer", `[{"cover":"https://c.test/1.png"},{"cover":"https://c.test/2.png"}]`},
		{"books/fantlab", "/api/search/books?provider=fantlab&title=Title&author=Writer", `[{"author":"Writer One, Writer Two","cover":"https://fantlab.ru/img/e.jpg","description":"Fant desc","descriptionPlain":"Fant desc","genres":["Fantasy","Epic","Heroic"],"id":12,"isbn":"978-5","publishedYear":"2021","subtitle":"Alt A","title":"Fant Title"},{"id":13,"publishedYear":"2005","title":"Second Fant"}]`},
		{"books/audible", "/api/search/books?provider=audible&title=Title&author=Writer", `[{"abridged":true,"asin":"B000000001","author":"Auth A, Auth B","cover":"https://img.test/a.jpg","description":"<p>Sum</p>","descriptionPlain":"Sum","duration":125,"explicit":true,"genres":["Mystery"],"isbn":"9781","language":"English","narrator":"Nar","publishedYear":"2022","publisher":"PubCo","rating":"4.5","region":"us","series":[{"sequence":"1.5","series":"Saga"},{"series":"Other"}],"subtitle":"Sub","tags":["Classic"],"title":"Audible One"},{"abridged":false,"asin":"B000000002","duration":30.5,"explicit":false,"region":"uk","title":"Audible Two"}]`},
		{"books/audible-asin", "/api/search/books?provider=audible&title=x&asin=b000000002&region=uk", `[{"abridged":false,"asin":"B000000002","duration":30.5,"explicit":false,"region":"uk","title":"Audible Two"}]`},
		{"books/custom-c1", "/api/search/books?provider=custom-c1&title=Title&author=Writer", `[{"asin":"B,C","author":"A,B","cover":"https://img.test/cover.jpg","description":"<p>Safe <a>link</a></p>","descriptionPlain":"Safe link","duration":12.5,"genres":["Mystery","Thriller"],"isbn":"123","language":"en","narrator":"N","publishedYear":"2001","publisher":"7","series":[{"sequence":"2","series":"Saga"},{"sequence":"3","series":"Other"}],"tags":["Classic"],"title":"42"},{"title":"Second"},{"duration":7,"title":"Third"}]`},
		{"books/empty-title", "/api/search/books?provider=google", `[]`},
		{"books/unknown-provider-is-google", "/api/search/books?provider=bogus&title=Title", `[{"author":"A One, B Two","cover":"https://i.test/l.jpg","description":"<b>Desc</b> text","descriptionPlain":"Desc text","genres":["Fiction","Fantasy"],"id":"g1","isbn":"9780000000001","publishedYear":"2020","publisher":"Pub","subtitle":"Sub","title":"Full Book"},{"cover":"https://i.test/z.jpg","id":"g2","isbn":"0000000002","title":"Sparse"}]`},
		{"podcast", "/api/search/podcast?term=pod&country=us", `[{"artistId":6,"artistName":"Host","cover":"https://a.test/p600.jpg","description":"<i>About</i> it","descriptionPlain":"About it","explicit":true,"feedUrl":"https://feed.test/rss","genres":["Tech","News"],"id":5,"pageUrl":"https://pod.test/5","releaseDate":"2021-01-02T00:00:00Z","title":"Pod","trackCount":42},{"artistId":null,"artistName":null,"cover":"https://a.test/600x600bb.jpg","description":"","descriptionPlain":"","explicit":false,"feedUrl":null,"genres":[],"id":7,"pageUrl":null,"releaseDate":null,"title":"Bare","trackCount":null}]`},
		{"covers/all", "/api/search/covers?title=Title&author=Writer&provider=all", `{"results":["https://i.test/l.jpg","https://i.test/z.jpg","https://a.test/600x600bb.jpg","https://a.test/600.jpg","https://covers.openlibrary.org/b/id/12-L.jpg","https://covers.openlibrary.org/b/id/34-L.jpg","https://covers.openlibrary.org/b/OLID/OL1M-L.jpg","https://fantlab.ru/img/e.jpg","https://c.test/1.png","https://c.test/2.png","https://img.test/a.jpg"]}`},
		{"covers/podcast", "/api/search/covers?title=Pod&podcast=1", `{"results":["https://a.test/p600.jpg","https://a.test/600x600bb.jpg"]}`},
		{"covers/custom", "/api/search/covers?title=Title&provider=custom-c1", `{"results":["https://img.test/cover.jpg"]}`},
		{"covers/empty-title", "/api/search/covers?title=", `{"results":null}`},
		{"authors", "/api/search/authors?q=Jane+Doe", `{"asin":"B0AUTHOR01","description":"Bio","image":"https://img.test/jane.jpg","name":"Jane Doe"}`},
		{"authors/none", "/api/search/authors?q=Zzzzzz", `null`},
		{"authors/empty", "/api/search/authors?q=", `null`},
		{"chapters", "/api/search/chapters?asin=b000000009", `{"asin":"B000000009","chapters":[{"lengthMs":1000,"startOffsetMs":0,"title":"One"}]}`},
		{"chapters/invalid", "/api/search/chapters?asin=bad", `{"error":"Invalid ASIN","stringKey":"MessageInvalidAsin"}`},
		{"chapters/unknown", "/api/search/chapters?asin=B000000008", `{"error":"Chapters not found","stringKey":"MessageChaptersNotFound"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := hn.do("user", http.MethodGet, c.path, "")
			testassert.RequireStatus(t, w, http.StatusOK)
			var want any
			testassert.NoError(t, json.Unmarshal([]byte(c.want), &want))
			if got := decode(t, w); !reflect.DeepEqual(want, got) {
				gotJSON, _ := json.MarshalIndent(got, "", " ")
				t.Errorf("body differs\nwant %s\ngot  %s", c.want, gotJSON)
			}
		})
	}
}

func TestSearchRouteErrors(t *testing.T) {
	hn := newHarness(t)
	itemID := "li-1"
	if _, err := hn.h.d.Exec(context.Background(), `INSERT INTO libraryItems(id,createdAt,updatedAt) VALUES(?,?,?)`, itemID, db.Now(), db.Now()); err != nil {
		t.Skipf("cannot seed a library item: %v", err)
	}
	for _, c := range []struct {
		path   string
		status int
		body   string
	}{
		{"/api/search/podcast", 400, `Query parameter \"term\" is required`},
		{"/api/search/podcast?term=a&term=b", 400, `is an array`},
		{"/api/search/podcast?term=" + strings.Repeat("x", 1001), 400, `is too long`},
		{"/api/search/podcast?term=", 200, `null`},
		{"/api/search/authors", 400, `Query parameter \"q\" is required`},
		{"/api/search/covers", 400, `Missing required query parameter: title`},
		{"/api/search/books?title=Title&id=missing", 404, `library item \"missing\" not found`},
		{"/api/search/books?title=Title&id=" + itemID, 200, `Full Book`},
		{"/api/search/podcasts?term=a", 404, ``},
	} {
		w := hn.do("user", http.MethodGet, c.path, "")
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.body) {
			t.Errorf("%s = %d %s, want %d containing %q", c.path, w.Code, w.Body, c.status, c.body)
		}
	}
}

func TestCustomProviderCRUDPermissionsAndFallback(t *testing.T) {
	hn := newHarness(t)
	if _, err := hn.h.d.Exec(context.Background(), `DELETE FROM customMetadataProviders`); err != nil {
		t.Fatal(err)
	}
	testassert.RequireStatus(t,
		hn.do("user", "GET", "/api/custom-metadata-providers", ""),
		http.StatusForbidden, "user list")
	for body, want := range map[string]string{
		`{"name":"P","mediaType":"book","url":"not a url"}`:    "Invalid url",
		`{"name":"P","mediaType":"book"}`:                      "Invalid request body",
		`{"name":7,"mediaType":"book","url":"https://x.test"}`: "Invalid value",
	} {
		if w := hn.do("admin", "POST", "/api/custom-metadata-providers", body); w.Code != 400 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("POST %s = %d %q, want 400 %q", body, w.Code, w.Body, want)
		}
	}
	created := hn.do("root", "POST", "/api/custom-metadata-providers", `{"name":"Archive","mediaType":"book","url":"https://provider.test","authHeaderValue":"Bearer token","extraData":{"x":1}}`)
	testassert.RequireStatus(t, created, 200, "create")
	provider := decode(t, created).(map[string]any)["provider"].(map[string]any)
	id, _ := provider["id"].(string)
	if id == "" || provider["url"] != "https://provider.test/" || provider["extraData"] == nil {
		t.Fatalf("created provider = %v", provider)
	}
	if _, err := hn.h.d.Exec(context.Background(), `INSERT INTO libraries(id,name,provider,createdAt,updatedAt) VALUES('lib-1','L',?,?,?)`, "custom-"+id, db.Now(), db.Now()); err != nil {
		t.Skipf("cannot seed a library: %v", err)
	}
	listed := decode(t, hn.do("admin", "GET", "/api/custom-metadata-providers", "")).(map[string]any)["providers"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["authHeaderValue"] != "Bearer token" {
		t.Fatalf("list = %v", listed)
	}
	testassert.RequireStatus(t,
		hn.do("admin", "DELETE", "/api/custom-metadata-providers/missing", ""),
		404, "delete missing")
	if w := hn.do("admin", "DELETE", "/api/custom-metadata-providers/"+id, ""); w.Code != 200 || w.Body.String() != "OK" {
		t.Fatalf("delete = %d %q", w.Code, w.Body)
	}
	var fallback string
	if err := hn.h.d.Get(context.Background(), &fallback, `SELECT provider FROM libraries WHERE id = 'lib-1'`); err != nil || fallback != "google" {
		t.Fatalf("library provider = %q (%v), want google", fallback, err)
	}
	if want := []string{"*:custom_metadata_provider_added", "*:custom_metadata_provider_removed"}; !slices.Equal(hn.events, want) {
		t.Fatalf("events = %v, want %v", hn.events, want)
	}
}

// Stored SQLite datetimes reach clients as RFC 3339 UTC (upstream's toJSON).
func TestCustomProviderListReportsRFC3339Timestamps(t *testing.T) {
	hn := newHarness(t)
	for stored, want := range map[string]string{
		"2024-01-01 00:00:00.123 +00:00": "2024-01-01T00:00:00.123Z",
		"2024-01-01 02:00:00.5 +02:00":   "2024-01-01T00:00:00.5Z",
		"2024-01-01T00:00:00Z":           "2024-01-01T00:00:00Z",
		"2024-01-01 00:00:00 +00:00":     "2024-01-01T00:00:00Z",
	} {
		if _, err := hn.h.d.Exec(context.Background(), `DELETE FROM customMetadataProviders`); err != nil {
			t.Fatal(err)
		}
		if _, err := hn.h.d.Exec(context.Background(), `INSERT INTO customMetadataProviders(id,name,mediaType,url,createdAt,updatedAt) VALUES('a','n','book','http://x.test',?,?)`, stored, stored); err != nil {
			t.Fatal(err)
		}
		list := decode(t, hn.do("admin", "GET", "/api/custom-metadata-providers", "")).(map[string]any)["providers"].([]any)
		row := list[0].(map[string]any)
		if row["createdAt"] != want || row["updatedAt"] != want {
			t.Errorf("stored %q -> %v / %v, want %q", stored, row["createdAt"], row["updatedAt"], want)
		}
	}
}

func TestCustomSearchMalformedIsAnError(t *testing.T) {
	for _, body := range []string{`{}`, `{"matches":null}`, `not-json`, `{"matches":["junk"]}`} {
		t.Run(body, func(t *testing.T) {
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
			defer remote.Close()
			hn := newHarness(t)
			insertCustom(t, hn.h.d, "m1", "M", "book", remote.URL, "")
			if results, err := hn.h.searchCustom(context.Background(), "custom-m1", BookQuery{Title: "t"}); err == nil {
				t.Fatalf("malformed response %q accepted: %#v", body, results)
			}
		})
	}
	hn := newHarness(t)
	if _, err := hn.h.searchCustom(context.Background(), "custom-nope", BookQuery{Title: "t"}); err == nil {
		t.Fatal("unknown provider accepted")
	}
}

func TestCustomSearchSendsQueryAndAuthorization(t *testing.T) {
	hn := newHarness(t)
	results, err := hn.h.searchCustom(context.Background(), "custom-c1", BookQuery{Title: "The Book", Author: "A Writer", ISBN: "123"})
	if err != nil || len(results) != 3 {
		t.Fatalf("results = %d, err = %v", len(results), err)
	}
	want := "GET /custom/search?author=A+Writer&isbn=123&mediaType=book&query=The+Book"
	if got := hn.fake.requests(); !slices.Equal(got, []string{want}) {
		t.Fatalf("requests = %q, want %q", got, want)
	}
	// Without the Authorization header the fake answers 401: no matches.
	insertCustom(t, hn.h.d, "c3", "NoAuth", "book", hn.fake.URL+"/custom", "")
	if results, err := hn.h.searchCustom(context.Background(), "custom-c3", BookQuery{Title: "t"}); err != nil || len(results) != 0 {
		t.Fatalf("unauthorized provider: %d results, err %v", len(results), err)
	}
}

// A custom provider URL is admin-set, so its requests go through the
// SSRF-guarded client: a loopback provider is never reached.
func TestCustomProvidersAreSSRFGuarded(t *testing.T) {
	for _, name := range []string{"DISABLE_SSRF_REQUEST_FILTER", "SSRF_REQUEST_FILTER_WHITELIST", "EXP_PROXY_SUPPORT"} {
		t.Setenv(name, "")
	}
	fake := newFake(t)
	h := New(dbtest.New(t), nil)
	insertCustom(t, h.d, "c1", "Local", "book", fake.URL+"/custom", "Bearer secret")
	results, err := h.searchCustom(context.Background(), "custom-c1", BookQuery{Title: "t"})
	if err != nil || len(results) != 0 {
		t.Fatalf("results = %d, err = %v; want an empty answer", len(results), err)
	}
	if got := fake.requests(); len(got) != 0 {
		t.Fatalf("the loopback provider was reached: %q", got)
	}
}

func TestSearchBooksFuzzyFallback(t *testing.T) {
	hn := newHarness(t)
	ctx := context.Background()
	q := BookQuery{Provider: "google", Title: "The Hobbit: An Unexpected Journey [mp3]", Author: "Tolkien", MaxFuzzy: 3}
	got := hn.h.SearchBooks(ctx, q)
	if len(got) != 1 || got[0].Title != "The Hobbit" || got[0].Description != "<b>b</b>" || got[0].DescriptionPlain != "b" {
		t.Fatalf("results = %+v", got)
	}
	var first string
	for _, request := range hn.fake.requests() {
		if strings.Contains(request, "/google/") && strings.Contains(request, "mp3") {
			first = request
		}
	}
	if !strings.Contains(first, "intitle%3AThe+Hobbit%3A+An+Unexpected+Journey+%5Bmp3%5D+inauthor%3ATolkien") {
		t.Errorf("the verbatim search was not made first: %q", hn.fake.requests())
	}
	if none := hn.h.SearchBooks(ctx, BookQuery{Provider: "google", Title: ""}); len(none) != 0 {
		t.Errorf("empty title found %v", none)
	}
	if none := hn.h.SearchBooks(ctx, BookQuery{Provider: "google", Title: "zzz hobbit", MaxFuzzy: 0}); len(none) != 0 {
		t.Errorf("no fuzzy searches allowed: %v", none)
	}
}

func TestSearchBooksOrdersAudibleByDuration(t *testing.T) {
	hn := newHarness(t)
	asins := func(duration float64) []string {
		var out []string
		for _, book := range hn.h.SearchBooks(context.Background(), BookQuery{Provider: "audible", Title: "Title", Duration: duration}) {
			out = append(out, book.ASIN)
		}
		return out
	}
	if got, want := asins(31*60), []string{"B000000002", "B000000001"}; !slices.Equal(got, want) {
		t.Errorf("near 31 minutes: %v, want %v", got, want)
	}
	if got, want := asins(0), []string{"B000000001", "B000000002"}; !slices.Equal(got, want) {
		t.Errorf("no duration keeps the provider order: %v, want %v", got, want)
	}
}

func TestSearchBooksFiltersOpenLibraryByDistance(t *testing.T) {
	hn := newHarness(t)
	got := hn.h.SearchBooks(context.Background(), BookQuery{Provider: "openlibrary", Title: "The Hobbit", Author: "Tolkien"})
	if len(got) != 1 || got[0].Title != "The Hobbit" { // "Second" has no author, so the author filter drops it
		t.Fatalf("results = %+v", got)
	}
}

func TestFindersReturnTypedResults(t *testing.T) {
	hn := newHarness(t)
	ctx := context.Background()
	if p := hn.h.SearchPodcasts(ctx, "pod"); len(p) != 2 || *p[0].FeedURL != "https://feed.test/rss" {
		t.Errorf("podcasts = %+v", p)
	}
	if a := hn.h.FindAuthorByName(ctx, "Jane Doe", ""); a == nil || a.ASIN != "B0AUTHOR01" {
		t.Errorf("author by name = %+v", a)
	}
	if a := hn.h.FindAuthorByASIN(ctx, "b0author01", ""); a == nil || a.Name != "Jane Doe" {
		t.Errorf("author by ASIN = %+v", a)
	}
	if a := hn.h.FindAuthorByASIN(ctx, "bad", ""); a != nil {
		t.Errorf("invalid ASIN found %+v", a)
	}
}

// collect runs a socket cover search and returns its events, sorted.
func collect(t *testing.T, h *Handler, req CoverRequest) []string {
	t.Helper()
	var mu sync.Mutex
	var got []string
	done := make(chan struct{})
	h.StartCoverSearch(req, func(event string, payload any) {
		raw, _ := json.Marshal(payload)
		mu.Lock()
		got = append(got, event+" "+string(raw))
		mu.Unlock()
		if event == "cover_search_complete" {
			close(done)
		}
	})
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("cover search did not complete")
	}
	mu.Lock()
	defer mu.Unlock()
	slices.Sort(got)
	return got
}

func TestCoverSearchSocket(t *testing.T) {
	hn := newHarness(t)
	insertCustom(t, hn.h.d, "bad", "Bad", "book", hn.fake.URL+"/badcustom", "")
	got := collect(t, hn.h, CoverRequest{RequestID: "r1", Title: "Title", Provider: "best"})
	want := []string{
		`cover_search_complete {"requestId":"r1"}`,
		`cover_search_result {"requestId":"r1","provider":"audible","covers":["https://img.test/a.jpg"],"total":1}`,
		`cover_search_result {"requestId":"r1","provider":"fantlab","covers":["https://fantlab.ru/img/e.jpg"],"total":1}`,
		`cover_search_result {"requestId":"r1","provider":"google","covers":["https://i.test/l.jpg","https://i.test/z.jpg"],"total":2}`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("best:\n got %q\nwant %q", got, want)
	}
	got = collect(t, hn.h, CoverRequest{RequestID: "r2", Title: "Title", Provider: "custom-bad"})
	want = []string{
		`cover_search_complete {"requestId":"r2"}`,
		`cover_search_provider_error {"requestId":"r2","provider":"custom-bad","error":"Custom provider returned malformed response"}`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("custom error:\n got %q\nwant %q", got, want)
	}
	got = collect(t, hn.h, CoverRequest{RequestID: "r3", Title: "Pod", Podcast: true})
	if len(got) != 2 || !strings.HasPrefix(got[1], `cover_search_result {"requestId":"r3","provider":"itunes"`) {
		t.Errorf("podcast: %q", got)
	}
}

func TestCancelCoverSearch(t *testing.T) {
	hn := newHarness(t)
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	insertCustom(t, hn.h.d, "slow", "Slow", "book", slow.URL, "")
	var mu sync.Mutex
	var events []string
	reply := func(event string, _ any) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
	}
	hn.h.StartCoverSearch(CoverRequest{RequestID: "r1", Title: "t", Provider: "custom-slow"}, reply)
	time.Sleep(100 * time.Millisecond)
	hn.h.CancelCoverSearch("r1", reply)
	hn.h.CancelCoverSearch("r1", reply) // already stopped: silent
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(events, []string{"cover_search_cancelled"}) {
		t.Errorf("events = %v, want only cover_search_cancelled", events)
	}
}

func TestCleanForCompares(t *testing.T) {
	for in, want := range map[string]string{
		"Ender's Game (Ender's Saga): A Novel": "enders game",
		"  Café   Society ":                    "cafe society",
		"Title - Subtitle":                     "title",
	} {
		if got := cleanTitleForCompares(in); got != want {
			t.Errorf("title %q = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"J.R.R. Tolkien":          "j. r.r. tolkien",
		"John Q. Smith":           "john smith",
		"Jane Doe et al.":         "jane doe",
		"Ursula K. Le Guin":       "ursula le guin",
		"Isaac Asimov":            "isaac asimov",
		"Al B. Cee Dee":           "al cee dee",
		"Ab C. De F. Gh":          "ab de gh",
		"Robert A. Heinlein, Jr.": "robert heinlein, jr.",
	} {
		if got := cleanAuthorForCompares(in); got != want {
			t.Errorf("author %q = %q, want %q", in, got, want)
		}
	}
}

func TestTitleCandidatesOrdering(t *testing.T) {
	got := titleCandidates("", []string{"the hobbit: an unexpected journey", "12"})
	if len(got) != 2 || got[0] != "the hobbit" || got[1] != "12" {
		t.Fatalf("candidates %v: want the hobbit first and the digits-only candidate last", got)
	}
}

func TestOpenLibraryRawOutput(t *testing.T) {
	hn := newHarness(t)
	results, err := hn.h.searchBookOnce(context.Background(), BookQuery{Provider: "openlibrary", Title: "Title", Author: "Writer"})
	if err != nil {
		t.Fatalf("searchBookOnce: %v", err)
	}
	wantRaw := `[{"author":"Tolkien, Other","cover":"https://covers.openlibrary.org/b/OLID/OL1M-L.jpg","covers":["https://covers.openlibrary.org/b/id/12-L.jpg","https://covers.openlibrary.org/b/id/34-L.jpg"],"description":"Obj <b>desc</b>","descriptionPlain":"Obj desc","edition":"OL1M","first_publish_date":"1937-09-21","id":"OL1W","key":"/works/OL1W","publishedYear":"1937","title":"The Hobbit"},{"description":"Plain desc","descriptionPlain":"Plain desc","first_publish_date":"1999-01","id":"OL2W","key":"/works/OL2W","publishedYear":"1999","title":"Second"}]`
	var want, got any
	testassert.NoError(t, json.Unmarshal([]byte(wantRaw), &want))
	b, _ := json.Marshal(results)
	testassert.NoError(t, json.Unmarshal(b, &got))
	if !reflect.DeepEqual(want, got) {
		t.Errorf("openlibrary raw output differs\nwant %s\ngot  %s", wantRaw, b)
	}
}

func TestAudibleASINFallback(t *testing.T) {
	cases := []struct {
		name           string
		query          BookQuery
		wantASINs      []string
		wantCatalogHit bool
		wantRegion     string
	}{
		{
			name:           "10-letter title Foundation falls back to catalog",
			query:          BookQuery{Provider: "audible", Title: "Foundation"},
			wantASINs:      []string{"B000000001", "B000000002"},
			wantCatalogHit: true,
		},
		{
			name:           "10-letter title Neverwhere falls back to catalog",
			query:          BookQuery{Provider: "audible", Title: "Neverwhere"},
			wantASINs:      []string{"B000000001", "B000000002"},
			wantCatalogHit: true,
		},
		{
			name:           "10-letter title Persuasion falls back to catalog",
			query:          BookQuery{Provider: "audible", Title: "Persuasion"},
			wantASINs:      []string{"B000000001", "B000000002"},
			wantCatalogHit: true,
		},
		{
			name:           "unknown ASIN falls back to catalog with region",
			query:          BookQuery{Provider: "audible.uk", Title: "Foundation", ASIN: "B000000404"},
			wantASINs:      []string{"B000000001", "B000000002"},
			wantCatalogHit: true,
			wantRegion:     "region=uk",
		},
		{
			name:           "known ASIN skips catalog",
			query:          BookQuery{Provider: "audible", Title: "Foundation", ASIN: "b000000002", Region: "uk"},
			wantASINs:      []string{"B000000002"},
			wantCatalogHit: false,
			wantRegion:     "region=uk",
		},
		{
			name:           "unknown q.ASIN tries valid q.Title ASIN before catalog",
			query:          BookQuery{Provider: "audible", Title: "b000000001", ASIN: "B000000404"},
			wantASINs:      []string{"B000000001"},
			wantCatalogHit: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hn := newHarness(t)
			got := hn.h.SearchBooks(context.Background(), tc.query)
			var gotASINs []string
			for _, b := range got {
				gotASINs = append(gotASINs, b.ASIN)
			}
			if !slices.Equal(gotASINs, tc.wantASINs) {
				t.Errorf("ASINs = %v, want %v", gotASINs, tc.wantASINs)
			}
			reqs := hn.fake.requests()
			catalogHit := slices.ContainsFunc(reqs, func(r string) bool {
				return strings.Contains(r, "/audible/1.0/catalog/products")
			})
			if catalogHit != tc.wantCatalogHit {
				t.Errorf("catalogHit = %v, want %v (requests: %v)", catalogHit, tc.wantCatalogHit, reqs)
			}
			if tc.wantRegion != "" {
				hasRegion := slices.ContainsFunc(reqs, func(r string) bool {
					return strings.Contains(r, "/nexus/books/") && strings.Contains(r, tc.wantRegion)
				})
				if !hasRegion {
					t.Errorf("expected %q in nexus requests, got %v", tc.wantRegion, reqs)
				}
			}
		})
	}
}

func TestOpenLibraryOmitsAuthorQueryParam(t *testing.T) {
	hn := newHarness(t)
	got := hn.h.SearchBooks(context.Background(), BookQuery{Provider: "openlibrary", Title: "The Hobbit", Author: "Tolkien"})
	if len(got) != 1 || got[0].Title != "The Hobbit" {
		t.Fatalf("results = %+v", got)
	}
	for _, req := range hn.fake.requests() {
		if strings.HasPrefix(req, "GET /openlibrary/search.json") {
			if strings.Contains(req, "author=") {
				t.Errorf("openlibrary search.json unexpectedly included author param: %s", req)
			}
			if !strings.Contains(req, "title=The+Hobbit") {
				t.Errorf("openlibrary search.json missing title param: %s", req)
			}
		}
	}
}

func TestSearchBooksRouteFuzzyAndDuration(t *testing.T) {
	hn := newHarness(t)
	now := db.Now()
	if _, err := hn.h.d.Exec(context.Background(), `INSERT INTO books(id,title,duration,createdAt,updatedAt) VALUES('b-dur','Dune',1860,?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := hn.h.d.Exec(context.Background(), `INSERT INTO libraryItems(id,mediaId,mediaType,createdAt,updatedAt) VALUES('li-book','b-dur','book',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := hn.h.d.Exec(context.Background(), `INSERT INTO podcasts(id,title,createdAt,updatedAt) VALUES('p-1','Pod',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := hn.h.d.Exec(context.Background(), `INSERT INTO libraryItems(id,mediaId,mediaType,createdAt,updatedAt) VALUES('li-pod','p-1','podcast',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		path       string
		wantStatus int
		check      func(t *testing.T, body []byte)
	}{
		{
			name:       "fuzzy fallback via GET /api/search/books",
			path:       "/api/search/books?provider=google&title=The+Hobbit:+An+Unexpected+Journey+%5Bmp3%5D&author=Tolkien",
			wantStatus: http.StatusOK,
			check: func(t *testing.T, body []byte) {
				var got []BookResult
				if err := json.Unmarshal(body, &got); err != nil || len(got) != 1 || got[0].Title != "The Hobbit" {
					t.Fatalf("got %s (%v)", body, err)
				}
			},
		},
		{
			name:       "audible duration sorting using book item id",
			path:       "/api/search/books?provider=audible&title=Title&id=li-book",
			wantStatus: http.StatusOK,
			check: func(t *testing.T, body []byte) {
				var got []BookResult
				if err := json.Unmarshal(body, &got); err != nil || len(got) != 2 {
					t.Fatalf("got %s (%v)", body, err)
				}
				if got[0].ASIN != "B000000002" || got[1].ASIN != "B000000001" {
					t.Errorf("order = [%s, %s], want [B000000002, B000000001]", got[0].ASIN, got[1].ASIN)
				}
			},
		},
		{
			name:       "podcast item id keeps default order",
			path:       "/api/search/books?provider=audible&title=Title&id=li-pod",
			wantStatus: http.StatusOK,
			check: func(t *testing.T, body []byte) {
				var got []BookResult
				if err := json.Unmarshal(body, &got); err != nil || len(got) != 2 {
					t.Fatalf("got %s (%v)", body, err)
				}
				if got[0].ASIN != "B000000001" || got[1].ASIN != "B000000002" {
					t.Errorf("order = [%s, %s], want [B000000001, B000000002]", got[0].ASIN, got[1].ASIN)
				}
			},
		},
		{
			name:       "unknown item id returns 404",
			path:       "/api/search/books?provider=google&title=Title&id=missing",
			wantStatus: http.StatusNotFound,
			check: func(t *testing.T, body []byte) {
				if !strings.Contains(string(body), `library item \"missing\" not found`) {
					t.Errorf("body = %s", body)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := hn.do("user", http.MethodGet, tc.path, "")
			testassert.RequireStatus(t, w, tc.wantStatus)
			tc.check(t, w.Body.Bytes())
		})
	}
}

func TestConcurrentDetailFetches(t *testing.T) {
	const total = 8
	for _, provider := range []string{"audible", "openlibrary", "fantlab"} {
		t.Run(provider+"/bounded_and_ordered", func(t *testing.T) {
			var inFlight, maxInFlight atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				p := r.URL.Path
				switch p {
				case "/audible/1.0/catalog/products":
					var products []string
					for i := range total {
						products = append(products, fmt.Sprintf(`{"asin":"B00000000%d"}`, i))
					}
					_, _ = fmt.Fprintf(w, `{"products":[%s]}`, strings.Join(products, ","))
				case "/openlibrary/search.json":
					var docs []string
					for i := range total {
						docs = append(docs, fmt.Sprintf(`{"title":"Book %d","key":"/works/OL%dW"}`, i, i))
					}
					_, _ = fmt.Fprintf(w, `{"docs":[%s]}`, strings.Join(docs, ","))
				case "/fantlab/search-works":
					var matches []string
					for i := range total {
						matches = append(matches, fmt.Sprintf(`{"work_id":%d,"work_type_id":1}`, i+1))
					}
					_, _ = fmt.Fprintf(w, `[%s]`, strings.Join(matches, ","))
				default:
					cur := inFlight.Add(1)
					for {
						prev := maxInFlight.Load()
						if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					defer inFlight.Add(-1)
					// Reverse sleep so item 0 finishes after later items to prove order preservation.
					time.Sleep(15 * time.Millisecond)
					switch {
					case strings.HasPrefix(p, "/nexus/books/B00000000"):
						idx := strings.TrimPrefix(p, "/nexus/books/B00000000")
						_, _ = fmt.Fprintf(w, `{"asin":"B00000000%s","title":"Book %s"}`, idx, idx)
					case strings.HasPrefix(p, "/openlibrary/works/OL"):
						idx := strings.TrimSuffix(strings.TrimPrefix(p, "/openlibrary/works/OL"), "W.json")
						_, _ = fmt.Fprintf(w, `{"description":"Desc %s"}`, idx)
					case strings.HasPrefix(p, "/fantlab/work/"):
						id := strings.TrimSuffix(strings.TrimPrefix(p, "/fantlab/work/"), "/extended")
						n, _ := strconv.Atoi(id)
						_, _ = fmt.Fprintf(w, `{"work_id":%d,"work_name":"Book %d"}`, n, n-1)
					default:
						http.NotFound(w, r)
					}
				}
			}))
			defer srv.Close()

			h := New(dbtest.New(t), nil)
			h.svc = newServices(getter{&http.Client{}}, Endpoints{
				OpenLibrary: srv.URL + "/openlibrary",
				FantLab:     srv.URL + "/fantlab",
				Audible:     srv.URL + "/audible/1.0/catalog/products",
				Audnexus:    srv.URL + "/nexus",
			})
			got, err := h.svc.bookProvider(provider).searchBooks(context.Background(), BookQuery{Provider: provider, Title: "Test"})
			if err != nil {
				t.Fatalf("searchBooks: %v", err)
			}
			if len(got) != total {
				t.Fatalf("len = %d, want %d", len(got), total)
			}
			for i, b := range got {
				wantTitle := fmt.Sprintf("Book %d", i)
				if b.Title != wantTitle {
					t.Errorf("got[%d].Title = %q, want %q", i, b.Title, wantTitle)
				}
			}
			if max := maxInFlight.Load(); max < 2 || max > detailFetchConcurrency {
				t.Errorf("maxInFlight = %d, want in [2, %d]", max, detailFetchConcurrency)
			}
		})

		t.Run(provider+"/cancel_stops_early", func(t *testing.T) {
			var detailCalls atomic.Int32
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/audible/1.0/catalog/products":
					var products []string
					for i := range 20 {
						products = append(products, fmt.Sprintf(`{"asin":"B0000000%02d"}`, i))
					}
					_, _ = fmt.Fprintf(w, `{"products":[%s]}`, strings.Join(products, ","))
				case "/openlibrary/search.json":
					var docs []string
					for i := range 20 {
						docs = append(docs, fmt.Sprintf(`{"title":"Book %d","key":"/works/OL%dW"}`, i, i))
					}
					_, _ = fmt.Fprintf(w, `{"docs":[%s]}`, strings.Join(docs, ","))
				case "/fantlab/search-works":
					var matches []string
					for i := range 20 {
						matches = append(matches, fmt.Sprintf(`{"work_id":%d,"work_type_id":1}`, i+1))
					}
					_, _ = fmt.Fprintf(w, `[%s]`, strings.Join(matches, ","))
				default:
					detailCalls.Add(1)
					cancel()
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{}`))
				}
			}))
			defer srv.Close()

			h := New(dbtest.New(t), nil)
			h.svc = newServices(getter{&http.Client{}}, Endpoints{
				OpenLibrary: srv.URL + "/openlibrary",
				FantLab:     srv.URL + "/fantlab",
				Audible:     srv.URL + "/audible/1.0/catalog/products",
				Audnexus:    srv.URL + "/nexus",
			})
			_, err := h.svc.bookProvider(provider).searchBooks(ctx, BookQuery{Provider: provider, Title: "Test"})
			if err == nil {
				t.Fatal("expected context error, got nil")
			}
			if calls := detailCalls.Load(); calls >= 20 {
				t.Errorf("detailCalls = %d, expected early stop below 20", calls)
			}
		})
	}
}

func TestAudnexus429Retry(t *testing.T) {
	cases := []struct {
		name       string
		statusSeq  []int
		retryAfter string
		ctxTimeout time.Duration
		wantOK     bool
		wantCalls  int
	}{
		{
			name:      "429 without header uses default retry and succeeds",
			statusSeq: []int{http.StatusTooManyRequests, http.StatusOK},
			wantOK:    true,
			wantCalls: 2,
		},
		{
			name:       "429 with Retry-After 1s succeeds on retry",
			statusSeq:  []int{http.StatusTooManyRequests, http.StatusOK},
			retryAfter: "1",
			wantOK:     true,
			wantCalls:  2,
		},
		{
			name:      "429 twice stops after 1 retry",
			statusSeq: []int{http.StatusTooManyRequests, http.StatusTooManyRequests, http.StatusOK},
			wantOK:    false,
			wantCalls: 2,
		},
		{
			name:       "429 Retry-After respects ctx.Done",
			statusSeq:  []int{http.StatusTooManyRequests, http.StatusOK},
			retryAfter: "60",
			ctxTimeout: 40 * time.Millisecond,
			wantOK:     false,
			wantCalls:  1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := int(calls.Add(1)) - 1
				status := http.StatusOK
				if n < len(tc.statusSeq) {
					status = tc.statusSeq[n]
				}
				if status == http.StatusTooManyRequests {
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"asin":"B000000001","title":"Recovered"}`))
			}))
			defer srv.Close()

			nexus := audnexus{
				getter:       getter{&http.Client{}},
				base:         srv.URL,
				limiter:      &rateLimiter{},
				defaultRetry: 20 * time.Millisecond,
			}
			ctx := context.Background()
			if tc.ctxTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.ctxTimeout)
				defer cancel()
			}
			start := time.Now()
			book, ok, err := nexus.book(ctx, "B000000001", "us")
			elapsed := time.Since(start)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (err=%v)", ok, tc.wantOK, err)
			}
			if tc.wantOK && book.Title != "Recovered" {
				t.Errorf("title = %q, want Recovered", book.Title)
			}
			if int(calls.Load()) != tc.wantCalls {
				t.Errorf("calls = %d, want %d", calls.Load(), tc.wantCalls)
			}
			if tc.ctxTimeout > 0 && elapsed > 500*time.Millisecond {
				t.Errorf("elapsed = %v, expected prompt cancellation", elapsed)
			}
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	cases := []struct {
		header string
		want   time.Duration
	}{
		{"", 5 * time.Second},
		{"abc", 5 * time.Second},
		{"0", 5 * time.Second},
		{"-2", 5 * time.Second},
		{" 3 ", 3 * time.Second},
		{"120", 30 * time.Second},
	}
	for _, tc := range cases {
		if got := parseRetryAfter(tc.header, 5*time.Second, 30*time.Second); got != tc.want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}
}

func TestAudnexusRateLimiter(t *testing.T) {
	h := New(dbtest.New(t), nil)
	if h.svc.audnexus.limiter.minInterval != 150*time.Millisecond {
		t.Fatalf("default minInterval = %v, want 150ms", h.svc.audnexus.limiter.minInterval)
	}

	hn := newHarness(t)
	hn.h.svc.setAudnexusInterval(30 * time.Millisecond)

	start := time.Now()
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if _, ok, _ := hn.h.svc.audnexus.book(context.Background(), "B000000001", "us"); !ok {
				t.Error("expected book ok=true")
			}
		})
	}
	wg.Wait()
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
		t.Errorf("3 limited calls finished in %v, expected >= 50ms", elapsed)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := hn.h.svc.audnexus.limiter.wait(ctx); err == nil {
		t.Error("expected error from wait on cancelled context")
	}

	// A wait cancelled while sleeping gives its slot back, so it does not push
	// later callers out by another interval.
	lim := &rateLimiter{minInterval: 200 * time.Millisecond}
	if err := lim.wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	slot := lim.next
	mid, cancelMid := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancelMid)
	if err := lim.wait(mid); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait(cancelled mid-sleep) = %v, want context.Canceled", err)
	}
	if !lim.next.Equal(slot) {
		t.Fatalf("cancelled wait kept its slot: next = %v, want %v", lim.next, slot)
	}
}

func TestCoverSearchBuiltInProviderErrors(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream down", http.StatusInternalServerError)
	}))
	defer failing.Close()

	for _, provider := range []string{"google", "itunes", "openlibrary", "fantlab", "audiobookcovers", "audible"} {
		t.Run(provider, func(t *testing.T) {
			hn := newHarness(t)
			f := failing.URL
			hn.h.svc = newServices(getter{&http.Client{}}, Endpoints{
				Google:          f + "/google",
				ITunes:          f + "/itunes",
				OpenLibrary:     f + "/openlibrary",
				FantLab:         f + "/fantlab",
				Audible:         f + "/audible",
				Audnexus:        f + "/nexus",
				AudiobookCovers: f + "/abc",
			})

			got := collect(t, hn.h, CoverRequest{RequestID: "err-" + provider, Title: "Title", Provider: provider})
			wantPrefix := fmt.Sprintf(`cover_search_provider_error {"requestId":"err-%s","provider":%q,"error":"provider returned HTTP 500"}`, provider, provider)
			if len(got) != 2 || got[0] != fmt.Sprintf(`cover_search_complete {"requestId":"err-%s"}`, provider) || got[1] != wantPrefix {
				t.Errorf("socket events = %q, want complete + %q", got, wantPrefix)
			}

			// Search route still treats failing built-in provider as empty list [].
			w := hn.do("user", http.MethodGet, "/api/search/books?provider="+provider+"&title=Title", "")
			if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" {
				t.Errorf("GET /api/search/books = %d %s, want 200 []", w.Code, w.Body)
			}

			// HTTP covers route still returns 200 with empty results.
			cw := hn.do("user", http.MethodGet, "/api/search/covers?provider="+provider+"&title=Title", "")
			if cw.Code != http.StatusOK || strings.TrimSpace(cw.Body.String()) != `{"results":[]}` {
				t.Errorf("GET /api/search/covers = %d %s, want 200 {\"results\":[]}", cw.Code, cw.Body)
			}
		})
	}
}

func TestRateLimiterDoesNotAdvanceOnCancelledOrExpiredContext(t *testing.T) {
	l := &rateLimiter{minInterval: time.Second}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for range 50 {
		if err := l.wait(cancelled); !errors.Is(err, context.Canceled) {
			t.Fatalf("wait(cancelled) = %v, want context.Canceled", err)
		}
	}
	if !l.next.IsZero() {
		t.Fatalf("cancelled contexts advanced limiter.next to %v", l.next)
	}
	// First valid call succeeds immediately, advancing l.next by 1s.
	if err := l.wait(context.Background()); err != nil {
		t.Fatalf("first wait failed: %v", err)
	}
	before := l.next
	short, stop := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer stop()
	if err := l.wait(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait(short) = %v, want context.DeadlineExceeded", err)
	}
	if !l.next.Equal(before) {
		t.Fatalf("expired deadline advanced limiter.next from %v to %v", before, l.next)
	}
}

func TestCoverSearchCloseAndDuplicateRequestID(t *testing.T) {
	firstStarted := make(chan struct{}, 1)
	firstCanceled := make(chan struct{}, 1)
	secondStarted := make(chan struct{}, 1)
	secondCanceled := make(chan struct{}, 1)
	var reqNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqNum.Add(1)
		if n == 1 {
			firstStarted <- struct{}{}
			<-r.Context().Done()
			firstCanceled <- struct{}{}
			return
		}
		secondStarted <- struct{}{}
		<-r.Context().Done()
		secondCanceled <- struct{}{}
	}))
	defer srv.Close()

	hn := newHarness(t)
	hn.h.svc = newServices(getter{srv.Client()}, Endpoints{Google: srv.URL + "/google"})

	var events []string
	var mu sync.Mutex
	reply := func(event string, _ any) {
		mu.Lock()
		events = append(events, event)
		mu.Unlock()
	}

	hn.h.StartCoverSearch(CoverRequest{RequestID: "dup", Title: "One", Provider: "google"}, reply)
	<-firstStarted
	// Starting a second search with the same RequestID cancels the first and keeps the second cancellable.
	hn.h.StartCoverSearch(CoverRequest{RequestID: "dup", Title: "Two", Provider: "google"}, reply)
	select {
	case <-firstCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("first search was not canceled when duplicate requestID started")
	}
	<-secondStarted
	// Give the first goroutine time to run forget("dup", oldToken) before canceling the second.
	time.Sleep(20 * time.Millisecond)

	hn.h.CancelCoverSearch("dup", reply)
	select {
	case <-secondCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("second search was not canceled; first search forget likely deleted its entry")
	}
	mu.Lock()
	gotCancel := slices.Contains(events, "cover_search_cancelled")
	mu.Unlock()
	if !gotCancel {
		t.Fatalf("expected cover_search_cancelled event, got %v", events)
	}

	// Start another search and verify Close cancels and waits for it.
	hn.h.StartCoverSearch(CoverRequest{RequestID: "closing", Title: "Three", Provider: "google"}, reply)
	<-secondStarted
	closed := make(chan struct{})
	go func() {
		hn.h.Close()
		close(closed)
	}()
	select {
	case <-secondCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not cancel in-flight cover search")
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return after cover search exited")
	}
}

func TestFuzzySearchStopsWhenContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Cancel after the first empty response so the fuzzy fallback loops must
		// stop via ctx.Err() instead of issuing author-validation / fuzzy retries.
		hits.Add(1)
		cancel()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()

	hn := newHarness(t)
	hn.h.svc = newServices(getter{srv.Client()}, Endpoints{
		Google:   srv.URL + "/google",
		Audnexus: srv.URL + "/nexus",
	})
	got := hn.h.SearchBooks(ctx, BookQuery{Provider: "google", Title: "The Hobbit - Unabridged", Author: "J. R. R. Tolkien", MaxFuzzy: 5})
	if len(got) != 0 {
		t.Fatalf("got %d results, want 0", len(got))
	}
	if hits.Load() != 1 {
		t.Fatalf("server received %d requests after cancel on first hit, want 1", hits.Load())
	}
}
