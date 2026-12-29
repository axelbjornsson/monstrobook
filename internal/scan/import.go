package scan

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"monstrobook/internal/db"
	"monstrobook/internal/ids"
	"monstrobook/internal/item"
	"monstrobook/internal/media"
	"monstrobook/internal/text"
	"monstrobook/internal/version"
)

// outcome is what importing one item did.
type outcome struct {
	id             string
	added, updated bool
	links          item.ScanLinks
}

// plan is everything known about one item before it is written.
type plan struct {
	lib   library
	c     *candidate
	old   *db.LibraryItem // nil: a new item
	force bool
	now   db.Time

	itemID, mediaID, rel string
	diff                 fileDiff
	book                 db.Book             // the stored book of an existing item
	episodes             []db.PodcastEpisode // the stored episodes of an existing podcast
	audio                []db.AudioFile      // probed or kept entries
	ebook                *db.EbookFile
	md                   bookMeta
	title, author        string
	series               []SeriesEntry
	authors              []string

	ino                     string
	mtime, ctime, birthtime db.Time
	duration                float64
	size                    int64
	chapters                []db.Chapter
	cover                   string

	skip         bool // nothing to store: a new book without audio, or no inode
	rescanMedia  bool // the media row is rewritten and its links redone
	writeItem    bool // the libraryItems row of an existing item is rewritten
	itemChanged  bool
	coverChanged bool
	missing      bool
	updated      bool
}

// importItem stores what one candidate folder holds: it gathers and plans,
// writes in one transaction and announces. old is the stored item it rescans.
func (s *Scanner) importItem(ctx context.Context, lib library, c *candidate, old *db.LibraryItem, force bool) (outcome, error) {
	p, err := s.gather(ctx, lib, c, old, force)
	if err != nil || p.skip {
		return outcome{}, err
	}
	if lib.mediaType == "book" && p.rescanMedia && p.cover == "" {
		if extracted := s.extractEmbeddedCover(ctx, p); extracted != "" {
			p.cover = extracted
			p.coverChanged = p.cover != db.Val(p.book.CoverPath)
			p.updated = p.updated || p.coverChanged
		}
	}
	out := outcome{id: p.itemID, added: old == nil, updated: p.updated}
	var removal item.EpisodeRemoval
	var bookChanged bool
	err = s.db.Tx(ctx, func(ctx context.Context) error {
		var err error
		if lib.mediaType == "podcast" {
			removal, err = s.savePodcast(ctx, p)
		} else {
			out.links, bookChanged, err = s.saveBook(ctx, p)
		}
		if err != nil {
			return err
		}
		return s.saveItem(ctx, p)
	})
	if err != nil {
		return outcome{}, err
	}
	if old != nil {
		out.updated = out.updated || bookChanged
	}
	removal.Announce(ctx, s.items)
	if lib.mediaType == "book" && (old == nil || out.updated) {
		if err := s.WriteMetadata(ctx, p.itemID); err != nil {
			slog.Warn("writing metadata.json failed", "item", p.itemID, "error", err)
		}
	}
	out.links.Announce(s.items)
	return out, nil
}

// gather reads the disk and the stored rows into a plan.
func (s *Scanner) gather(ctx context.Context, lib library, c *candidate, old *db.LibraryItem, force bool) (*plan, error) {
	p := &plan{lib: lib, c: c, old: old, force: force, now: db.Now(), itemID: ids.Must(), mediaID: ids.Must()}
	rel, _ := filepath.Rel(db.Val(c.folder.Path), c.path)
	p.rel = filepath.ToSlash(rel)
	podcast := lib.mediaType == "podcast"
	var stored []db.LibraryFile
	var prior []db.AudioFile
	if old != nil {
		p.itemID = old.ID
		if id := db.Val(old.MediaID); id != "" {
			p.mediaID = id
		}
		stored = old.LibraryFiles.V
		var err error
		if podcast {
			err = s.db.Select(ctx, &p.episodes, `SELECT * FROM podcastEpisodes WHERE podcastId = ? ORDER BY "index"`, p.mediaID)
			for _, ep := range p.episodes {
				prior = append(prior, ep.AudioFile.V)
			}
		} else {
			if err = s.db.Get(ctx, &p.book, `SELECT * FROM books WHERE id = ?`, p.mediaID); errors.Is(err, sql.ErrNoRows) {
				err = nil
			}
			prior = p.book.AudioFiles.V
		}
		if err != nil {
			return nil, err
		}
	}
	p.diff = diffFiles(stored, c.files(), p.now.Millis())
	if err := s.probe(ctx, p, prior); err != nil {
		return nil, err
	}
	if podcast {
		p.title = filepath.Base(c.path)
	} else {
		s.resolve(p)
	}
	newest := db.Time{Time: newestModTime(c.files()).UTC()}
	p.mtime, p.ctime, p.birthtime = newest, newest, newest
	if c.info != nil {
		p.ino = inode(c.info)
		p.mtime, p.ctime, p.birthtime = statDBTimes(c.path, c.info)
	}
	if p.ino == "" && len(c.media) > 0 {
		p.ino = inode(c.media[0].info)
	}
	s.decide(p)
	return p, nil
}

func newestModTime(files []fileEntry) time.Time {
	var newest time.Time
	for _, f := range files {
		if f.info.ModTime().After(newest) {
			newest = f.info.ModTime()
		}
	}
	return newest
}

// probe builds the audio entries: an unchanged file keeps its stored entry, a
// rescanned one keeps addedAt, updatedAt and manuallyVerified of the old entry,
// and a file without an audio stream is dropped. Non-audio media files (such as
// ebooks) are handled separately by reconcileEbook and are never sent to ffprobe.
func (s *Scanner) probe(ctx context.Context, p *plan, prior []db.AudioFile) error {
	audioFiles := make([]fileEntry, 0, len(p.c.media))
	for _, f := range p.c.media {
		if media.IsAudio(filepath.Ext(f.path)) {
			audioFiles = append(audioFiles, f)
		}
	}
	want := make([]keyed, len(audioFiles))
	for i, f := range audioFiles {
		want[i] = keyed{f.path, []string{inode(f.info)}}
	}
	have := make([]keyed, len(prior))
	for i, a := range prior {
		have[i] = keyed{a.Metadata.Path, []string{a.Ino}}
	}
	paired := pair(want, have)
	touched := p.diff.touched()
	p.audio = make([]db.AudioFile, 0, len(audioFiles))
	for i, f := range audioFiles {
		if err := ctx.Err(); err != nil {
			return err
		}
		var before *db.AudioFile
		if paired[i] >= 0 {
			before = &prior[paired[i]]
			if !touched[f.path] {
				p.audio = append(p.audio, *before)
				continue
			}
		}
		entry, err := probeAudio(ctx, newLibraryFile(f))
		if err != nil {
			slog.Warn("skipping file: ffprobe failed", "path", f.path, "error", err)
			continue
		}
		if entry == nil {
			continue
		}
		if before != nil {
			entry.AddedAt, entry.UpdatedAt, entry.ManuallyVerified = before.AddedAt, before.UpdatedAt, before.ManuallyVerified
		}
		p.audio = append(p.audio, *entry)
	}
	return nil
}

// resolve merges the metadata sources by the library's precedence. When
// "folderStructure" is absent from precedence, the folder title remains a
// fallback so every book has a title.
func (s *Scanner) resolve(p *plan) {
	c, lib := p.c, p.lib
	fm := folderMeta(c.path, db.Val(c.folder.Path), c.isFile, lib.parseSubtitle)
	var m bookMeta
	var tags db.AudioMetaTags
	if len(p.audio) > 0 {
		tags = p.audio[0].MetaTags
	}
	fallback := ""
	if p.old != nil && s.cfg.MetadataPath != "" {
		fallback = filepath.Join(s.cfg.Dirs().Items, p.itemID, "metadata.json")
	}
	for _, source := range lib.precedence {
		switch source {
		case "folderStructure":
			m.overlay(fm)
		case "audioMetatags":
			if len(c.media) > 0 {
				m.applyTags(tags)
			}
		default:
			readSidecars(source, c.other, fallback, &m)
		}
	}
	p.md = m
	p.title = cmpOrString(m.Title, fm.Title)
	p.author = strings.Join(m.Authors, ", ")
	p.authors = append([]string(nil), m.Authors...)
	p.series = append([]SeriesEntry(nil), m.Series...)
}

// decide derives what to write. Media is rescanned only for forced scans,
// library file changes or a path change (LibraryScanner.js:200).
func (s *Scanner) decide(p *plan) {
	lib, old := p.lib, p.old
	podcast := lib.mediaType == "podcast"
	if p.ino == "" {
		p.skip = true
		return
	}
	if old == nil {
		p.rescanMedia = true
	} else {
		pathChanged := db.Val(old.Path) != p.c.path || db.Val(old.RelPath) != p.rel
		p.rescanMedia = p.force || p.diff.changed() || pathChanged
		statChanged := old.Mtime.Millis() != p.mtime.Millis() || old.Ctime.Millis() != p.ctime.Millis() || old.Birthtime.Millis() != p.birthtime.Millis()
		p.itemChanged = p.diff.changed() || statChanged || pathChanged || db.Val(old.Ino) != p.ino || db.Val(old.MediaType) != lib.mediaType || bool(old.IsMissing)
	}
	var suppChanged bool
	if !podcast {
		p.ebook, suppChanged = reconcileEbook(p)
		if old == nil && len(p.audio) == 0 && p.ebook == nil {
			p.skip = true
			return
		}
		orderAudio(p.audio)
		p.cover, p.coverChanged = coverPath(db.Val(p.book.CoverPath), p.diff)
	}
	for _, a := range p.audio {
		p.duration += db.Val(a.Duration)
	}
	p.chapters = cmpOr(p.md.Chapters, buildChapters(p.audio, p.title))
	for _, f := range p.diff.files {
		p.size += f.Metadata.Size
	}
	if old == nil {
		return
	}
	if !podcast {
		// A book with neither audio nor an ebook file is missing (BookScanner.js:405-417).
		p.missing = len(p.audio) == 0 && p.ebook == nil
		p.itemChanged = p.itemChanged || suppChanged || (p.missing && !bool(old.IsMissing))
	}
	p.writeItem = p.itemChanged || p.force
	p.updated = p.itemChanged || p.coverChanged
}

func reconcileEbook(p *plan) (*db.EbookFile, bool) {
	eb := p.book.EbookFile.V
	if p.old != nil && !p.rescanMedia {
		return eb, false
	}
	if eb != nil && (p.lib.audiobooksOnly || ebookRemoved(eb, p.diff.files)) {
		eb = nil
	} else if eb != nil {
		for _, f := range p.diff.modified {
			if f.FileType == media.KindEbook && p.diff.oldPath[f.Metadata.Path] == eb.Metadata.Path {
				eb = newEbookFile(f, false)
				break
			}
		}
	}
	if eb == nil && !p.lib.audiobooksOnly {
		if lf, ok := pickEbookFile(p.diff.files); ok {
			eb = newEbookFile(lf, true)
		}
	}
	return eb, syncSupplementaryEbooks(p.diff.files, eb)
}

// extractEmbeddedCover saves embedded cover art from the first audio file that
// has one (CoverManager.saveEmbeddedCoverArt), returning the saved path or "".
func (s *Scanner) extractEmbeddedCover(ctx context.Context, p *plan) string {
	var audioPath, codec string
	for _, a := range p.audio {
		if c := db.Val(a.EmbeddedCoverArt); c != "" {
			audioPath, codec = a.Metadata.Path, c
			break
		}
	}
	if audioPath == "" {
		return ""
	}
	var coverDir string
	inLibrary := false
	if s.settings.Server().StoreCoverWithItem && !p.c.isFile {
		coverDir = p.c.path
		inLibrary = true
	} else if s.cfg.MetadataPath != "" {
		coverDir = filepath.Join(s.cfg.Dirs().Items, p.itemID)
	} else {
		return ""
	}
	name := "cover.jpg"
	if codec == "png" {
		name = "cover.png"
	}
	coverPath := filepath.Join(coverDir, name)
	if _, err := os.Stat(coverPath); err == nil {
		slog.Warn("embedded cover already exists", "path", coverPath)
		return ""
	}
	if inLibrary {
		unignore := s.IgnoreDir(coverDir)
		defer unignore()
	}
	if err := os.MkdirAll(coverDir, 0o755); err != nil {
		slog.Warn("create embedded cover dir failed", "dir", coverDir, "error", err)
		return ""
	}
	if err := media.ExtractCover(ctx, audioPath, coverPath); err != nil {
		slog.Debug("extract embedded cover failed", "audio", audioPath, "cover", coverPath, "error", err)
		return ""
	}
	if _, err := os.Stat(coverPath); err != nil {
		return ""
	}
	if cacheDir := s.cfg.Dirs().CoverCache; cacheDir != "" {
		if matches, err := filepath.Glob(filepath.Join(cacheDir, p.itemID+"*")); err == nil {
			for _, m := range matches {
				_ = os.Remove(m) // best-effort cover cache purge
			}
		}
	}
	return coverPath
}

// nullable is nil for a blank string.
func nullable(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return &s
}

// keep sets *dst to s unless s is blank: a rescan never erases a value.
func keep(dst **string, s string) {
	if v := nullable(s); v != nil {
		*dst = v
	}
}

func orEmpty(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

// saveBook inserts or rewrites the book row and relinks its authors and series,
// returning whether any book column or author/series link changed.
func (s *Scanner) saveBook(ctx context.Context, p *plan) (item.ScanLinks, bool, error) {
	var links item.ScanLinks
	added, md := p.old == nil, p.md
	if !added && !p.rescanMedia {
		return links, false, nil
	}
	b := &p.book
	prev := p.book
	if added {
		*b = db.Book{ID: p.mediaID, CreatedAt: p.now}
	}
	keep(&b.Title, p.title)
	b.TitleIgnorePrefix = db.Ptr(text.TitleIgnorePrefix(p.title, p.lib.prefixes))
	keep(&b.Subtitle, md.Subtitle)
	keep(&b.PublishedYear, md.PublishedYear)
	keep(&b.PublishedDate, md.PublishedDate)
	keep(&b.Publisher, md.Publisher)
	keep(&b.Description, md.Description)
	keep(&b.ISBN, md.ISBN)
	keep(&b.ASIN, md.ASIN)
	keep(&b.Language, md.Language)
	if md.Explicit != nil {
		b.Explicit = db.Bool(*md.Explicit)
	}
	if md.Abridged != nil {
		b.Abridged = db.Bool(*md.Abridged)
	}
	b.Duration, b.AudioFiles.V, b.Chapters.V, b.EbookFile.V, b.CoverPath, b.UpdatedAt = &p.duration, p.audio, p.chapters, p.ebook, nullable(p.cover), p.now
	if added || len(md.Tags) > 0 {
		b.Tags.V = orEmpty(md.Tags)
	}
	if added || len(md.Genres) > 0 {
		b.Genres.V = orEmpty(md.Genres)
	}
	if added || len(md.Narrators) > 0 {
		b.Narrators.V = orEmpty(md.Narrators)
	}
	bookChanged := added || bookColumnsChanged(prev, *b)
	var err error
	if added {
		err = s.db.Insert(ctx, "books", b)
	} else if bookChanged {
		err = s.db.Update(ctx, "books", b, "title", "titleIgnorePrefix", "subtitle", "publishedYear", "publishedDate", "publisher", "description",
			"isbn", "asin", "language", "explicit", "abridged", "duration", "audioFiles", "chapters", "ebookFile", "coverPath", "tags", "genres", "narrators", "updatedAt")
	}
	if err != nil {
		return links, false, err
	}
	series := make([]item.ScannedSeries, len(p.series))
	for i, sr := range p.series {
		series[i] = item.ScannedSeries{Name: sr.Name, Sequence: sr.Sequence}
	}
	links, err = s.items.LinkScanned(ctx, item.ScannedBook{LibraryID: p.lib.id, BookID: p.mediaID, Authors: p.authors, Series: series})
	if err != nil {
		return links, false, err
	}
	return links, bookChanged || links.Changed, nil
}

func samePtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func equalSlice[T any](a, b []T) bool {
	return (len(a) == 0 && len(b) == 0) || reflect.DeepEqual(a, b)
}

func bookColumnsChanged(prev, next db.Book) bool {
	return !samePtr(prev.Title, next.Title) ||
		!samePtr(prev.TitleIgnorePrefix, next.TitleIgnorePrefix) ||
		!samePtr(prev.Subtitle, next.Subtitle) ||
		!samePtr(prev.PublishedYear, next.PublishedYear) ||
		!samePtr(prev.PublishedDate, next.PublishedDate) ||
		!samePtr(prev.Publisher, next.Publisher) ||
		!samePtr(prev.Description, next.Description) ||
		!samePtr(prev.ISBN, next.ISBN) ||
		!samePtr(prev.ASIN, next.ASIN) ||
		!samePtr(prev.Language, next.Language) ||
		prev.Explicit != next.Explicit ||
		prev.Abridged != next.Abridged ||
		!samePtr(prev.Duration, next.Duration) ||
		!samePtr(prev.CoverPath, next.CoverPath) ||
		!equalSlice(prev.Tags.V, next.Tags.V) ||
		!equalSlice(prev.Genres.V, next.Genres.V) ||
		!equalSlice(prev.Narrators.V, next.Narrators.V) ||
		!equalSlice(prev.Chapters.V, next.Chapters.V) ||
		!equalSlice(prev.AudioFiles.V, next.AudioFiles.V) ||
		!reflect.DeepEqual(prev.EbookFile.V, next.EbookFile.V)
}

// savePodcast inserts the podcast, drops the episodes whose file left the
// folder, updates existing episodes whose file changed (matching by path then
// inode, like PodcastScanner.js:107-126), and adds one episode per new audio file.
func (s *Scanner) savePodcast(ctx context.Context, p *plan) (item.EpisodeRemoval, error) {
	var removal item.EpisodeRemoval
	var podRow db.Podcast
	if p.old == nil {
		podRow = db.Podcast{ID: p.mediaID, Title: &p.title, PodcastType: db.Ptr("episodic"), AutoDownloadSchedule: db.Ptr("0 * * * *"), LastEpisodeCheck: p.now,
			MaxEpisodesToKeep: db.Ptr(int64(0)), MaxNewEpisodesToDownload: db.Ptr(int64(3)), NumEpisodes: db.Ptr(int64(len(p.audio))),
			Tags: db.JSON[[]string]{V: []string{}}, Genres: db.JSON[[]string]{V: []string{}}, CreatedAt: p.now, UpdatedAt: p.now}
		if err := s.db.Insert(ctx, "podcasts", &podRow); err != nil {
			return removal, err
		}
	}
	var gone []string
	var kept []db.PodcastEpisode
	for _, ep := range p.episodes {
		a := ep.AudioFile.V
		if slicesContainsRemoved(p.diff.removed, a.Metadata.Path, a.Ino) {
			gone = append(gone, ep.ID)
		} else {
			kept = append(kept, ep)
		}
	}
	removal, err := s.items.DeleteEpisodes(ctx, gone)
	if err != nil {
		return removal, err
	}
	want := make([]keyed, len(p.audio))
	for i, af := range p.audio {
		want[i] = keyed{path: af.Metadata.Path, inos: []string{af.Ino}}
	}
	have := make([]keyed, len(kept))
	for i, ep := range kept {
		a := ep.AudioFile.V
		have[i] = keyed{path: a.Metadata.Path, inos: []string{a.Ino}}
	}
	paired := pair(want, have)
	touched := p.diff.touched()
	addedCount := 0
	for i, af := range p.audio {
		// Upstream PodcastScanner leaves audioFile.index and filename track/disc
		// numbers null on scanned podcast episodes.
		af.Index = 0
		af.TrackNumFromFilename = nil
		af.DiscNumFromFilename = nil
		if j := paired[i]; j >= 0 {
			ep := kept[j]
			if touched[af.Metadata.Path] || ep.AudioFile.V.Ino != af.Ino || ep.AudioFile.V.Metadata != af.Metadata {
				ep.AudioFile.V = af
				ep.UpdatedAt = p.now
				if err := s.db.Update(ctx, "podcastEpisodes", &ep, "audioFile", "updatedAt"); err != nil {
					return removal, err
				}
			}
			continue
		}
		addedCount++
		n := int64(len(kept) + addedCount)
		title := cmpOrString(af.MetaTags.Title, strings.TrimSuffix(af.Metadata.Filename, filepath.Ext(af.Metadata.Filename)))
		ep := db.PodcastEpisode{ID: ids.Must(), PodcastID: &p.mediaID, Index: &n, Episode: db.Ptr(strconv.FormatInt(n, 10)), EpisodeType: db.Ptr("full"), Title: &title,
			AudioFile: db.JSON[db.AudioFile]{V: af}, Chapters: db.JSON[[]db.Chapter]{V: []db.Chapter{}}, ExtraData: db.JSON[*db.EpisodeExtra]{V: &db.EpisodeExtra{}}, CreatedAt: p.now, UpdatedAt: p.now}
		if err := s.db.Insert(ctx, "podcastEpisodes", &ep); err != nil {
			return removal, err
		}
	}
	if p.old != nil {
		err := s.db.Get(ctx, &podRow, `SELECT * FROM podcasts WHERE id = ?`, p.mediaID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return removal, err
		}
		if err == nil {
			total := int64(len(kept) + addedCount)
			var cols []string
			if db.Val(podRow.Title) == "" {
				podRow.Title = &p.title
				cols = append(cols, "title")
			}
			if podRow.NumEpisodes == nil || *podRow.NumEpisodes != total {
				podRow.NumEpisodes = &total
				cols = append(cols, "numEpisodes")
			}
			if len(cols) > 0 {
				podRow.UpdatedAt = p.now
				cols = append(cols, "updatedAt")
				if err := s.db.Update(ctx, "podcasts", &podRow, cols...); err != nil {
					return removal, err
				}
			}
		}
	}
	return removal, nil
}

// slicesContainsRemoved reports whether a removed library file is the episode's
// file, by path and then inode.
func slicesContainsRemoved(removed []db.LibraryFile, path, ino string) bool {
	for _, f := range removed {
		if f.Metadata.Path == path || (ino != "" && f.Ino == ino) {
			return true
		}
	}
	return false
}

// saveItem inserts the libraryItems row or, when something changed, rewrites
// it. A scan that changed nothing leaves the row alone. Title and author
// names follow the media row and link triggers.
func (s *Scanner) saveItem(ctx context.Context, p *plan) error {
	lib, c := p.lib, p.c
	if p.old == nil {
		row := db.LibraryItem{ID: p.itemID, Ino: &p.ino, Path: &c.path, RelPath: &p.rel, MediaID: &p.mediaID, MediaType: &lib.mediaType, IsFile: db.Bool(c.isFile),
			Mtime: p.mtime, Ctime: p.ctime, Birthtime: p.birthtime, Size: &p.size, LastScan: p.now, LastScanVersion: db.Ptr(version.Server),
			LibraryFiles: db.JSON[[]db.LibraryFile]{V: p.diff.files}, ExtraData: db.JSON[*db.LibraryItemExtra]{V: &db.LibraryItemExtra{}},
			Title: &p.title, TitleIgnorePrefix: db.Ptr(text.TitleIgnorePrefix(p.title, lib.prefixes)),
			AuthorNamesFirstLast: &p.author, AuthorNamesLastFirst: db.Ptr(text.ToLastFirst(p.author)),
			CreatedAt: p.now, UpdatedAt: p.now, LibraryID: &lib.id, LibraryFolderID: &c.folder.ID}
		return s.db.Insert(ctx, "libraryItems", &row)
	}
	if !p.writeItem {
		return nil
	}
	row := p.old
	row.Path, row.Ino, row.LibraryFolderID, row.RelPath, row.IsFile = &c.path, &p.ino, &c.folder.ID, &p.rel, db.Bool(c.isFile)
	row.Mtime, row.Ctime, row.Birthtime, row.UpdatedAt, row.LastScan = p.mtime, p.ctime, p.birthtime, p.now, p.now
	row.LastScanVersion, row.IsMissing, row.Size, row.LibraryFiles.V = db.Ptr(version.Server), db.Bool(p.missing), &p.size, p.diff.files
	if err := s.db.Update(ctx, "libraryItems", row, "path", "ino", "libraryFolderId", "relPath", "isFile", "mtime", "ctime", "birthtime", "updatedAt",
		"lastScan", "lastScanVersion", "isMissing", "size", "libraryFiles"); err != nil {
		return fmt.Errorf("update item %s: %w", p.itemID, err)
	}
	return nil
}
