package item

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"monstrobook/internal/db"
	"monstrobook/internal/media"
)

// chunkSize bounds the length of an IN list (SQLite limits bound variables).
const chunkSize = 500

// Options selects the optional associations Load reads.
type Options struct {
	// Episodes loads Podcast.Episodes (createdAt ascending). List pages leave
	// it unset.
	Episodes bool
	// EpisodeIDs, when set together with Episodes, limits the episodes loaded
	// to these ids (a shelf needs only the episodes it shows).
	EpisodeIDs []string
	// Minified skips unmarshaling libraryFiles, chapters, and the full
	// audioFiles objects, counting files and chapters during row scanning and
	// decoding only the audio fields needed for counts and size.
	Minified bool
}

const (
	// CAST(... AS TEXT) on DATETIME columns bypasses modernc.org/sqlite's
	// multi-layout time.Parse fallback (which allocates time.ParseError on
	// every Sequelize timestamp) and lets db.Time.Scan parse the text directly.
	minifiedItemColumns = `id, ino, path, relPath, mediaId, mediaType, isFile, isMissing, isInvalid, ` +
		`CAST(mtime AS TEXT) AS mtime, CAST(ctime AS TEXT) AS ctime, CAST(birthtime AS TEXT) AS birthtime, ` +
		`size, CAST(lastScan AS TEXT) AS lastScan, lastScanVersion, extraData, ` +
		`title, titleIgnorePrefix, authorNamesFirstLast, authorNamesLastFirst, ` +
		`CAST(createdAt AS TEXT) AS createdAt, CAST(updatedAt AS TEXT) AS updatedAt, libraryId, libraryFolderId, ` +
		`libraryFiles AS numFiles`

	minifiedBookColumns = `id, title, titleIgnorePrefix, subtitle, publishedYear, publishedDate, publisher, ` +
		`description, isbn, asin, language, explicit, abridged, coverPath, duration, ` +
		`narrators, ebookFile, tags, genres, ` +
		`CAST(createdAt AS TEXT) AS createdAt, CAST(updatedAt AS TEXT) AS updatedAt, ` +
		`chapters AS numChapters, audioFiles AS rawAudioFiles`
)

// Load reads items with their media in a fixed number of queries (items, books,
// authors, series, podcasts and, with opt.Episodes, episodes; each IN list
// chunked at 500). The result follows ids, duplicates included. Unknown ids
// and items whose media row is missing are omitted.
func Load(ctx context.Context, d *db.DB, ids []string, opt Options) ([]Item, error) {
	unique := slices.Compact(slices.Sorted(slices.Values(ids)))
	rows, err := loadItemRows(ctx, d, unique, opt.Minified)
	if err != nil {
		return nil, fmt.Errorf("load library items: %w", err)
	}
	byID := make(map[string]*Item, len(rows))
	var bookIDs, podcastIDs []string
	for i := range rows {
		row := &rows[i]
		byID[row.ID] = row
		switch db.Val(row.MediaType) {
		case "book":
			bookIDs = append(bookIDs, db.Val(row.MediaID))
		case "podcast":
			podcastIDs = append(podcastIDs, db.Val(row.MediaID))
		}
	}
	books, err := loadBooks(ctx, d, bookIDs, opt.Minified)
	if err != nil {
		return nil, err
	}
	podcasts, err := loadPodcasts(ctx, d, podcastIDs, opt)
	if err != nil {
		return nil, err
	}
	out := make([]Item, 0, len(ids))
	for _, id := range ids {
		found, ok := byID[id]
		if !ok {
			continue
		}
		it := *found
		switch db.Val(it.MediaType) {
		case "book":
			it.Book = books[db.Val(it.MediaID)]
		case "podcast":
			it.Podcast = podcasts[db.Val(it.MediaID)]
		}
		if it.Book != nil || it.Podcast != nil {
			out = append(out, it)
		}
	}
	return out, nil
}

// Get loads one item; it returns sql.ErrNoRows when the item or its media row
// is missing.
func Get(ctx context.Context, d *db.DB, id string, opt Options) (*Item, error) {
	items, err := Load(ctx, d, []string{id}, opt)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, sql.ErrNoRows
	}
	return &items[0], nil
}

// forChunks calls fn with ids in groups of 500, as SQLite limits bound variables.
func forChunks(ids []string, fn func(chunk []string) error) error {
	for chunk := range slices.Chunk(ids, chunkSize) {
		if err := fn(chunk); err != nil {
			return err
		}
	}
	return nil
}

// selectIn runs query (whose single placeholder is `IN (?)`) over ids in
// chunks of 500 and appends the rows; suffix is appended to the statement.
func selectIn[T any](ctx context.Context, d *db.DB, query, suffix string, ids []string) ([]T, error) {
	// Most queries return one row per ID. Let sqlx fill the unused tail
	// directly. For one-to-many queries append also handles a grown slice.
	out := make([]T, 0, len(ids))
	err := forChunks(ids, func(chunk []string) error {
		rows := out[len(out):]
		if err := d.Select(ctx, &rows, query+suffix, chunk); err != nil {
			return err
		}
		out = append(out, rows...)
		return nil
	})
	if len(out) == 0 {
		return nil, err
	}
	return out, err
}

// execIn runs query (whose single placeholder is `IN (?)`) over ids in chunks of 500.
func execIn(ctx context.Context, d *db.DB, query string, ids []string) error {
	return forChunks(ids, func(chunk []string) error {
		_, err := d.Exec(ctx, query, chunk)
		return err
	})
}

func getRow[T any](ctx context.Context, d *db.DB, table, id string) (T, error) {
	var row T
	err := d.Get(ctx, &row, `SELECT * FROM `+table+` WHERE id = ?`, id)
	return row, err
}

func nonNil[T any](s *[]T) {
	if *s == nil {
		*s = []T{}
	}
}

// normalizeItem makes the item row's slices non-nil and derives each library
// file's fileType from its extension (LibraryFile.js:42-49).
func normalizeItem(row *db.LibraryItem) {
	if row.LibraryFiles.V == nil {
		row.LibraryFiles.V = []db.LibraryFile{}
	}
	for i := range row.LibraryFiles.V {
		file := &row.LibraryFiles.V[i]
		file.FileType = media.KindOf("." + strings.TrimPrefix(file.Metadata.Ext, "."))
	}
}

func loadItemRows(ctx context.Context, d *db.DB, ids []string, minified bool) ([]Item, error) {
	if !minified {
		rows, err := selectIn[db.LibraryItem](ctx, d, `SELECT * FROM libraryItems WHERE id IN (?)`, "", ids)
		if err != nil {
			return nil, err
		}
		items := make([]Item, len(rows))
		for i := range rows {
			normalizeItem(&rows[i])
			items[i] = Item{LibraryItem: rows[i]}
		}
		return items, nil
	}
	type minifiedItemRow struct {
		db.LibraryItem
		NumFiles arrayCount `db:"numFiles"`
	}
	rows, err := selectIn[minifiedItemRow](ctx, d, `SELECT `+minifiedItemColumns+` FROM libraryItems WHERE id IN (?)`, "", ids)
	if err != nil {
		return nil, err
	}
	items := make([]Item, len(rows))
	for i := range rows {
		row := &rows[i]
		normalizeItem(&row.LibraryItem)
		items[i] = Item{
			LibraryItem: row.LibraryItem,
			numFiles:    int(row.NumFiles),
			hasNumFiles: true,
		}
	}
	return items, nil
}

func loadBookRows(ctx context.Context, d *db.DB, ids []string, minified bool) (map[string]*Book, error) {
	books := make(map[string]*Book, len(ids))
	if !minified {
		rows, err := selectIn[db.Book](ctx, d, `SELECT * FROM books WHERE id IN (?)`, "", ids)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			normalizeBook(&row)
			books[row.ID] = &Book{Book: row, Authors: []Author{}, Series: []SeriesRef{}}
		}
		return books, nil
	}
	type minifiedBookRow struct {
		db.Book
		NumChapters arrayCount `db:"numChapters"`
		AudioCounts bookCounts `db:"rawAudioFiles"`
	}
	rows, err := selectIn[minifiedBookRow](ctx, d, `SELECT `+minifiedBookColumns+` FROM books WHERE id IN (?)`, "", ids)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		row := &rows[i]
		normalizeBook(&row.Book)
		c := row.AudioCounts
		c.NumChapters = int(row.NumChapters)
		books[row.ID] = &Book{Book: row.Book, Authors: []Author{}, Series: []SeriesRef{}, minifiedCounts: &c}
	}
	return books, nil
}

type minifiedAudioFile struct {
	Exclude  bool `json:"exclude"`
	Metadata struct {
		Size int64 `json:"size"`
	} `json:"metadata"`
}

// Scan decodes the audioFiles JSON column during row scanning so batches never
// retain all raw JSON blobs in memory at once or copy driver strings to []byte.
func (c *bookCounts) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*c = bookCounts{}
	case string:
		*c = bookAudioCountsString(v)
	case []byte:
		*c = bookAudioCounts(v)
	default:
		return fmt.Errorf("unexpected audioFiles type %T", v)
	}
	return nil
}

func bookAudioCountsString(raw string) bookCounts {
	raw = trimJSONSpace(raw)
	if len(raw) == 0 || raw == "[]" {
		return bookCounts{}
	}
	// Small single-file audioFiles blobs cost less to copy than allocating a
	// 512-byte json.Decoder + strings.Reader; larger multi-track blobs stream.
	if len(raw) <= 1024 {
		return bookAudioCounts([]byte(raw))
	}
	var files []minifiedAudioFile
	dec := json.NewDecoder(strings.NewReader(raw))
	if err := dec.Decode(&files); err != nil {
		return bookCounts{} // malformed audioFiles read as empty, matching db.JSON.Scan
	}
	if _, err := dec.Token(); err != io.EOF {
		return bookCounts{}
	}
	return summarizeAudioFiles(files)
}

func bookAudioCounts(raw []byte) bookCounts {
	raw = trimJSONSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("[]")) {
		return bookCounts{}
	}
	var files []minifiedAudioFile
	if err := json.Unmarshal(raw, &files); err != nil {
		return bookCounts{} // malformed audioFiles read as empty, matching db.JSON.Scan
	}
	return summarizeAudioFiles(files)
}

func summarizeAudioFiles(files []minifiedAudioFile) bookCounts {
	var counts bookCounts
	counts.NumAudioFiles = len(files)
	for _, f := range files {
		counts.AudioSize += f.Metadata.Size
		if !f.Exclude {
			counts.NumTracks++
		}
	}
	return counts
}

// arrayCount scans the driver's JSON immediately so a batch retains only
// the count, without copying each TEXT value into a second byte slice.
type arrayCount int

func (n *arrayCount) Scan(src any) error {
	switch v := src.(type) {
	case string:
		*n = arrayCount(countJSONArray(v))
	case []byte:
		*n = arrayCount(countJSONArray(v))
	case nil:
		*n = 0
	default:
		return fmt.Errorf("unexpected array type %T", v)
	}
	return nil
}

func trimJSONSpace[T string | []byte](b T) T {
	start := 0
	for start < len(b) && isJSONSpace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isJSONSpace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// countJSONArray counts the top-level elements of a JSON array without
// allocating. It returns 0 for nil, empty, non-array, empty array, or
// malformed JSON.
func countJSONArray[T string | []byte](raw T) int {
	raw = trimJSONSpace(raw)
	if len(raw) < 2 || raw[0] != '[' || raw[len(raw)-1] != ']' {
		return 0
	}
	var (
		count     int
		depth     = 1
		inString  bool
		hasElem   bool
		inScalar  bool
		hasScalar bool
		needValue bool
		closers   uint64 // bitmask for depth 2..65: 1 expects '}', 0 expects ']'
	)
	for i := 1; i < len(raw); i++ {
		c := raw[i]
		if inString {
			switch c {
			case '\\':
				i++ // skip escaped byte; if at end of slice, loop exits with inString == true
			case '"':
				inString = false
			}
			continue
		}
		if isJSONSpace(c) {
			inScalar = false
			continue
		}
		if depth == 1 {
			switch c {
			case ']':
				if needValue || i != len(raw)-1 || (hasScalar && !json.Valid([]byte(raw))) {
					return 0
				}
				return count
			case ',':
				if !hasElem {
					return 0
				}
				hasElem = false
				inScalar = false
				needValue = true
			case '{', '[':
				if hasElem {
					return 0
				}
				hasElem = true
				inScalar = false
				needValue = false
				count++
				if depth <= 64 {
					closers <<= 1
					if c == '{' {
						closers |= 1
					}
				}
				depth++
			case '}':
				return 0
			case '"':
				if hasElem {
					return 0
				}
				hasElem = true
				inScalar = false
				needValue = false
				count++
				inString = true
			default:
				if !hasElem {
					hasElem = true
					inScalar = true
					hasScalar = true
					needValue = false
					count++
				} else if !inScalar {
					return 0
				}
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			if depth <= 64 {
				closers <<= 1
				if c == '{' {
					closers |= 1
				}
			}
			depth++
		case '}', ']':
			if depth <= 65 {
				wantBrace := (closers & 1) == 1
				if (c == '}') != wantBrace {
					return 0
				}
				closers >>= 1
			}
			depth--
		}
	}
	return 0
}

func loadBooks(ctx context.Context, d *db.DB, ids []string, minified bool) (map[string]*Book, error) {
	books, err := loadBookRows(ctx, d, ids, minified)
	if err != nil {
		return nil, fmt.Errorf("load books: %w", err)
	}
	authors, err := selectIn[struct {
		BookID string  `db:"bookId"`
		ID     string  `db:"id"`
		Name   *string `db:"name"`
	}](ctx, d, `SELECT ba.bookId AS bookId, a.id AS id, a.name AS name FROM authors a JOIN bookAuthors ba ON ba.authorId = a.id WHERE ba.bookId IN (?)`,
		` ORDER BY ba.bookId, ba.createdAt ASC, ba.rowid`, slices.Collect(maps.Keys(books)))
	if err != nil {
		return nil, fmt.Errorf("load book authors: %w", err)
	}
	for _, row := range authors {
		books[row.BookID].Authors = append(books[row.BookID].Authors, Author{ID: row.ID, Name: db.Val(row.Name)})
	}
	series, err := selectIn[struct {
		BookID   string  `db:"bookId"`
		ID       string  `db:"id"`
		Name     *string `db:"name"`
		Sequence *string `db:"sequence"`
	}](ctx, d, `SELECT bs.bookId AS bookId, s.id AS id, s.name AS name, bs.sequence AS sequence FROM series s JOIN bookSeries bs ON bs.seriesId = s.id WHERE bs.bookId IN (?)`,
		` ORDER BY bs.bookId, bs.createdAt ASC, bs.rowid`, slices.Collect(maps.Keys(books)))
	if err != nil {
		return nil, fmt.Errorf("load book series: %w", err)
	}
	for _, row := range series {
		books[row.BookID].Series = append(books[row.BookID].Series, SeriesRef{ID: row.ID, Name: db.Val(row.Name), Sequence: row.Sequence})
	}
	return books, nil
}

func normalizeBook(row *db.Book) {
	nonNil(&row.Narrators.V)
	nonNil(&row.Tags.V)
	nonNil(&row.Genres.V)
	nonNil(&row.Chapters.V)
	nonNil(&row.AudioFiles.V)
	for i := range row.AudioFiles.V {
		normalizeAudio(&row.AudioFiles.V[i])
	}
}

func normalizeAudio(file *db.AudioFile) {
	if file.Chapters == nil {
		file.Chapters = []db.Chapter{}
	}
}

func loadPodcasts(ctx context.Context, d *db.DB, ids []string, opt Options) (map[string]*Podcast, error) {
	podcasts := make(map[string]*Podcast, len(ids))
	rows, err := selectIn[db.Podcast](ctx, d, `SELECT * FROM podcasts WHERE id IN (?)`, "", ids)
	if err != nil {
		return nil, fmt.Errorf("load podcasts: %w", err)
	}
	for _, row := range rows {
		nonNil(&row.Tags.V)
		nonNil(&row.Genres.V)
		podcasts[row.ID] = &Podcast{Podcast: row}
		if opt.Episodes {
			podcasts[row.ID].Episodes = []Episode{}
		}
	}
	if !opt.Episodes || len(podcasts) == 0 {
		return podcasts, nil
	}
	where, keyList := `podcastId`, slices.Collect(maps.Keys(podcasts))
	if opt.EpisodeIDs != nil {
		where, keyList = `id`, opt.EpisodeIDs
	}
	episodes, err := selectIn[db.PodcastEpisode](ctx, d, `SELECT * FROM podcastEpisodes WHERE `+where+` IN (?)`, ` ORDER BY podcastId, createdAt ASC, rowid`, keyList)
	if err != nil {
		return nil, fmt.Errorf("load podcast episodes: %w", err)
	}
	for _, row := range episodes {
		if row.Chapters.V == nil {
			row.Chapters.V = []db.Chapter{}
		}
		normalizeAudio(&row.AudioFile.V)
		if p := podcasts[db.Val(row.PodcastID)]; p != nil {
			p.Episodes = append(p.Episodes, Episode{row})
		}
	}
	return podcasts, nil
}
