package library

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"monstrobook/internal/db"
	"monstrobook/internal/httpx"
)

// CompactStats is the summary stats included on GET /api/libraries?include=stats
// (libraryItemsBookFilters.getBookLibraryStats and getPodcastLibraryStats).
type CompactStats struct {
	TotalSize     int64   `json:"totalSize" db:"size"`
	TotalDuration float64 `json:"totalDuration" db:"duration"`
	NumAudioFiles int64   `json:"numAudioFiles" db:"tracks"`
	TotalItems    int64   `json:"totalItems" db:"items"`
}

// Stats is the stats of a podcast library; BookStats adds the authors.
type Stats struct {
	TotalGenres     int           `json:"totalGenres"`
	GenresWithCount []genreCount  `json:"genresWithCount"`
	TotalItems      int64         `json:"totalItems"`
	LongestItems    []longestItem `json:"longestItems"`
	LargestItems    []largestItem `json:"largestItems"`
	TotalSize       int64         `json:"totalSize"`
	TotalDuration   float64       `json:"totalDuration"`
	NumAudioTracks  int64         `json:"numAudioTracks"`
}

// BookStats is the stats of a book library.
type BookStats struct {
	TotalAuthors     int64         `json:"totalAuthors"`
	AuthorsWithCount []authorCount `json:"authorsWithCount"`
	Stats
}

type genreCount struct {
	Genre string `json:"genre" db:"genre"`
	Count int64  `json:"count" db:"count"`
}

type authorCount struct {
	ID    string `json:"id" db:"id"`
	Name  string `json:"name" db:"name"`
	Count int64  `json:"count" db:"count"`
}

type longestItem struct {
	ID       string   `json:"id" db:"id"`
	Title    *string  `json:"title" db:"title"`
	Duration *float64 `json:"duration" db:"duration"`
}

type largestItem struct {
	ID    string  `json:"id" db:"id"`
	Title *string `json:"title" db:"title"`
	Size  *int64  `json:"size" db:"size"`
}

// stats is GET /api/libraries/{id}/stats.
func (h *Handler) stats(w http.ResponseWriter, r *http.Request, scope Scope) error {
	stats, err := h.statsOf(r.Context(), scope.ID, db.Val(scope.MediaType))
	if err != nil {
		return httpx.Internal("database read failed", err)
	}
	return httpx.JSON(w, r, stats)
}

// compactStatsOf returns the summary totals for GET /api/libraries?include=stats.
// The size of a podcast library sums the library items alone, not the items
// joined to their episodes (libraryItemsPodcastFilters.js:566-580).
func (h *Handler) compactStatsOf(ctx context.Context, id, mediaType string) (CompactStats, error) {
	var total CompactStats
	switch mediaType {
	case "book":
		if err := h.db.Get(ctx, &total, `SELECT COALESCE(SUM(li.size),0) AS size, COALESCE(SUM(b.duration),0) AS duration, COALESCE(SUM(json_array_length(b.audioFiles)),0) AS tracks, COUNT(*) AS items FROM libraryItems li JOIN books b ON b.id=li.mediaId WHERE li.libraryId = ?`, id); err != nil {
			return total, err
		}
	case "podcast":
		if err := h.db.Get(ctx, &total, `SELECT COALESCE(SUM(json_extract(pe.audioFile,'$.duration')),0) AS duration, COUNT(pe.id) AS tracks, COUNT(DISTINCT li.id) AS items, (SELECT COALESCE(SUM(size),0) FROM libraryItems WHERE mediaType='podcast' AND libraryId = ?) AS size FROM libraryItems li, podcasts p LEFT OUTER JOIN podcastEpisodes pe ON pe.podcastId=p.id WHERE p.id=li.mediaId AND li.libraryId = ?`, id, id); err != nil {
			return total, err
		}
	default:
		return total, fmt.Errorf("unsupported library media type %q", mediaType)
	}
	return total, nil
}

// statsOf is the aggregate payload of a library of the given media type
// (libraryItemsBookFilters.getBookLibraryStats and the podcast counterpart).
func (h *Handler) statsOf(ctx context.Context, id, mediaType string) (any, error) {
	if mediaType == "book" {
		return h.bookStatsOf(ctx, id)
	}
	total, err := h.compactStatsOf(ctx, id, mediaType)
	if err != nil {
		return nil, err
	}
	const durationExpr = "(SELECT SUM(json_extract(pe.audioFile,'$.duration')) FROM podcastEpisodes pe WHERE pe.podcastId=m.id)"
	stats := Stats{TotalItems: total.TotalItems, TotalSize: total.TotalSize, TotalDuration: total.TotalDuration, NumAudioTracks: total.NumAudioFiles}
	if stats.GenresWithCount, err = selectAll[genreCount](ctx, h.db, `SELECT j.value AS genre, COUNT(*) AS count FROM podcasts m JOIN libraryItems li ON li.mediaId=m.id, json_each(m.genres) j WHERE li.libraryId = ? AND json_valid(m.genres) GROUP BY j.value ORDER BY count DESC`, id); err != nil {
		return nil, err
	}
	stats.TotalGenres = len(stats.GenresWithCount)
	if stats.LongestItems, err = selectAll[longestItem](ctx, h.db, `SELECT li.id AS id, m.title AS title, `+durationExpr+` AS duration FROM podcasts m JOIN libraryItems li ON li.mediaId=m.id WHERE li.libraryId = ? ORDER BY duration DESC LIMIT 10`, id); err != nil {
		return nil, err
	}
	if stats.LargestItems, err = selectAll[largestItem](ctx, h.db, `SELECT li.id AS id, m.title AS title, li.size AS size FROM libraryItems li JOIN podcasts m ON m.id=li.mediaId WHERE li.libraryId = ? ORDER BY li.size DESC LIMIT 10`, id); err != nil {
		return nil, err
	}
	return stats, nil
}

const bookStatsChunkSize = 250

type bookStatsRow struct {
	ID         string   `db:"id"`
	Title      *string  `db:"title"`
	Size       *int64   `db:"size"`
	Duration   *float64 `db:"duration"`
	AudioFiles []byte   `db:"audioFiles"`
	Genres     *string  `db:"genres"`
}

// bookStatsOf computes BookStats in a chunked scan over the library's books so
// large libraries do not walk books' JSON overflow pages four separate times or
// hold all audioFiles JSON blobs in memory at once. Queries run outside db.Tx
// so read-only stats use the WAL read pool instead of blocking the sole writer.
func (h *Handler) bookStatsOf(ctx context.Context, id string) (BookStats, error) {
	var (
		stats       = Stats{GenresWithCount: []genreCount{}}
		genreCounts = map[string]int64{}
		longest     = make([]longestItem, 0, 10)
		largest     = make([]largestItem, 0, 10)
		books       BookStats
	)

	rowids, err := selectAll[int64](ctx, h.db, `SELECT li.rowid FROM libraryItems li WHERE li.libraryId = ?`, id)
	if err != nil {
		return BookStats{}, err
	}
	slices.Sort(rowids)

	for chunk := range slices.Chunk(rowids, bookStatsChunkSize) {
		var rows []bookStatsRow
		if err := h.db.Select(ctx, &rows, `SELECT li.id AS id, b.title AS title, li.size AS size, b.duration AS duration,
			b.audioFiles AS audioFiles, b.genres AS genres
			FROM libraryItems li JOIN books b ON b.id = li.mediaId
			WHERE li.rowid IN (?) ORDER BY li.rowid`, chunk); err != nil {
			return BookStats{}, err
		}
		stats.TotalItems += int64(len(rows))
		for _, r := range rows {
			stats.TotalSize += db.Val(r.Size)
			stats.NumAudioTracks += int64(countJSONArray(r.AudioFiles))
			longest = insertTopN(longest, 10, longestItem{ID: r.ID, Title: r.Title, Duration: r.Duration}, cmpLongest)
			largest = insertTopN(largest, 10, largestItem{ID: r.ID, Title: r.Title, Size: r.Size}, cmpLargest)
			addBookGenres(genreCounts, r.Genres)
		}
	}

	// Sum duration in SQLite (via idx_monstro_books_duration_id) so float
	// rounding matches SQLite's SUM() bit-for-bit.
	if err := h.db.Get(ctx, &stats.TotalDuration, `SELECT COALESCE(SUM(b.duration), 0) FROM libraryItems li JOIN books b ON b.id = li.mediaId WHERE li.libraryId = ?`, id); err != nil {
		return BookStats{}, err
	}

	if err := h.db.Get(ctx, &books.TotalAuthors, `SELECT COUNT(*) FROM authors WHERE libraryId = ?`, id); err != nil {
		return BookStats{}, err
	}
	// authorFilters.getAuthorsWithCount: grouped by author, so ties keep group order.
	books.AuthorsWithCount, err = selectAll[authorCount](ctx, h.db, `SELECT ba.authorId AS id, a.name AS name, COUNT(ba.authorId) AS count FROM bookAuthors ba INNER JOIN authors a ON a.id=ba.authorId AND a.libraryId = ? GROUP BY ba.authorId, a.id ORDER BY count DESC LIMIT 10`, id)
	if err != nil {
		return BookStats{}, err
	}

	for g, c := range genreCounts {
		stats.GenresWithCount = append(stats.GenresWithCount, genreCount{Genre: g, Count: c})
	}
	slices.SortFunc(stats.GenresWithCount, func(a, b genreCount) int {
		if c := cmp.Compare(b.Count, a.Count); c != 0 {
			return c
		}
		return cmp.Compare(a.Genre, b.Genre)
	})
	stats.TotalGenres = len(stats.GenresWithCount)
	stats.LongestItems = longest
	stats.LargestItems = largest

	books.Stats = stats
	return books, nil
}

// insertTopN maintains the top n elements in ascending order of less (where <0
// means better), preserving arrival order on ties (matching SortStableFunc).
func insertTopN[T any](top []T, n int, item T, less func(a, b T) int) []T {
	if len(top) == n && less(item, top[n-1]) >= 0 {
		return top
	}
	pos := len(top)
	for pos > 0 && less(item, top[pos-1]) < 0 {
		pos--
	}
	if len(top) < n {
		top = append(top, item)
	}
	copy(top[pos+1:], top[pos:])
	top[pos] = item
	return top
}

func cmpLongest(a, b longestItem) int {
	switch {
	case a.Duration == nil && b.Duration == nil:
		return 0
	case a.Duration == nil:
		return 1
	case b.Duration == nil:
		return -1
	default:
		return cmp.Compare(*b.Duration, *a.Duration)
	}
}

func cmpLargest(a, b largestItem) int {
	switch {
	case a.Size == nil && b.Size == nil:
		return 0
	case a.Size == nil:
		return 1
	case b.Size == nil:
		return -1
	default:
		return cmp.Compare(*b.Size, *a.Size)
	}
}

func addBookGenres(counts map[string]int64, genres *string) {
	if genres == nil || *genres == "" {
		return
	}
	b := []byte(*genres)
	var gs []string
	if err := json.Unmarshal(b, &gs); err == nil {
		for _, g := range gs {
			counts[g]++
		}
		return
	}
	var raw []any
	if err := json.Unmarshal(b, &raw); err == nil {
		for _, v := range raw {
			if v != nil {
				counts[fmt.Sprint(v)]++
			}
		}
	}
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// countJSONArray counts top-level elements of a JSON array without allocating.
// Returns 0 for nil, empty, non-array, empty array, or malformed JSON.
func countJSONArray(raw []byte) int {
	n := len(raw)
	i := 0
	for i < n && isJSONSpace(raw[i]) {
		i++
	}
	if i >= n || raw[i] != '[' {
		return 0
	}
	i++
	for i < n && isJSONSpace(raw[i]) {
		i++
	}
	if i >= n || raw[i] == ']' {
		return 0
	}

	depth := 1
	var stack uint64 // bit (depth-1): 1 for '{', 0 for '['
	count := 0
	expectElem := true

	for i < n {
		c := raw[i]
		switch {
		case isJSONSpace(c):
			i++
		case c == '"':
			if depth == 1 {
				if !expectElem {
					return 0
				}
				count++
				expectElem = false
			}
			i++
			for i < n {
				if raw[i] == '\\' {
					i += 2
					continue
				}
				if raw[i] == '"' {
					break
				}
				i++
			}
			if i >= n {
				return 0
			}
			i++
		case c == '{' || c == '[':
			if depth == 1 {
				if !expectElem {
					return 0
				}
				count++
				expectElem = false
			}
			if depth < 64 {
				if c == '{' {
					stack |= 1 << depth
				} else {
					stack &^= 1 << depth
				}
			}
			depth++
			i++
		case c == '}':
			if depth <= 1 || (depth <= 64 && stack&(1<<(depth-1)) == 0) {
				return 0
			}
			depth--
			i++
		case c == ']':
			if depth <= 64 && stack&(1<<(depth-1)) != 0 {
				return 0
			}
			depth--
			i++
			if depth == 0 {
				if expectElem {
					return 0
				}
				for i < n && isJSONSpace(raw[i]) {
					i++
				}
				if i != n {
					return 0
				}
				return count
			}
		case c == ',':
			if depth == 1 {
				if expectElem {
					return 0
				}
				expectElem = true
			}
			i++
		case c == ':':
			if depth == 1 {
				return 0
			}
			i++
		default:
			if depth == 1 {
				if !expectElem {
					return 0
				}
				count++
				expectElem = false
			}
			for i < n && !isJSONSpace(raw[i]) && raw[i] != ',' && raw[i] != ']' && raw[i] != '}' && raw[i] != '[' && raw[i] != '{' && raw[i] != '"' && raw[i] != ':' {
				i++
			}
		}
	}
	return 0
}
