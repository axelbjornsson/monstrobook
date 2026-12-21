package item

import (
	"archive/zip"
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/httpx"
	"monstrobook/internal/media"
)

// libraryFiles is the item's libraryFiles column.
func (h *Handler) libraryFiles(ctx context.Context, itemID string) ([]db.LibraryFile, error) {
	var row struct {
		Files db.JSON[[]db.LibraryFile] `db:"libraryFiles"`
	}
	if err := h.db.Get(ctx, &row, `SELECT libraryFiles FROM libraryItems WHERE id = ?`, itemID); err != nil {
		return nil, httpx.Internal("database read failed", err)
	}
	return row.Files.V, nil
}

// fileKind is LibraryFile.fileType, judged by the extension.
func fileKind(f db.FileMetadata) string { return media.KindOf("." + strings.TrimPrefix(f.Ext, ".")) }

// inLibrary reports whether target, with symlinks resolved, lies inside one of
// the library's folders. Files are served and removed only from there.
func (h *Handler) inLibrary(ctx context.Context, target, libraryID string) bool {
	return WithinLibrary(ctx, h.db, target, libraryID)
}

// WithinLibrary is inLibrary for other packages (public share downloads).
func WithinLibrary(ctx context.Context, d *db.DB, target, libraryID string) bool {
	var roots []string
	if err := d.Select(ctx, &roots, `SELECT path FROM libraryFolders WHERE libraryId = ? AND path IS NOT NULL`, libraryID); err != nil {
		slog.Error("folders of library", "library", libraryID, "error", err)
		return false
	}
	return within(target, roots)
}

// libraryFile finds the item's library file with inode ino and checks that it
// lies inside the library: 404 otherwise.
func (h *Handler) libraryFile(ctx context.Context, ref itemRef, ino string) (db.LibraryFile, error) {
	files, err := h.libraryFiles(ctx, ref.ID)
	if err != nil {
		return db.LibraryFile{}, err
	}
	i := slices.IndexFunc(files, func(f db.LibraryFile) bool { return f.Ino == ino })
	if i < 0 || files[i].Metadata.Path == "" || !h.inLibrary(ctx, files[i].Metadata.Path, ref.LibraryID) {
		return db.LibraryFile{}, httpx.NotFound()
	}
	return files[i], nil
}

// audioType sets the Content-Type of a known audio extension; other files get
// the type net/http derives from the name.
func audioType(w http.ResponseWriter, path string) {
	if kind := media.KnownAudioMime(filepath.Ext(path)); kind != "" {
		w.Header().Set("Content-Type", kind)
	}
}

const maxFilePathCached = 10000

type fileCacheKey struct {
	itemID string
	ino    string
}

type fileCacheEntry struct {
	path   string // "" when ino is absent or outside the library folder
	access Access
}

// filePathCache caches (itemID, ino) -> validated file path and item access
// attributes so DirectPlay audio Range requests skip 4 SQLite queries,
// libraryFiles JSON decoding, and symlink checks on every byte-range chunk.
type filePathCache struct {
	mu      sync.RWMutex
	version uint64
	entries map[fileCacheKey]fileCacheEntry
}

func newFilePathCache() *filePathCache {
	return &filePathCache{entries: make(map[fileCacheKey]fileCacheEntry)}
}

func (c *filePathCache) onDBWrite(_ context.Context, table, _ string) {
	switch table {
	case "libraryitems", "books", "podcasts", "libraryfolders", "":
		c.mu.Lock()
		c.version++
		clear(c.entries)
		c.mu.Unlock()
	}
}

func (c *filePathCache) get(key fileCacheKey) (fileCacheEntry, bool, uint64) {
	if c == nil {
		return fileCacheEntry{}, false, 0
	}
	c.mu.RLock()
	ver := c.version
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	return entry, ok, ver
}

func (c *filePathCache) set(key fileCacheKey, entry fileCacheEntry, startVersion uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.version != startVersion {
		return
	}
	if len(c.entries) >= maxFilePathCached {
		clear(c.entries)
	}
	c.entries[key] = entry
}

// openLibraryFile verifies read access and returns the path of the item's file with inode ino.
func (h *Handler) openLibraryFile(ctx context.Context, user *auth.Principal, itemID, ino string) (string, error) {
	key := fileCacheKey{itemID: itemID, ino: ino}
	cached, ok, startVer := h.filePaths.get(key)
	if ok {
		if !user.CanAccessItem(cached.access.LibraryID, cached.access.Explicit, cached.access.Tags) {
			return "", httpx.Forbidden()
		}
		if cached.path == "" {
			return "", httpx.NotFound()
		}
		return cached.path, nil
	}
	ref, err := h.readable(ctx, user, itemID)
	if err != nil {
		return "", err
	}
	file, err := h.libraryFile(ctx, ref, ino)
	if err != nil {
		return "", err
	}
	if access, ok, err := h.mediaAccessOf(ctx, ref); err == nil && ok {
		h.filePaths.set(key, fileCacheEntry{
			path:   file.Metadata.Path,
			access: access,
		}, startVer)
	}
	return file.Metadata.Path, nil
}

func (h *Handler) mediaAccessOf(ctx context.Context, ref itemRef) (Access, bool, error) {
	table := ref.mediaTable()
	if table == "" {
		return Access{}, false, nil
	}
	var row struct {
		Explicit db.Bool           `db:"explicit"`
		Tags     db.JSON[[]string] `db:"tags"`
	}
	if err := h.db.Get(ctx, &row, `SELECT explicit, tags FROM `+table+` WHERE id = ?`, ref.MediaID); err != nil {
		return Access{}, false, err
	}
	return Access{LibraryID: ref.LibraryID, Explicit: bool(row.Explicit), Tags: slices.Clone(row.Tags.V)}, true, nil
}

// serveFile is LibraryItemController.getLibraryFile: one file of the item,
// with ranges. Order: 404, 403 (library), 404 for an unknown or outside file.
func (h *Handler) serveFile(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	path, err := h.openLibraryFile(r.Context(), user, r.PathValue("id"), r.PathValue("ino"))
	if err != nil {
		return err
	}
	audioType(w, path)
	return httpx.ServeFile(w, r, path)
}

// downloadFile is serveFile as an attachment; it needs the download permission,
// which is checked after the file is found (js:675-707).
func (h *Handler) downloadFile(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	path, err := h.openLibraryFile(r.Context(), user, r.PathValue("id"), r.PathValue("ino"))
	if err != nil {
		return err
	}
	if !user.CanDownload() {
		return httpx.Forbidden()
	}
	audioType(w, path)
	return httpx.Download(w, r, path, filepath.Base(path))
}

func findEbookFile(files []db.LibraryFile, ino string) int {
	return slices.IndexFunc(files, func(f db.LibraryFile) bool {
		return f.Ino == ino && fileKind(f.Metadata) == media.KindEbook
	})
}

// serveEbook is LibraryItemController.getEBookFile: the ebook file with the
// given inode, or without one the book's primary ebook. Order: 404, 403, then
// 400 for an inode that is not an ebook of the item.
func (h *Handler) serveEbook(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	ctx := r.Context()
	ref, err := h.readable(ctx, user, r.PathValue("id"))
	if err != nil {
		return err
	}
	var path string
	if fileID := r.PathValue("fileId"); fileID != "" {
		files, err := h.libraryFiles(ctx, ref.ID)
		if err != nil {
			return err
		}
		i := findEbookFile(files, fileID)
		if i < 0 {
			return httpx.BadRequest("Invalid ebook file id")
		}
		path = files[i].Metadata.Path
	} else if ref.MediaType == "book" {
		book, err := getRow[db.Book](ctx, h.db, "books", ref.MediaID)
		if err != nil {
			return httpx.NotFound()
		}
		if ebook := book.EbookFile.V; ebook != nil {
			path = ebook.Metadata.Path
		}
	}
	if path == "" || !h.inLibrary(ctx, path, ref.LibraryID) {
		return httpx.NotFound()
	}
	return httpx.ServeFile(w, r, path)
}

// deleteFile is LibraryItemController.deleteLibraryFile (js:709-749): the file
// leaves the item's records and then the disk. A book left with no audio and no
// ebook is marked missing; a podcast loses the episode that used the file.
// Order: 404, 403 (library, update), 404 for an unknown or outside file.
func (h *Handler) deleteFile(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	ctx := r.Context()
	ref, err := h.writable(ctx, user, r.PathValue("id"))
	if err != nil {
		return err
	}
	if ref.mediaTable() == "" {
		return httpx.BadRequest("")
	}
	ino := r.PathValue("ino")
	removed, err := h.libraryFile(ctx, ref, ino)
	if err != nil {
		return err
	}
	var playlists []PlaylistChange
	coverCleared := false
	err = h.db.Tx(ctx, func(ctx context.Context) error {
		files, err := h.libraryFiles(ctx, ref.ID)
		if err != nil {
			return err
		}
		item := db.LibraryItem{ID: ref.ID, UpdatedAt: db.Now()}
		item.LibraryFiles.V = slices.DeleteFunc(slices.Clone(files), func(f db.LibraryFile) bool { return f.Ino == ino })
		nonNil(&item.LibraryFiles.V)
		var size int64
		for _, f := range item.LibraryFiles.V {
			size += f.Metadata.Size
		}
		item.Size = &size
		if ref.MediaType == "book" {
			coverCleared, err = h.dropBookFile(ctx, ref, ino, removed.Metadata.Path, &item)
		} else {
			playlists, coverCleared, err = h.dropPodcastFile(ctx, ref, ino, removed.Metadata.Path)
		}
		if err != nil {
			return err
		}
		cols := []string{"libraryFiles", "size", "updatedAt"}
		if ref.MediaType == "book" {
			cols = append(cols, "isMissing")
		}
		return h.db.Update(ctx, "libraryItems", &item, cols...)
	})
	if errors.Is(err, sql.ErrNoRows) { // no episode uses the file
		return httpx.NotFound()
	}
	if err != nil {
		return httpx.Internal("database write failed", err)
	}
	if err := os.Remove(removed.Metadata.Path); err != nil {
		slog.Warn("remove library file", "path", removed.Metadata.Path, "error", err)
	}
	if coverCleared {
		purgeCoverCache(h.deps.CoverCacheDir, ref.ID)
	}
	h.deps.Filters.Invalidate(ref.LibraryID)
	h.announcePlaylists(ctx, playlists)
	if err := h.announceHTTP(ctx, ref.ID); err != nil {
		return err
	}
	return httpx.Status(w, http.StatusOK)
}

func sameFilePath(a, b string) bool {
	return a != "" && b != "" && filepath.Clean(a) == filepath.Clean(b)
}

// dropBookFile removes the file from the book's audio files, ebook, and
// coverPath (when it matches removedPath) and sets item.IsMissing for the result.
func (h *Handler) dropBookFile(ctx context.Context, ref itemRef, ino, removedPath string, item *db.LibraryItem) (bool, error) {
	book, err := getRow[db.Book](ctx, h.db, "books", ref.MediaID)
	if err != nil {
		return false, err
	}
	audio := slices.DeleteFunc(slices.Clone(book.AudioFiles.V), func(f db.AudioFile) bool { return f.Ino == ino })
	nonNil(&audio)
	audioGone := len(audio) != len(book.AudioFiles.V)
	ebookGone := book.EbookFile.V != nil && book.EbookFile.V.Ino == ino
	coverGone := sameFilePath(db.Val(book.CoverPath), removedPath)
	var cols []string
	if audioGone || ebookGone {
		book.AudioFiles.V = audio
		if audioGone {
			var duration float64
			for _, f := range audio {
				duration += db.Val(f.Duration)
			}
			book.Duration = &duration
			cols = append(cols, "duration")
		}
		if ebookGone {
			book.EbookFile.V = nil
		}
		cols = append(cols, "audioFiles", "ebookFile")
	}
	if coverGone {
		book.CoverPath = nil
		cols = append(cols, "coverPath")
	}
	if len(cols) > 0 {
		book.UpdatedAt = db.Now()
		if err := h.db.Update(ctx, "books", &book, append(cols, "updatedAt")...); err != nil {
			return false, err
		}
	}
	item.IsMissing = db.Bool(len(audio) == 0 && book.EbookFile.V == nil)
	return coverGone, nil
}

// dropPodcastFile removes the podcast episode whose audio file has inode ino
// (with its progress and playlist entries), recalculates numEpisodes, and
// clears podcasts.coverPath when removedPath matches it. Non-episode files
// (such as .txt or metadata.json) return nil, coverGone, nil.
func (h *Handler) dropPodcastFile(ctx context.Context, ref itemRef, ino, removedPath string) ([]PlaylistChange, bool, error) {
	podcast, err := getRow[db.Podcast](ctx, h.db, "podcasts", ref.MediaID)
	if err != nil {
		return nil, false, err
	}
	coverGone := sameFilePath(db.Val(podcast.CoverPath), removedPath)
	if coverGone {
		podcast.CoverPath = nil
		podcast.UpdatedAt = db.Now()
		if err := h.db.Update(ctx, "podcasts", &podcast, "coverPath", "updatedAt"); err != nil {
			return nil, false, err
		}
	}
	var episodeID string
	err = h.db.Get(ctx, &episodeID, `SELECT id FROM podcastEpisodes WHERE podcastId = ? AND json_extract(audioFile, '$.ino') = ?`, ref.MediaID, ino)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, coverGone, nil
	}
	if err != nil {
		return nil, false, err
	}
	changes, err := RemoveFromPlaylists(ctx, h.db, []string{episodeID})
	if err != nil {
		return nil, false, err
	}
	for _, query := range []string{`DELETE FROM mediaProgresses WHERE mediaItemId = ?`, `DELETE FROM podcastEpisodes WHERE id = ?`} {
		if _, err := h.db.Exec(ctx, query, episodeID); err != nil {
			return nil, false, err
		}
	}
	var numEpisodes int64
	if err := h.db.Get(ctx, &numEpisodes, `SELECT COUNT(*) FROM podcastEpisodes WHERE podcastId = ?`, ref.MediaID); err != nil {
		return nil, false, err
	}
	podcast.NumEpisodes = &numEpisodes
	podcast.UpdatedAt = db.Now()
	if err := h.db.Update(ctx, "podcasts", &podcast, "numEpisodes", "updatedAt"); err != nil {
		return nil, false, err
	}
	return changes, coverGone, nil
}

// downloadItem is LibraryItemController.download (js:130-168): a single-file
// item as itself, any other as a zip of its folder. The zip stores files
// without compression (zipHelpers.js:10-13) and is streamed, so it has no
// Content-Length. Order: 404, 403 (library, download), 404 for a missing path.
func (h *Handler) downloadItem(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	it, err := Get(r.Context(), h.db, r.PathValue("id"), Options{Minified: true})
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.NotFound()
	}
	if err != nil {
		return httpx.Internal("database read failed", err)
	}
	if a := it.Access(); !user.CanAccessItem(a.LibraryID, a.Explicit, a.Tags) || !user.CanDownload() {
		return httpx.Forbidden()
	}
	if db.Val(it.Path) == "" { // Clean("") is "."; never serve the working directory
		return httpx.NotFound()
	}
	path := filepath.Clean(db.Val(it.Path))
	if !h.inLibrary(r.Context(), path, db.Val(it.LibraryID)) {
		return httpx.NotFound()
	}
	if it.IsFile {
		audioType(w, path)
		return httpx.Download(w, r, path, filepath.Base(db.Val(it.RelPath)))
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return httpx.NotFound()
	}
	title := filepath.Base(path)
	switch {
	case it.Book != nil && db.Val(it.Book.Title) != "":
		title = db.Val(it.Book.Title)
	case it.Podcast != nil && db.Val(it.Podcast.Title) != "":
		title = db.Val(it.Podcast.Title)
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": title + ".zip"}))
	w.WriteHeader(http.StatusOK)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush() // no Content-Length: the archive is streamed
	}
	ZipFolder(w, path)
	return nil
}

// ZipFolder writes the regular files under root to w as a stored zip, skipping
// symlinks and special files. The status is already sent, so a failure is
// logged and ends the archive.
func ZipFolder(w http.ResponseWriter, root string) {
	archive := zip.NewWriter(w)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		header := &zip.FileHeader{Name: filepath.ToSlash(name), Method: zip.Store, Modified: info.ModTime()}
		header.SetMode(info.Mode())
		out, err := archive.CreateHeader(header)
		if err != nil {
			return err
		}
		source, err := os.Open(path)
		if err != nil {
			return err
		}
		defer source.Close()
		_, err = io.Copy(out, source)
		return err
	})
	if err = errors.Join(err, archive.Close()); err != nil {
		slog.Error("zip item", "path", root, "error", err)
	}
}
