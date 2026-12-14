package browse

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"monstrobook/internal/author"
	"monstrobook/internal/db"
	"monstrobook/internal/httpx"
	"monstrobook/internal/item"
	"monstrobook/internal/library"
)

// itemHit and episodeHit are the library items of a search response.
type itemHit struct {
	LibraryItem item.Expanded `json:"libraryItem"`
}

type seriesHit struct {
	Series seriesView  `json:"series"`
	Books  []item.Full `json:"books"`
}

// tagCount, genreCount and narratorCount are the counted values of a search;
// the first two count items, narrators count books.
type valueCount struct {
	Name     string `json:"name" db:"name"`
	NumItems int64  `json:"numItems" db:"numItems"`
}

type narratorCount struct {
	Name     string `json:"name"`
	NumBooks int64  `json:"numBooks"`
}

type bookSearch struct {
	Book      []itemHit       `json:"book"`
	Narrators []narratorCount `json:"narrators"`
	Tags      []valueCount    `json:"tags"`
	Genres    []valueCount    `json:"genres"`
	Series    []seriesHit     `json:"series"`
	Authors   []author.View   `json:"authors"`
}

type podcastSearch struct {
	Podcast  []itemHit    `json:"podcast"`
	Tags     []valueCount `json:"tags"`
	Genres   []valueCount `json:"genres"`
	Episodes []itemHit    `json:"episodes"`
}

// search is GET /api/libraries/{id}/search (libraryItemsBookFilters.search,
// libraryItemsPodcastFilters.search).
func (h *Handler) search(w http.ResponseWriter, r *http.Request, s library.Scope) error {
	ctx := r.Context()
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		return httpx.BadRequest(`Invalid request. Query param "q" must be a string`)
	}
	limit := cmp.Or(s.Limit, 12) // `req.query.limit || 12` (LibraryController.js:964)
	table, err := s.MediaTable()
	if err != nil {
		return err
	}
	pattern := "%" + query + "%"
	perm, permArgs := s.User.MediaClause("b")
	match := `lower(b.title) LIKE lower(?) OR lower(b.subtitle) LIKE lower(?) OR lower(b.asin) LIKE lower(?) OR lower(b.isbn) LIKE lower(?)`
	if s.Podcast() {
		match = `lower(b.title) LIKE lower(?) OR lower(b.author) LIKE lower(?) OR lower(b.itunesId) LIKE lower(?) OR lower(b.itunesArtistId) LIKE lower(?)`
	}
	var ids []string
	err = h.db.Select(ctx, &ids, `SELECT li.id FROM libraryItems li JOIN `+table+` b ON b.id=li.mediaId WHERE li.libraryId=? AND (`+match+`)`+perm+` LIMIT ?`,
		append(append([]any{s.Library.ID, pattern, pattern, pattern, pattern}, permArgs...), limit)...)
	if err != nil {
		return httpx.Internal("database read failed", err)
	}
	// Podcasts are sent without their episodes: Expanded of an item loaded
	// without them has none, and numEpisodes and size 0.
	loaded, err := item.Load(ctx, h.db, ids, item.Options{})
	if err != nil {
		return httpx.Internal("database read failed", err)
	}
	prefixes := h.settings.Server().SortingPrefixes
	hits := make([]itemHit, len(loaded))
	for i, it := range loaded {
		hits[i] = itemHit{it.Expanded(prefixes)}
	}
	if s.Podcast() {
		tags, err := h.valueCounts(ctx, s.Library.ID, table, "tags", pattern, limit)
		if err != nil {
			return httpx.Internal("database read failed", err)
		}
		genres, err := h.valueCounts(ctx, s.Library.ID, table, "genres", pattern, limit)
		if err != nil {
			return httpx.Internal("database read failed", err)
		}
		episodes, err := h.searchEpisodes(ctx, s, pattern, perm, permArgs, limit, prefixes)
		if err != nil {
			return httpx.Internal("database read failed", err)
		}
		return httpx.JSON(w, r, podcastSearch{hits, tags, genres, episodes})
	}
	tags, genres, narrators, err := h.bookValueCounts(ctx, s.Library.ID, pattern, limit)
	if err != nil {
		return httpx.Internal("database read failed", err)
	}
	out := bookSearch{Book: hits, Tags: tags, Genres: genres, Narrators: narrators}
	if out.Authors, err = h.searchAuthors(ctx, s.Library.ID, pattern, limit); err != nil {
		return httpx.Internal("database read failed", err)
	}
	if out.Series, err = h.searchSeries(ctx, s, pattern, limit, prefixes); err != nil {
		return httpx.Internal("database read failed", err)
	}
	return httpx.JSON(w, r, out)
}

// bookValueCounts counts matching tags, genres, and narrators in one pre-filtered
// pass over the library's books instead of three full json_each table scans.
// Like upstream it ignores the user's content permissions.
func (h *Handler) bookValueCounts(ctx context.Context, libraryID, pattern string, limit int) ([]valueCount, []valueCount, []narratorCount, error) {
	var rows []struct {
		Tags      *string `db:"tags"`
		Genres    *string `db:"genres"`
		Narrators *string `db:"narrators"`
	}
	err := h.db.Select(ctx, &rows, `SELECT b.tags, b.genres, b.narrators FROM books b JOIN libraryItems li ON li.mediaId = b.id
		WHERE li.libraryId = ? AND (lower(b.tags) LIKE lower(?) OR lower(b.genres) LIKE lower(?) OR lower(b.narrators) LIKE lower(?))`,
		libraryID, pattern, pattern, pattern)
	if err != nil {
		return nil, nil, nil, err
	}
	pat := asciiLower(pattern)
	tagMap, genreMap, narratorMap := map[string]int64{}, map[string]int64{}, map[string]int64{}
	for _, r := range rows {
		countJSONMatches(tagMap, r.Tags, pat)
		countJSONMatches(genreMap, r.Genres, pat)
		countJSONMatches(narratorMap, r.Narrators, pat)
	}
	tags := topValueCounts(tagMap, limit)
	genres := topValueCounts(genreMap, limit)
	rawNarrators := topValueCounts(narratorMap, limit)
	narrators := make([]narratorCount, len(rawNarrators))
	for i, c := range rawNarrators {
		narrators[i] = narratorCount{Name: c.Name, NumBooks: c.NumItems}
	}
	return tags, genres, narrators, nil
}

func countJSONMatches(dst map[string]int64, raw *string, lowerPattern string) {
	if raw == nil || *raw == "" || *raw == "[]" {
		return
	}
	var ss []string
	if err := json.Unmarshal([]byte(*raw), &ss); err == nil {
		for _, s := range ss {
			if sqlLikeASCII(asciiLower(s), lowerPattern) {
				dst[s]++
			}
		}
		return
	}
	var vals []any
	if err := json.Unmarshal([]byte(*raw), &vals); err != nil {
		return // malformed JSON list is treated as empty
	}
	for _, v := range vals {
		if v == nil {
			continue
		}
		s := fmt.Sprint(v)
		if sqlLikeASCII(asciiLower(s), lowerPattern) {
			dst[s]++
		}
	}
}

func topValueCounts(counts map[string]int64, limit int) []valueCount {
	out := make([]valueCount, 0, len(counts))
	for name, n := range counts {
		out = append(out, valueCount{Name: name, NumItems: n})
	}
	slices.SortFunc(out, func(a, b valueCount) int {
		if c := cmp.Compare(b.NumItems, a.NumItems); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func asciiLower(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			if b.Len() == 0 {
				b.Grow(len(s))
				b.WriteString(s[:i])
			}
			b.WriteByte(c + ('a' - 'A'))
		} else if b.Len() > 0 {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return s
	}
	return b.String()
}

// sqlLikeASCII matches s against a SQLite LIKE pattern (% and _ wildcards),
// where both s and pat are already ASCII-lowercased.
func sqlLikeASCII(s, pat string) bool {
	sr, pr := []rune(s), []rune(pat)
	si, pi, starP, starS := 0, 0, -1, 0
	for si < len(sr) {
		if pi < len(pr) && (pr[pi] == '_' || pr[pi] == sr[si]) {
			si++
			pi++
		} else if pi < len(pr) && pr[pi] == '%' {
			starP = pi
			starS = si
			pi++
		} else if starP != -1 {
			pi = starP + 1
			starS++
			si = starS
		} else {
			return false
		}
	}
	for pi < len(pr) && pr[pi] == '%' {
		pi++
	}
	return pi == len(pr)
}

// valueCounts counts the values of a JSON array column (tags, genres) of a
// podcast library that contain the pattern, most common first. Like upstream
// it ignores the user's content permissions.
func (h *Handler) valueCounts(ctx context.Context, libraryID, table, column, pattern string, limit int) ([]valueCount, error) {
	rows := []valueCount{}
	err := h.db.Select(ctx, &rows, `SELECT j.value AS name, COUNT(*) AS numItems FROM `+table+` b JOIN libraryItems li ON li.mediaId=b.id, json_each(b.`+column+`) j
		WHERE li.libraryId=? AND json_valid(b.`+column+`) AND lower(b.`+column+`) LIKE lower(?) AND lower(CAST(j.value AS TEXT)) LIKE lower(?) GROUP BY j.value ORDER BY COUNT(*) DESC LIMIT ?`, libraryID, pattern, pattern, limit)
	return rows, err
}

func (h *Handler) searchAuthors(ctx context.Context, libraryID, pattern string, limit int) ([]author.View, error) {
	var rows []struct {
		db.Author
		NumBooks int `db:"numBooks"`
	}
	err := h.db.Select(ctx, &rows, `SELECT authors.*, (SELECT COUNT(*) FROM bookAuthors ba WHERE ba.authorId=authors.id) AS numBooks
		FROM authors WHERE libraryId=? AND lower(name) LIKE lower(?) LIMIT ?`, libraryID, pattern, limit)
	out := make([]author.View, len(rows))
	for i, row := range rows {
		out[i] = authorView(row.Author, row.NumBooks)
	}
	return out, err
}

// searchSeries finds series by name; each carries its visible books as full
// items with authors and series emptied. Series without visible books are
// dropped after the limit.
func (h *Handler) searchSeries(ctx context.Context, s library.Scope, pattern string, limit int, prefixes []string) ([]seriesHit, error) {
	var found []db.Series
	if err := h.db.Select(ctx, &found, `SELECT * FROM series WHERE libraryId=? AND lower(name) LIKE lower(?) LIMIT ?`, s.Library.ID, pattern, limit); err != nil {
		return nil, err
	}
	out := []seriesHit{}
	if len(found) == 0 {
		return out, nil
	}
	ids := make([]string, len(found))
	for i, series := range found {
		ids[i] = series.ID
	}
	linked, err := h.seriesBooks(ctx, s.User, orderLinked, ids)
	if err != nil {
		return nil, err
	}
	itemIDs := make([]string, len(linked))
	for i, b := range linked {
		itemIDs[i] = b.ItemID
	}
	loaded, err := item.Load(ctx, h.db, itemIDs, item.Options{})
	if err != nil {
		return nil, err
	}
	books := make(map[string]item.Full, len(loaded))
	for _, it := range loaded {
		full := it.Full()
		media, ok := full.Media.(item.BookFull)
		if !ok {
			continue
		}
		media.Metadata.Authors, media.Metadata.Series = []item.Author{}, []item.SeriesRef{}
		full.Media = media
		books[it.ID] = full
	}
	for _, series := range found {
		hit := seriesHit{Series: newSeriesView(series, prefixes), Books: []item.Full{}}
		for _, b := range linked {
			if b.SeriesID == series.ID {
				if book, ok := books[b.ItemID]; ok {
					hit.Books = append(hit.Books, book)
				}
			}
		}
		if len(hit.Books) > 0 {
			out = append(out, hit)
		}
	}
	return out, nil
}

// searchEpisodes finds episodes by title: each hit is its podcast (without
// episodes) with the expanded episode as recentEpisode.
func (h *Handler) searchEpisodes(ctx context.Context, s library.Scope, pattern, perm string, permArgs []any, limit int, prefixes []string) ([]itemHit, error) {
	var found []struct {
		ItemID    string `db:"itemId"`
		EpisodeID string `db:"episodeId"`
	}
	err := h.db.Select(ctx, &found, `SELECT li.id AS itemId, e.id AS episodeId FROM podcastEpisodes e JOIN podcasts b ON b.id=e.podcastId
		JOIN libraryItems li ON li.mediaId=b.id AND li.mediaType='podcast' WHERE li.libraryId=? AND lower(e.title) LIKE lower(?)`+perm+` ORDER BY e.rowid LIMIT ?`,
		append(append([]any{s.Library.ID, pattern}, permArgs...), limit)...)
	if err != nil {
		return nil, err
	}
	itemIDs, episodeIDs := make([]string, len(found)), make([]string, len(found))
	for i, f := range found {
		itemIDs[i], episodeIDs[i] = f.ItemID, f.EpisodeID
	}
	loaded, err := item.Load(ctx, h.db, itemIDs, item.Options{Episodes: true, EpisodeIDs: episodeIDs})
	if err != nil {
		return nil, err
	}
	byID := make(map[string]item.Item, len(loaded))
	for _, it := range loaded {
		byID[it.ID] = it
	}
	out := make([]itemHit, 0, len(found))
	for _, f := range found {
		it, ok := byID[f.ItemID]
		if !ok || it.Podcast == nil {
			continue
		}
		hit := it.Expanded(prefixes)
		hit.RecentEpisode = item.JSONNull
		for _, episode := range it.Podcast.Episodes {
			if episode.ID == f.EpisodeID {
				hit.RecentEpisode = episode.Expanded(it.ID)
			}
		}
		if media, ok := hit.Media.(item.PodcastExpanded); ok {
			media.Episodes, media.NumEpisodes, media.Size = []item.EpisodeExpanded{}, 0, 0
			hit.Media = media
		}
		out = append(out, itemHit{hit})
	}
	return out, nil
}
