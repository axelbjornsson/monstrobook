package browse

import (
	"encoding/json"
	"slices"
	"testing"

	"monstrobook/internal/db"
	"monstrobook/internal/filterdata"
	"monstrobook/internal/testassert"
)

type seriesResults struct {
	Results []struct {
		ID            string  `json:"id"`
		TotalDuration float64 `json:"totalDuration"`
		RSSFeed       *struct {
			FeedURL string `json:"feedUrl"`
		} `json:"rssFeed"`
		Books []struct {
			ID string `json:"id"`
		} `json:"books"`
	} `json:"results"`
	Total int `json:"total"`
}

func (s seriesResults) ids() []string {
	out := []string{}
	for _, r := range s.Results {
		out = append(out, r.ID)
	}
	return out
}

func TestSeriesDetailProgressAndFeed(t *testing.T) {
	r, us := newRig(t), users()
	type detail struct {
		ID               string  `json:"id"`
		NameIgnorePrefix *string `json:"nameIgnorePrefix"`
		Progress         *struct {
			LibraryItemIDs         []string `json:"libraryItemIds"`
			LibraryItemIDsFinished []string `json:"libraryItemIdsFinished"`
			IsFinished             bool     `json:"isFinished"`
		} `json:"progress"`
		RSSFeed json.RawMessage `json:"rssFeed"`
	}
	// The root user finished b2 of s1 (b1 #1, b2 #2).
	var d detail
	r.get(us["root"], "/api/series/s1?include=%20progress%20,%20rssfeed,,", &d)
	if d.ID != "s1" || d.Progress == nil || !slices.Equal(d.Progress.LibraryItemIDs, []string{"i1", "i2"}) || !slices.Equal(d.Progress.LibraryItemIDsFinished, []string{"i2"}) || d.Progress.IsFinished {
		t.Fatalf("detail %+v", d)
	}
	if string(d.RSSFeed) != "null" {
		t.Fatalf("rssFeed %s", d.RSSFeed)
	}
	if _, err := r.d.Exec(t.Context(), `INSERT INTO feeds (id, entityType, entityId, feedURL, title, preventIndexing, createdAt, updatedAt) VALUES ('fs1','series','s1','http://x/feed','S',1,?,?)`, old, old); err != nil {
		t.Fatal(err)
	}
	r.get(us["root"], "/api/libraries/l1/series/s1?include=rssfeed", &d)
	var feed struct {
		ID   string
		Meta struct{ PreventIndexing bool }
	}
	if err := json.Unmarshal(d.RSSFeed, &feed); err != nil || feed.ID != "fs1" || !feed.Meta.PreventIndexing {
		t.Fatalf("feed %s %v", d.RSSFeed, err)
	}
	var plain map[string]json.RawMessage
	r.get(us["root"], "/api/series/s1", &plain)
	if _, ok := plain["progress"]; ok {
		t.Error("progress without include")
	}
	if _, ok := plain["rssFeed"]; ok {
		t.Error("rssFeed without include")
	}
	if code := r.status(us["root"], "GET", "/api/libraries/l3/series/s1", ""); code != 404 {
		t.Errorf("a series of another library answered %d", code)
	}
}

func TestSeriesAccessRules(t *testing.T) {
	r, us := newRig(t), users()
	if code := r.status(us["root"], "GET", "/api/series/nope", ""); code != 404 {
		t.Fatalf("unknown series %d", code)
	}
	// s1's books are untagged or tagged red/blue, one explicit: the restricted user sees b1 only; no book of gs3 is visible to them.
	if code := r.status(us["restricted"], "GET", "/api/series/s1", ""); code != 200 {
		t.Fatalf("restricted s1: %d", code)
	}
	if code := r.status(us["restricted"], "GET", "/api/series/gs3", ""); code != 404 {
		t.Fatalf("no accessible books: %d", code)
	}
	if code := r.status(us["restricted"], "PATCH", "/api/series/gs3", `{"name":"x"}`); code != 404 {
		t.Fatalf("patch without accessible books: %d", code)
	}
	if code := r.status(us["reader"], "PATCH", "/api/series/s1", `{"name":"x"}`); code != 403 {
		t.Fatalf("update permission: %d", code)
	}
}

func TestSeriesOfAnotherLibraryIsNotFound(t *testing.T) {
	r := newRig(t)
	// s1 is in l1; this user may update but only access l2.
	other := principal(rootID, "user", db.Permissions{LibrariesAccessible: []string{"l2"}, AccessAllTags: true, AccessExplicitContent: true, Update: true}, nil)
	if code := r.status(other, "GET", "/api/series/s1", ""); code != 404 {
		t.Errorf("GET series of another library: %d", code)
	}
	if code := r.status(other, "PATCH", "/api/series/s1", `{"name":"x"}`); code != 404 {
		t.Errorf("PATCH series of another library: %d", code)
	}
	var name string
	if err := r.d.Get(t.Context(), &name, `SELECT name FROM series WHERE id='s1'`); err != nil || name != "Alpha Saga" {
		t.Errorf("series was changed: %q %v", name, err)
	}
	if code := r.status(users()["root"], "GET", "/api/series/s1", ""); code != 200 {
		t.Errorf("root: %d", code)
	}
}

func TestSeriesPatch(t *testing.T) {
	r, root := newRig(t), users()["root"]
	for _, body := range []string{`{}`, `{"name":null,"description":null}`} {
		if code, msg := r.do(root, "PATCH", "/api/series/s1", body); code != 400 || string(msg) != "No valid fields to update" {
			t.Fatalf("body %s: %d %q", body, code, msg)
		}
	}
	for _, body := range []string{`[1]`, `{"name":5}`, `nope`} {
		if code := r.status(root, "PATCH", "/api/series/s1", body); code != 400 {
			t.Fatalf("body %s: %d", body, code)
		}
	}
	var got seriesView
	code, raw := r.do(root, "PATCH", "/api/series/s1", `{"name":"The Renamed","description":"About"}`)
	if err := json.Unmarshal(raw, &got); code != 200 || err != nil {
		t.Fatalf("%d %s", code, raw)
	}
	if *got.Name != "The Renamed" || *got.NameIgnorePrefix != "Renamed, The" || *got.Description != "About" || got.UpdatedAt <= got.AddedAt {
		t.Fatalf("series %+v", got)
	}
	var column string
	if err := r.d.Get(t.Context(), &column, `SELECT nameIgnorePrefix FROM series WHERE id='s1'`); err != nil || column != "Alpha Saga" {
		t.Fatalf("the prefix column is not recomputed: %q %v", column, err)
	}
	if ev := r.takeEvents(); len(ev) != 1 || ev[0].Name != "series_updated" || ev[0].Payload.(seriesView).ID != "s1" {
		t.Fatalf("events %+v", ev)
	}
	var again seriesView
	_, raw = r.do(root, "PATCH", "/api/series/s1", `{"name":"The Renamed","description":"About"}`)
	if err := json.Unmarshal(raw, &again); err != nil || again.UpdatedAt != got.UpdatedAt || len(r.takeEvents()) != 0 {
		t.Fatalf("no-op changed state: %+v %v", again, err)
	}
	_, raw = r.do(root, "PATCH", "/api/series/s1", `{"description":""}`)
	if err := json.Unmarshal(raw, &again); err != nil || again.Description == nil || *again.Description != "" || again.Name == nil || *again.Name != "The Renamed" {
		t.Fatalf("description %+v %v", again, err)
	}
}

func TestSeriesList(t *testing.T) {
	r := newRig(t)
	list := func(user string, q string) seriesResults {
		var out seriesResults
		r.get(users()[user], "/api/libraries/l1/series?"+q, &out)
		return out
	}
	if got := list("root", "sort=numBooks&desc=1").ids(); !slices.Equal(got, []string{"s2", "s1"}) {
		t.Errorf("numBooks desc %v", got)
	}
	if got := list("root", "sort=name").ids(); !slices.Equal(got, []string{"s1", "s2"}) {
		t.Errorf("name %v", got)
	}
	// s1 b1 10s + b2 20s; s2 b4 30 + b5 0 + b3 5.
	if l := list("root", "sort=totalDuration&desc=1"); !slices.Equal(l.ids(), []string{"s2", "s1"}) || l.Results[0].TotalDuration != 35 {
		t.Errorf("totalDuration %+v", l)
	}
	if got := list("root", "sort=name&limit=1&page=1"); !slices.Equal(got.ids(), []string{"s2"}) || got.Total != 2 {
		t.Errorf("page %+v", got)
	}
	// Books in sequence order: s2 is b4 #1, b5 #2.5, b3 #3.
	l := list("root", "filter=genres."+b64("fiction"))
	if !slices.Equal(l.ids(), []string{"s1", "s2"}) || len(l.Results[1].Books) != 3 || l.Results[1].Books[0].ID != "i4" || l.Results[1].Books[2].ID != "i3" {
		t.Errorf("genres %+v", l)
	}
	if got := list("root", "filter=genres."+b64("horror")).ids(); !slices.Equal(got, []string{"s2"}) {
		t.Errorf("horror %v", got)
	}
	// The restricted user sees b1 (red) only: s1 with that one book.
	if l := list("restricted", ""); !slices.Equal(l.ids(), []string{"s1"}) || len(l.Results[0].Books) != 1 {
		t.Errorf("restricted %+v", l)
	}
	if _, err := r.d.Exec(t.Context(), `INSERT INTO feeds (id, entityType, entityId, feedURL, createdAt, updatedAt) VALUES ('fs2','series','s2','https://example.test/rss',?,?)`, old, old); err != nil {
		t.Fatal(err)
	}
	if l := list("root", "include=rssfeed&sort=name"); l.Results[1].RSSFeed == nil || l.Results[1].RSSFeed.FeedURL != "https://example.test/rss" || l.Results[0].RSSFeed != nil {
		t.Errorf("include=rssfeed %+v", l)
	}
	// Progress filters (the root user finished b2 and b5, started b1 and b3 (ebook)): upstream's
	// "finished" keeps series whose books are all finished, "not-started" those with no started book.
	for filter, want := range map[string][]string{
		"not-finished": {"s1", "s2"}, "in-progress": {"s1", "s2"}, "finished": nil, "not-started": nil,
	} {
		if got := list("root", "filter=progress."+b64(filter)).ids(); !slices.Equal(got, append([]string{}, want...)) && !(len(got) == 0 && len(want) == 0) {
			t.Errorf("progress %s: %v, want %v", filter, got, want)
		}
	}
	// A listener who finished everything of s1 and started nothing else.
	if _, err := r.d.Exec(t.Context(), `UPDATE mediaProgresses SET isFinished=1 WHERE userId=? AND mediaItemId IN ('b1')`, rootID); err != nil {
		t.Fatal(err)
	}
	if got := list("root", "filter=progress."+b64("finished")).ids(); !slices.Equal(got, []string{"s1"}) {
		t.Errorf("finished %v, want s1", got)
	}
}

func TestSeriesListDescPreservesCreationOrderOnTies(t *testing.T) {
	r := newRig(t)
	s := seeder{t, r.d}
	// Add two 1-book series to l1 after s1 (2 books) and s2 (3 books).
	s.series("s-alpha", "Oracle Subseries Alpha", "Oracle Subseries Alpha", "l1", old)
	s.series("s-beta", "Oracle Subseries Beta", "Oracle Subseries Beta", "l1", old)
	s.linkSeries("b6", "s-alpha", "1")
	s.linkSeries("b6", "s-beta", "2")

	var out seriesResults
	r.get(users()["root"], "/api/libraries/l1/series?sort=numBooks&desc=1", &out)
	// s2 (3), s1 (2), then s-alpha (1) before s-beta (1) in rowid ASC order.
	if want := []string{"s2", "s1", "s-alpha", "s-beta"}; !slices.Equal(out.ids(), want) {
		t.Fatalf("numBooks desc = %v, want %v", out.ids(), want)
	}
	// Also verify lastBookUpdated and random sort keys execute cleanly.
	r.get(users()["root"], "/api/libraries/l1/series?sort=lastBookUpdated&desc=1", &out)
	if len(out.ids()) != 4 {
		t.Errorf("lastBookUpdated count = %d", len(out.ids()))
	}
	r.get(users()["root"], "/api/libraries/l1/series?sort=random", &out)
	if len(out.ids()) != 4 {
		t.Errorf("random count = %d", len(out.ids()))
	}
}

func TestSeriesBooksUseTheMinifiedBookShape(t *testing.T) {
	r, root := newRig(t), users()["root"]
	var page struct {
		Results []struct {
			Books []map[string]any `json:"books"`
		} `json:"results"`
	}
	r.get(root, "/api/libraries/l1/series?sort=name", &page)
	media := page.Results[0].Books[0]["media"].(map[string]any)
	for _, key := range []string{"audioFiles", "chapters", "ebookFile", "tracks", "libraryItemId", "ebookFormat"} {
		if _, ok := media[key]; ok {
			t.Errorf("minified media has %q", key)
		}
	}
	metadata := media["metadata"].(map[string]any)
	for _, key := range []string{"titleIgnorePrefix", "authorName", "authorNameLF", "narratorName", "seriesName", "genres", "description"} {
		if _, ok := metadata[key]; !ok {
			t.Errorf("minified metadata lacks %q", key)
		}
	}
	if _, ok := metadata["descriptionPlain"]; ok {
		t.Error("minified metadata has descriptionPlain")
	}
}

func TestSeriesRenameInvalidatesFilterData(t *testing.T) {
	r, root := newRig(t), users()["root"]
	hasSeries := func(name string) bool {
		data, err := r.filters.Get(t.Context(), r.d, "l1", "book")
		testassert.NoError(t, err)
		return slices.ContainsFunc(data.Series, func(n filterdata.Named) bool { return n.Name == name })
	}
	if !hasSeries("Alpha Saga") || hasSeries("Renamed Saga") { // also fills the cache
		t.Fatal("unexpected series menu before the rename")
	}
	if code := r.status(root, "PATCH", "/api/series/s1", `{"name":"Renamed Saga"}`); code != 200 {
		t.Fatalf("PATCH: %d", code)
	}
	if !hasSeries("Renamed Saga") || hasSeries("Alpha Saga") {
		t.Error("the filter menu still shows the old series name")
	}
}

func TestSeriesListAggregationsAndHideSingleBook(t *testing.T) {
	r := newRig(t)
	s := seeder{t, r.d}
	// Add a 0-book series (s-empty) and two 1-book series (s-one1, s-one2) in l1,
	// plus a multi-book series in another library (l3) to verify library scoping.
	s.series("s-empty", "Empty Series", "Empty Series", "l1", "2024-01-03T00:00:00Z")
	s.series("s-one1", "One Book A", "One Book A", "l1", "2024-01-04T00:00:00Z")
	s.series("s-one2", "One Book B", "One Book B", "l1", "2024-01-02T00:00:00Z")
	s.linkSeries("b6", "s-one1", "1")
	s.linkSeries("b1", "s-one2", "1")

	s.series("s-other-lib", "Other Lib Series", "Other Lib Series", "l3", old)
	s.book(bookRow{id: "b-other", title: "Other", titleIgnore: "Other", duration: 999, narrators: "[]", audio: "[]", ebook: "null", tags: "[]", genres: "[]", files: "[]", created: rcn, lib: "l3", folder: "fl3", itemID: "i-other", mtimeDay: 1})
	s.linkSeries("b-other", "s-other-lib", "1")

	list := func(q string) seriesResults {
		var out seriesResults
		r.get(users()["root"], "/api/libraries/l1/series?"+q, &out)
		return out
	}

	// Empty series has 0 books and 0 duration (not NULL):
	// numBooks ASC: s-empty (0), s-one1 (1), s-one2 (1) [tie in rowid ASC], s1 (2), s2 (3).
	if got := list("sort=numBooks").ids(); !slices.Equal(got, []string{"s-empty", "s-one1", "s-one2", "s1", "s2"}) {
		t.Fatalf("numBooks asc = %v", got)
	}
	// numBooks DESC: s2 (3), s1 (2), s-one1 (1), s-one2 (1) [tie in rowid ASC], s-empty (0).
	if got := list("sort=numBooks&desc=1").ids(); !slices.Equal(got, []string{"s2", "s1", "s-one1", "s-one2", "s-empty"}) {
		t.Fatalf("numBooks desc = %v", got)
	}
	// totalDuration ASC: s-empty (0), s-one2 (10), s-one1 (15), s1 (30), s2 (35).
	if got := list("sort=totalDuration").ids(); !slices.Equal(got, []string{"s-empty", "s-one2", "s-one1", "s1", "s2"}) {
		t.Fatalf("totalDuration asc = %v", got)
	}
	// lastBookAdded ASC: NULL (s-empty) comes first in SQLite ASC.
	if got := list("sort=lastBookAdded").ids(); got[0] != "s-empty" || len(got) != 5 {
		t.Fatalf("lastBookAdded asc = %v", got)
	}
	// lastBookAdded DESC: NULL (s-empty) comes last in SQLite DESC.
	if got := list("sort=lastBookAdded&desc=1").ids(); got[len(got)-1] != "s-empty" || len(got) != 5 {
		t.Fatalf("lastBookAdded desc = %v", got)
	}
	// addedAt sorts by series.createdAt: s-one1 (Jan 4), s-empty (Jan 3), s-one2 (Jan 2), s1/s2 (Jan 1, rowid ASC).
	if got := list("sort=addedAt&desc=1").ids(); !slices.Equal(got, []string{"s-one1", "s-empty", "s-one2", "s1", "s2"}) {
		t.Fatalf("addedAt desc = %v", got)
	}

	// HideSingleBookSeries filters out 0-book and 1-book series across all sort modes.
	s.exec(`UPDATE libraries SET settings = '{"hideSingleBookSeries":true}' WHERE id = 'l1'`)
	for _, q := range []string{"sort=name", "sort=numBooks&desc=1", "sort=totalDuration&desc=1", "sort=lastBookAdded&desc=1"} {
		out := list(q)
		if out.Total != 2 || len(out.ids()) != 2 {
			t.Fatalf("hideSingleBookSeries (%s): total=%d ids=%v", q, out.Total, out.ids())
		}
	}
}

func TestSubseriesPageScopingAndIncludes(t *testing.T) {
	r := subseriesRig(t)
	s := seeder{t, r.d}
	// Seed a second book library with a book linked to lib1's series "mega", plus a podcast library.
	s.ins("libraries", "id", "lib2", "name", "Lib2", "displayOrder", 1, "mediaType", "book", "provider", "google", "settings", "{}", "extraData", "{}", "createdAt", old, "updatedAt", old)
	s.ins("libraryFolders", "id", "f2", "path", "/books2", "libraryId", "lib2", "createdAt", old, "updatedAt", old)
	s.book(bookRow{id: "Z", itemID: "liZ", title: "Zeta", titleIgnore: "Zeta", duration: 10, narrators: "[]", audio: "[]", ebook: "null", tags: "[]", genres: "[]", size: 10, files: "[]", created: old, lib: "lib2", folder: "f2", mtimeDay: 1})
	s.linkSeries("Z", "mega", "4")

	s.ins("libraries", "id", "pod1", "name", "Pods", "displayOrder", 2, "mediaType", "podcast", "provider", "itunes", "settings", "{}", "extraData", "{}", "createdAt", old, "updatedAt", old)
	s.ins("libraryFolders", "id", "fp1", "path", "/pods", "libraryId", "pod1", "createdAt", old, "updatedAt", old)
	s.podcast("p1", "pip1", "pod1", "fp1", "Pod One", "[]", 0, old, 1)

	// Attach an open feed on liA and an active share on A (the collapsed entry) and C.
	s.ins("feeds", "id", "feed-liA", "entityType", "libraryItem", "entityId", "liA", "feedURL", "/feed/liA", "title", "A", "preventIndexing", 0, "createdAt", old, "updatedAt", old)
	s.ins("mediaItemShares", "id", "share-C", "mediaItemType", "book", "mediaItemId", "C", "slug", "c-share", "isDownloadable", 1, "createdAt", old, "updatedAt", old)

	type page struct {
		MediaType string `json:"mediaType"`
		Total     int    `json:"total"`
		Results   []struct {
			ID      string `json:"id"`
			RSSFeed *struct {
				ID string `json:"id"`
			} `json:"rssFeed"`
			MediaItemShare *struct {
				ID string `json:"id"`
			} `json:"mediaItemShare"`
		} `json:"results"`
	}

	// Library scoping: liZ (from lib2) must not appear in lib1's subseries page,
	// and include=rssfeed,share attaches feeds and (for admins) shares.
	var p page
	r.get(users()["root"], "/api/libraries/lib1/items?minified=1&collapseseries=1&include=rssfeed,share&filter=series."+b64("mega"), &p)
	if p.Total != 3 || len(p.Results) != 3 {
		t.Fatalf("lib1 subseries total=%d len=%d", p.Total, len(p.Results))
	}
	for _, res := range p.Results {
		if res.ID == "liZ" {
			t.Fatalf("subseriesPage leaked book from lib2")
		}
		if res.ID == "liA" && (res.RSSFeed == nil || res.RSSFeed.ID != "feed-liA") {
			t.Fatalf("liA missing rssFeed: %+v", res)
		}
		if res.ID == "liC" && (res.MediaItemShare == nil || res.MediaItemShare.ID != "share-C") {
			t.Fatalf("liC missing mediaItemShare for admin: %+v", res)
		}
	}

	// Non-admin reader receives rssFeed but not mediaItemShare.
	var readerPage page
	r.get(users()["reader"], "/api/libraries/lib1/items?minified=1&collapseseries=1&include=rssfeed,share&filter=series."+b64("mega"), &readerPage)
	if readerPage.Results[0].RSSFeed == nil || readerPage.Results[1].MediaItemShare != nil {
		t.Fatalf("reader includes = %+v", readerPage.Results)
	}

	// Podcast library must not dispatch to subseriesPage even with filter=series.<b64>&collapseseries=1.
	var podPage page
	r.get(users()["root"], "/api/libraries/pod1/items?collapseseries=1&filter=series."+b64("mega"), &podPage)
	if podPage.MediaType != "podcast" || podPage.Total != 1 || len(podPage.Results) != 1 || podPage.Results[0].ID != "pip1" {
		t.Fatalf("podcast items with series filter = %+v, want podcast pip1", podPage)
	}
}
