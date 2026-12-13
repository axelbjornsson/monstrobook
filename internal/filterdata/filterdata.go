// Package filterdata computes and caches the library filter menus that
// GET /api/libraries/{id}/filterdata and ?include=filterdata return.
//
// A document is rebuilt from the database on the first Get after an
// Invalidate, so writers only say that a library changed and never patch the
// menus. Menus are sorted case-insensitively.
package filterdata

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"monstrobook/internal/db"
)

// TTL is how long a document is served without an Invalidate. It is a backstop
// for the writers that still do not invalidate: POST /api/items/{id}/scan
// (scan.RescanItem), the ebook status route and the library file delete route
// of internal/item, which can change isMissing and so numIssues.
const TTL = 30 * time.Minute

// Named is an author or series menu entry.
type Named struct {
	ID   string `json:"id" db:"id"`
	Name string `json:"name" db:"name"`
}

// Data is one library's filter data. Every list is non-nil so it encodes as [].
// The counts and NumIssues are those of the moment LoadedAt (Unix ms) names.
type Data struct {
	Authors          []Named  `json:"authors"`
	Genres           []string `json:"genres"`
	Tags             []string `json:"tags"`
	Series           []Named  `json:"series"`
	Narrators        []string `json:"narrators"`
	Languages        []string `json:"languages"`
	Publishers       []string `json:"publishers"`
	PublishedDecades []string `json:"publishedDecades"`
	BookCount        int      `json:"bookCount"`
	AuthorCount      int      `json:"authorCount"`
	SeriesCount      int      `json:"seriesCount"`
	PodcastCount     int      `json:"podcastCount"`
	NumIssues        int      `json:"numIssues"`
	LoadedAt         int64    `json:"loadedAt"`
}

// Cache holds the document of each library. The zero value is ready to use; a
// nil *Cache ignores Invalidate.
//
// Each pending channel identifies one library rebuild. Invalidate removes it
// so a stale rebuild cannot publish its result or displace its successor.
type Cache struct {
	mu      sync.Mutex
	libs    map[string]Data
	pending map[string]chan struct{}
}

// NewCache returns an empty cache.
func NewCache() *Cache { return &Cache{} }

// Invalidate drops the document of libraryID, or of every library when it is
// empty. The next Get recomputes it.
func (c *Cache) Invalidate(libraryID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if libraryID == "" {
		clear(c.libs)
		for _, done := range c.pending {
			close(done)
		}
		clear(c.pending)
		return
	}
	delete(c.libs, libraryID)
	if done := c.pending[libraryID]; done != nil {
		delete(c.pending, libraryID)
		close(done)
	}
}

// Get returns the library's document, computing it when it is not cached. The
// result is a deep copy the caller may modify. mediaType is "book" or "podcast".
func (c *Cache) Get(ctx context.Context, d *db.DB, libraryID, mediaType string) (Data, error) {
	for {
		c.mu.Lock()
		if data, ok := c.libs[libraryID]; ok && time.Since(time.UnixMilli(data.LoadedAt)) < TTL {
			c.mu.Unlock()
			return data.clone(), nil
		}
		if done := c.pending[libraryID]; done != nil {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return Data{}, ctx.Err()
			case <-done:
				// Recheck the cache. A canceled or invalidated rebuild leaves a miss.
				continue
			}
		}
		if c.pending == nil {
			c.pending = make(map[string]chan struct{})
		}
		done := make(chan struct{})
		c.pending[libraryID] = done
		c.mu.Unlock()

		data, err := compute(ctx, d, libraryID, mediaType)
		c.mu.Lock()
		if c.pending[libraryID] == done {
			if err == nil {
				if c.libs == nil {
					c.libs = map[string]Data{}
				}
				c.libs[libraryID] = data
			}
			delete(c.pending, libraryID)
			close(done)
		}
		c.mu.Unlock()
		return data.clone(), err
	}
}

func (d Data) clone() Data {
	d.Authors, d.Series = slices.Clone(d.Authors), slices.Clone(d.Series)
	for _, list := range []*[]string{&d.Genres, &d.Tags, &d.Narrators, &d.Languages, &d.Publishers, &d.PublishedDecades} {
		*list = slices.Clone(*list)
	}
	return d
}

// compute builds the document in a single scan of the library's media rows.
// A malformed JSON list column counts as empty; a missing series name shows as
// "No Title".
func compute(ctx context.Context, d *db.DB, libraryID, mediaType string) (Data, error) {
	data := Data{LoadedAt: time.Now().UnixMilli(), Authors: []Named{}, Series: []Named{}}
	genres := map[string]struct{}{}
	tags := map[string]struct{}{}
	narrators := map[string]struct{}{}
	publishers := map[string]struct{}{}
	languages := map[string]struct{}{}
	decades := map[string]struct{}{}

	switch mediaType {
	case "book":
		var rows []struct {
			IsMissing     *bool   `db:"isMissing"`
			IsInvalid     *bool   `db:"isInvalid"`
			Genres        *string `db:"genres"`
			Tags          *string `db:"tags"`
			Narrators     *string `db:"narrators"`
			Publisher     *string `db:"publisher"`
			Language      *string `db:"language"`
			PublishedYear *string `db:"publishedYear"`
		}
		if err := d.Select(ctx, &rows, `SELECT li.isMissing, li.isInvalid, m.genres, m.tags, m.narrators, m.publisher, m.language, m.publishedYear
			FROM books m JOIN libraryItems li ON li.mediaId = m.id WHERE li.libraryId = ?`, libraryID); err != nil {
			return Data{}, fmt.Errorf("filter data: scan books: %w", err)
		}
		data.BookCount = len(rows)
		for _, r := range rows {
			if db.Val(r.IsMissing) || db.Val(r.IsInvalid) {
				data.NumIssues++
			}
			addJSONStrings(genres, r.Genres)
			addJSONStrings(tags, r.Tags)
			addJSONStrings(narrators, r.Narrators)
			if v := db.Val(r.Publisher); v != "" {
				publishers[v] = struct{}{}
			}
			if v := db.Val(r.Language); v != "" {
				languages[v] = struct{}{}
			}
			if dec, ok := parseDecade(db.Val(r.PublishedYear)); ok {
				decades[dec] = struct{}{}
			}
		}
	case "podcast":
		var rows []struct {
			IsMissing *bool   `db:"isMissing"`
			IsInvalid *bool   `db:"isInvalid"`
			Genres    *string `db:"genres"`
			Tags      *string `db:"tags"`
			Language  *string `db:"language"`
		}
		if err := d.Select(ctx, &rows, `SELECT li.isMissing, li.isInvalid, m.genres, m.tags, m.language
			FROM podcasts m JOIN libraryItems li ON li.mediaId = m.id WHERE li.libraryId = ?`, libraryID); err != nil {
			return Data{}, fmt.Errorf("filter data: scan podcasts: %w", err)
		}
		data.PodcastCount = len(rows)
		for _, r := range rows {
			if db.Val(r.IsMissing) || db.Val(r.IsInvalid) {
				data.NumIssues++
			}
			addJSONStrings(genres, r.Genres)
			addJSONStrings(tags, r.Tags)
			if v := db.Val(r.Language); v != "" {
				languages[v] = struct{}{}
			}
		}
	default:
		return Data{}, fmt.Errorf("filter data: unsupported media type %q", mediaType)
	}

	data.Genres, data.Tags, data.Languages = sortedKeys(genres), sortedKeys(tags), sortedKeys(languages)
	data.Narrators, data.Publishers, data.PublishedDecades = sortedKeys(narrators), sortedKeys(publishers), sortedKeys(decades)
	if mediaType == "podcast" {
		return data, nil
	}
	var err error
	if data.Authors, err = named(ctx, d, `SELECT id, COALESCE(name, '') AS name FROM authors WHERE libraryId = ?`, libraryID); err != nil {
		return Data{}, err
	}
	if data.Series, err = named(ctx, d, `SELECT id, COALESCE(NULLIF(name, ''), 'No Title') AS name FROM series WHERE libraryId = ?`, libraryID); err != nil {
		return Data{}, err
	}
	data.AuthorCount, data.SeriesCount = len(data.Authors), len(data.Series)
	return data, nil
}

// addJSONStrings adds every JSON string element of raw (when it is a valid JSON
// array) into dst. Malformed JSON or non-string elements are ignored.
func addJSONStrings(dst map[string]struct{}, raw *string) {
	if raw == nil || *raw == "" || *raw == "[]" {
		return
	}
	var ss []string
	if err := json.Unmarshal([]byte(*raw), &ss); err == nil {
		for _, s := range ss {
			dst[s] = struct{}{}
		}
		return
	}
	var anyVals []any
	if err := json.Unmarshal([]byte(*raw), &anyVals); err != nil {
		return // malformed JSON list is treated as empty
	}
	for _, v := range anyVals {
		if s, ok := v.(string); ok {
			dst[s] = struct{}{}
		}
	}
}

// parseDecade converts a digits-only year in 1..2999 into its decade string.
func parseDecade(year string) (string, bool) {
	if year == "" {
		return "", false
	}
	for i := 0; i < len(year); i++ {
		if year[i] < '0' || year[i] > '9' {
			return "", false
		}
	}
	n, err := strconv.Atoi(year)
	if err != nil || n < 1 || n > 2999 {
		return "", false
	}
	return strconv.Itoa(n / 10 * 10), true
}

func sortedKeys(set map[string]struct{}) []string {
	if len(set) == 0 {
		return []string{}
	}
	type keyed struct {
		lower string
		orig  string
	}
	items := make([]keyed, 0, len(set))
	for k := range set {
		items = append(items, keyed{lower: strings.ToLower(k), orig: k})
	}
	slices.SortFunc(items, func(a, b keyed) int {
		return cmp.Or(cmp.Compare(a.lower, b.lower), cmp.Compare(a.orig, b.orig))
	})
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.orig
	}
	return out
}

// named reads id/name entries of the library's authors or series, sorted.
func named(ctx context.Context, d *db.DB, query, libraryID string) ([]Named, error) {
	out := []Named{}
	if err := d.Select(ctx, &out, query, libraryID); err != nil {
		return nil, fmt.Errorf("filter data: %w", err)
	}
	if len(out) <= 1 {
		return out, nil
	}
	type keyedNamed struct {
		lower string
		entry Named
	}
	items := make([]keyedNamed, len(out))
	for i, e := range out {
		items[i] = keyedNamed{lower: strings.ToLower(e.Name), entry: e}
	}
	slices.SortFunc(items, func(a, b keyedNamed) int {
		return cmp.Or(cmp.Compare(a.lower, b.lower), cmp.Compare(a.entry.Name, b.entry.Name), cmp.Compare(a.entry.ID, b.entry.ID))
	})
	for i, it := range items {
		out[i] = it.entry
	}
	return out, nil
}
