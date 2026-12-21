package item

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/httpx"
	idgen "monstrobook/internal/ids"
	"monstrobook/internal/media"
)

const (
	supportedCovers    = "png,jpg,jpeg,webp"
	maxCoverUpload     = 64 << 20
	maxCoverSize       = 4096 // largest width or height of a resized cover
	maxCoverPathCached = 10000
)

type coverEntry struct {
	path      string
	libraryID string
}

// coverPathCache maps itemID -> validated cover path and libraryID (path is ""
// when the item has no cover or its path is outside allowed folders), avoiding
// 3 SQLite queries per cover request on grid scrolls.
type coverPathCache struct {
	mu      sync.RWMutex
	version uint64
	paths   map[string]coverEntry
}

func newCoverPathCache() *coverPathCache {
	return &coverPathCache{paths: make(map[string]coverEntry)}
}

func (c *coverPathCache) onDBWrite(_ context.Context, table, _ string) {
	switch table {
	case "libraryitems", "books", "podcasts", "libraryfolders", "":
		c.mu.Lock()
		c.version++
		clear(c.paths)
		c.mu.Unlock()
	}
}

func (c *coverPathCache) get(id string) (entry coverEntry, ok bool, version uint64) {
	if c == nil {
		return coverEntry{}, false, 0
	}
	c.mu.RLock()
	version = c.version
	entry, ok = c.paths[id]
	c.mu.RUnlock()
	return entry, ok, version
}

func (c *coverPathCache) set(id string, entry coverEntry, startVersion uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.version != startVersion {
		return
	}
	if len(c.paths) >= maxCoverPathCached {
		clear(c.paths)
	}
	c.paths[id] = entry
}

// sniffedImages maps http.DetectContentType results to file extensions.
var sniffedImages = map[string]string{
	"image/jpeg": "jpg", "image/png": "png", "image/webp": "webp",
	"image/gif": "gif", "image/bmp": "bmp", "image/x-icon": "ico",
}

// coverDir is the folder a new cover goes to: the item's own folder when the
// server stores covers with items and the item has one, else the metadata folder.
func (h *Handler) coverDir(ref itemRef, withItem bool) string {
	if withItem && !bool(ref.IsFile) && ref.Path != "" {
		return ref.Path
	}
	return filepath.Join(h.deps.ItemMetadataDir, ref.ID)
}

// cover is LibraryItemController.getCover: the original file with ?raw, else a
// resized copy from the cache. It is public, so ref.LibraryID is not checked
// against a user.
func (h *Handler) cover(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	if r.URL.Query().Get("ts") != "" { // set before any check, as upstream does
		w.Header().Set("Cache-Control", "private, max-age=86400")
	}
	id := r.PathValue("id")
	if !idgen.Valid(id) { // upstream v2.39.0 isUUID
		return httpx.BadRequest("")
	}
	entry, ok, startVer := h.coverPaths.get(id)
	if !ok {
		ref, err := h.loadRef(ctx, id)
		if err != nil {
			return err
		}
		path, err := h.coverPath(ctx, ref)
		if err != nil {
			return err
		}
		if path != "" && !h.inLibrary(ctx, path, ref.LibraryID) && !(h.deps.ItemMetadataDir != "" && within(path, []string{h.deps.ItemMetadataDir})) {
			path = ""
		}
		entry = coverEntry{path: path, libraryID: ref.LibraryID}
		h.coverPaths.set(id, entry, startVer)
	}
	if entry.path == "" {
		return httpx.NotFound()
	}
	if r.URL.Query().Get("raw") != "" {
		resolved, err := filepath.EvalSymlinks(entry.path)
		if err != nil {
			return httpx.NotFound()
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() {
			return httpx.NotFound()
		}
		if !h.inLibrary(ctx, resolved, entry.libraryID) && !(h.deps.ItemMetadataDir != "" && within(resolved, []string{h.deps.ItemMetadataDir})) {
			return httpx.NotFound()
		}
		if ext := coverExt(resolved); !isSupportedCoverExt(ext) {
			slog.Warn("raw cover has unsupported extension", "item", id, "ext", ext)
			return httpx.BadRequest("")
		}
		if w.Header().Get("Cache-Control") == "" {
			w.Header().Set("Cache-Control", "public, max-age=0")
		}
		return httpx.ServeFile(w, r, resolved)
	}
	return h.resizedCover(w, r, id, entry.path)
}

// coverPath is the stored cover of the item, "" when it has none.
func (h *Handler) coverPath(ctx context.Context, ref itemRef) (string, error) {
	table := ref.mediaTable()
	if table == "" {
		return "", nil
	}
	var path *string
	if err := h.db.Get(ctx, &path, `SELECT coverPath FROM `+table+` WHERE id = ?`, ref.MediaID); err != nil {
		return "", httpx.Internal("database read failed", err)
	}
	return db.Val(path), nil
}

// dimension is a requested width or height: 0 when absent or not positive,
// capped at maxCoverSize.
func dimension(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0
	}
	return min(n, maxCoverSize)
}

// resizedCover is CacheManager.handleCoverCache: <cache>/<id>_<width>[x<height>].<format>,
// made with ffmpeg on first use. A bad format is a 400, an encoder failure a 500.
func (h *Handler) resizedCover(w http.ResponseWriter, r *http.Request, itemID, source string) error {
	query := r.URL.Query()
	format := query.Get("format")
	if format == "" {
		format = "jpeg"
		// A bare */* is what fetch-style clients send (server/utils/index.js:144-147).
		if accept := r.Header.Get("Accept"); accept == "*/*" || strings.Contains(accept, "image/webp") {
			format = "webp"
		}
	}
	if format != "webp" && format != "jpeg" && format != "png" {
		return httpx.BadRequest("")
	}
	width, height := dimension(query.Get("width")), dimension(query.Get("height"))
	if width == 0 {
		width = 400
	}
	name := fmt.Sprintf("%s_%d", itemID, width)
	if height > 0 {
		name += fmt.Sprintf("x%d", height)
	}
	cache := filepath.Join(h.deps.CoverCacheDir, name+"."+format)
	w.Header().Set("Content-Type", "image/"+format)
	if _, err := os.Stat(cache); err == nil {
		return httpx.ServeFile(w, r, cache)
	}
	if _, err := os.Stat(source); err != nil {
		return httpx.NotFound()
	}
	if err := os.MkdirAll(h.deps.CoverCacheDir, 0o755); err != nil {
		return httpx.Internal("", err)
	}
	if height == 0 {
		height = -1 // ffmpeg keeps the aspect ratio
	}
	if err := media.ResizeImage(r.Context(), source, cache, width, height); err != nil {
		return httpx.Internal("", err)
	}
	return httpx.ServeFile(w, r, cache)
}

// coverResult is the body of the cover upload and choose routes.
type coverResult struct {
	Success bool   `json:"success"`
	Cover   string `json:"cover"`
}

// imageExt is the extension of the image at path, judged by its content. The
// message is the client-facing refusal, "" when it is a supported image.
func imageExt(path string) (ext, message string) {
	file, err := os.Open(path)
	if err != nil {
		return "", "Invalid image"
	}
	defer file.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(file, head) // a short file is sniffed as far as it goes
	ext = sniffedImages[http.DetectContentType(head[:n])]
	switch ext {
	case "":
		return "", "Invalid image"
	case "jpg", "png", "webp":
		return ext, ""
	}
	return "", fmt.Sprintf("Invalid image type %s (Supported: %s)", ext, supportedCovers)
}

// uploadCover is LibraryItemController.uploadCover (js:295-333): the image is
// the "cover" file of a multipart form or the "url" of a form or JSON body.
// Order: upload permission, 404, library access, then the body.
func (h *Handler) uploadCover(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	ctx := r.Context()
	if !user.CanUpload() {
		return httpx.Forbidden()
	}
	ref, err := h.readable(ctx, user, r.PathValue("id"))
	if err != nil {
		return err
	}
	if ref.mediaTable() == "" {
		return httpx.BadRequest("")
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCoverUpload)
	var file *multipart.FileHeader
	var imageURL string
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		parseErr := r.ParseMultipartForm(10 << 20)
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll() //nolint:errcheck // temp files of a finished request
		}
		if parseErr == nil {
			imageURL = r.PostFormValue("url")
			if files := r.MultipartForm.File["cover"]; imageURL == "" && len(files) > 0 {
				file = files[0]
			}
		}
	} else if body, err := httpx.DecodeLimit[struct {
		URL string `json:"url"`
	}](w, r, maxCoverUpload); err == nil { // a malformed body is "no file or url"
		imageURL = body.URL
	}
	if file == nil && imageURL == "" {
		return httpx.BadRequest("Invalid request no file or url")
	}
	dir := h.coverDir(ref, h.settings.Server().StoreCoverWithItem)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return httpx.BadRequest("Failed to move cover into destination")
	}
	var cover string
	if imageURL != "" {
		cover, err = h.saveCoverFromURL(ctx, dir, imageURL)
	} else {
		cover, err = h.saveCoverUpload(dir, file)
	}
	if err != nil {
		return httpx.BadRequest(err.Error())
	}
	if err := h.writeTx(ctx, func(ctx context.Context) error {
		if _, err := h.db.Exec(ctx, `UPDATE `+ref.mediaTable()+` SET coverPath = ? WHERE id = ?`, cover, ref.MediaID); err != nil {
			return err
		}
		return h.stampItem(ctx, ref.ID, db.Now())
	}); err != nil {
		return err
	}
	h.coverStored(dir, ref.ID, strings.TrimPrefix(filepath.Ext(cover), "."))
	if err := h.announceHTTP(ctx, ref.ID); err != nil {
		return err
	}
	return httpx.JSON(w, r, coverResult{true, cover})
}

func coverExt(path string) string {
	return strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
}

func isSupportedCoverExt(ext string) bool {
	switch ext {
	case "png", "jpg", "jpeg", "webp":
		return true
	}
	return false
}

// saveCoverUpload stores an uploaded image as <dir>/cover.<ext>. The error text
// is sent to the client.
func (h *Handler) saveCoverUpload(dir string, header *multipart.FileHeader) (string, error) {
	ext := coverExt(header.Filename)
	if !isSupportedCoverExt(ext) {
		return "", fmt.Errorf("Invalid image type %s (Supported: %s)", filepath.Ext(strings.ToLower(header.Filename)), supportedCovers)
	}
	failed := errors.New("Failed to move cover into destination")
	source, err := header.Open()
	if err != nil {
		return "", failed
	}
	defer source.Close()
	path, err := h.storeCover(dir, ext, source)
	if err != nil {
		return "", failed
	}
	return path, nil
}

// storeCover writes source atomically to <dir>/cover.<ext>.
func (h *Handler) storeCover(dir, ext string, source io.Reader) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	temp, _, err := writeTempFile(dir, "cover-*.tmp", source)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "cover."+ext)
	if err := os.Rename(temp, path); err != nil {
		_ = os.Remove(temp)
		return "", err
	}
	return path, nil
}

// writeTempFile writes source into a unique temp file in dir, syncs and closes
// it, and returns its path and bytes written. On failure no temp file remains.
func writeTempFile(dir, pattern string, source io.Reader) (string, int64, error) {
	target, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", 0, err
	}
	temp := target.Name()
	n, err := io.Copy(target, source)
	if err == nil {
		err = target.Sync()
	}
	err = errors.Join(err, target.Close())
	if err != nil {
		_ = os.Remove(temp)
		return "", n, err
	}
	return temp, n, nil
}

// saveCoverFromURL is CoverManager.downloadCoverFromUrlNew (CoverManager.js:
// 300-345): the image is fetched into <dir>/cover.<ext>. The error text is sent
// to the client by the upload route and only logged by quick match.
func (h *Handler) saveCoverFromURL(ctx context.Context, dir, imageURL string) (string, error) {
	return DownloadCoverFromURL(ctx, h.client, dir, imageURL)
}

// DownloadCoverFromURL fetches an http(s) raster image from imageURL into
// <dir>/cover.<ext> using client (CoverManager.downloadCoverFromUrlNew).
func DownloadCoverFromURL(ctx context.Context, client *http.Client, dir, imageURL string) (string, error) {
	fetchFailed := errors.New("Failed to fetch image from url")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fetchFailed
	}
	temp, err := downloadCoverFile(ctx, client, imageURL, dir)
	if err != nil {
		slog.Warn("download cover", "url", imageURL, "error", err)
		return "", errors.New("Failed to download image from url")
	}
	ext, message := imageExt(temp)
	if message != "" {
		_ = os.Remove(temp) // the download is unusable
		return "", errors.New(message)
	}
	path := filepath.Join(dir, "cover."+ext)
	if err := os.Rename(temp, path); err != nil {
		_ = os.Remove(temp)
		return "", fetchFailed
	}
	slog.Info("downloaded cover", "path", path, "url", imageURL)
	return path, nil
}

// downloadCoverFile fetches an http(s) image into a unique temp file in dir
// (30 second budget); a 2xx response of type image/ other than SVG is accepted.
// A failure leaves no file.
func downloadCoverFile(ctx context.Context, client *http.Client, rawURL, dir string) (string, error) {
	if u, err := url.Parse(rawURL); err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("invalid URL")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "audiobookshelf (+https://audiobookshelf.org)")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("status %d", resp.StatusCode)
	}
	if kind := resp.Header.Get("Content-Type"); !isRasterImage(kind) {
		return "", fmt.Errorf("content type %q", kind)
	}
	if resp.ContentLength > maxCoverDownload {
		return "", errCoverTooLarge
	}
	// One byte past the cap tells an oversized body from one of exactly the cap.
	temp, n, err := writeTempFile(dir, "cover-*.tmp", io.LimitReader(resp.Body, maxCoverDownload+1))
	if err != nil {
		return "", err
	}
	if n > maxCoverDownload {
		_ = os.Remove(temp)
		return "", errCoverTooLarge
	}
	return temp, nil
}

// maxCoverDownload bounds a cover fetched from a URL; a larger one is refused.
const maxCoverDownload = 10 << 20

var errCoverTooLarge = errors.New("cover is too large")

// coverStored follows a new cover file in dir: the item's older cover images
// and its cached resizes go (CoverManager.removeOldCovers, which removes only
// this list of extensions).
func (h *Handler) coverStored(dir, itemID, kept string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		ext := filepath.Ext(entry.Name())
		switch strings.ToLower(ext) {
		case ".jpeg", ".jpg", ".png", ".webp", ".jiff":
		default:
			continue
		}
		if entry.IsDir() || !strings.EqualFold(strings.TrimSuffix(entry.Name(), ext), "cover") || strings.EqualFold(ext, "."+kept) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, entry.Name())) // a leftover old cover is harmless
	}
	purgeCoverCache(h.deps.CoverCacheDir, itemID)
}

// chooseCover is LibraryItemController.updateCover (js:335-370): it makes one
// of the item's own image files its cover. Order: 404, 403, then the body.
func (h *Handler) chooseCover(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	ctx := r.Context()
	ref, err := h.writable(ctx, user, r.PathValue("id"))
	if err != nil {
		return err
	}
	body, err := httpx.DecodeLimit[struct {
		Cover string `json:"cover"`
	}](w, r, 1<<20)
	if err != nil || body.Cover == "" {
		return httpx.BadRequest("Invalid request no cover path")
	}
	files, err := h.libraryFiles(ctx, ref.ID)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(files, func(f db.LibraryFile) bool { return f.Metadata.Path == body.Cover }) {
		return httpx.Error(http.StatusInternalServerError, "Invalid cover path")
	}
	current, err := h.coverPath(ctx, ref)
	if err != nil {
		return err
	}
	if current == body.Cover {
		return httpx.JSON(w, r, coverResult{true, body.Cover})
	}
	if info, err := os.Stat(body.Cover); err != nil {
		return httpx.Internal("Cover path does not exist", err)
	} else if !info.Mode().IsRegular() {
		return httpx.Error(http.StatusInternalServerError, "Cover path is not a file")
	}
	ext, message := imageExt(body.Cover)
	if message != "" {
		return httpx.Error(http.StatusInternalServerError, message)
	}
	dir := h.coverDir(ref, h.settings.Server().StoreCoverWithItem)
	cover := body.Cover
	copied := false
	if dir == "" || !within(cover, []string{dir}) { // copy it into the folder covers live in
		source, err := os.Open(body.Cover)
		if err != nil {
			return httpx.Internal("Failed to copy cover to dir", err)
		}
		defer source.Close()
		if cover, err = h.storeCover(dir, ext, source); err != nil {
			return httpx.Internal("Failed to copy cover to dir", err)
		}
		copied = true
	}
	if err := h.changeCover(ctx, ref, &cover); err != nil {
		return err
	}
	if copied {
		h.coverStored(dir, ref.ID, ext)
	}
	return httpx.JSON(w, r, coverResult{true, cover})
}

// removeCover is LibraryItemController.deleteCover: the file stays, the item
// forgets it. Order: 404, 403, 400 for a media type without a table.
func (h *Handler) removeCover(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	ref, err := h.writable(r.Context(), user, r.PathValue("id"))
	if err != nil {
		return err
	}
	if ref.mediaTable() == "" {
		return httpx.BadRequest("")
	}
	if err := h.changeCover(r.Context(), ref, nil); err != nil {
		return err
	}
	return httpx.Status(w, http.StatusOK)
}

// changeCover sets the item's cover (nil clears it). When that changed the row,
// the item is stamped, its cached resizes dropped and item_updated sent.
func (h *Handler) changeCover(ctx context.Context, ref itemRef, cover *string) error {
	var changed int64
	if err := h.writeTx(ctx, func(ctx context.Context) error {
		now := db.Now()
		res, err := h.db.Exec(ctx, `UPDATE `+ref.mediaTable()+` SET coverPath = ?, updatedAt = ? WHERE id = ? AND COALESCE(coverPath, '') != COALESCE(?, '')`, cover, now, ref.MediaID, cover)
		if err != nil {
			return err
		}
		if changed, err = res.RowsAffected(); err != nil || changed == 0 {
			return err
		}
		return h.stampItem(ctx, ref.ID, now)
	}); err != nil {
		return err
	}
	if changed == 0 {
		return nil
	}
	purgeCoverCache(h.deps.CoverCacheDir, ref.ID)
	return h.announceHTTP(ctx, ref.ID)
}

// isRasterImage reports whether a Content-Type is an image/* type other than
// SVG, ignoring parameters and case ("image/svg+xml; charset=utf-8").
func isRasterImage(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && strings.HasPrefix(mediaType, "image/") && !strings.HasPrefix(mediaType, "image/svg")
}
