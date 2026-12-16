package admin

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"unicode/utf16"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/httpx"
)

const maxUploadBytes = 20 << 30 // one request: whole audiobooks are uploaded here

// Upload failures that answer JSON {code, error, ...} (server/utils/uploadPath.js,
// v2.39.0). Older failures keep their plain-text answers.
const (
	uploadPathExists        = "UPLOAD_PATH_EXISTS"
	uploadLibraryItemExists = "UPLOAD_LIBRARY_ITEM_EXISTS"
	uploadDuplicateFileName = "UPLOAD_DUPLICATE_FILENAME"
	uploadFolderNotWritable = "UPLOAD_FOLDER_NOT_WRITABLE"
)

// uploadError is a coded upload failure, answered as JSON.
type uploadError struct {
	status           int
	code, message    string
	libraryItemTitle *string
}

func (e *uploadError) Error() string { return e.message }

func (e *uploadError) write(w http.ResponseWriter, r *http.Request) error {
	return httpx.JSONStatus(w, r, e.status, struct {
		Code             string  `json:"code"`
		Error            string  `json:"error"`
		LibraryItemTitle *string `json:"libraryItemTitle,omitempty"`
	}{e.code, e.message, e.libraryItemTitle})
}

var (
	errUploadPathExists  = &uploadError{status: http.StatusConflict, code: uploadPathExists, message: "File already exists"}
	errUploadNotWritable = &uploadError{status: http.StatusForbidden, code: uploadFolderNotWritable, message: "Cannot write to this library folder"}
	errUploadInvalidPath = httpx.BadRequest("Invalid upload path")
)

// notWritable maps a permission failure of mkdir, open or write to the coded
// 403; any other error is returned unchanged.
func notWritable(err error) error {
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS) {
		return errUploadNotWritable
	}
	return err
}

// uploadFile is one posted file and its sanitized name.
type uploadFile struct {
	header *multipart.FileHeader
	name   string
}

// upload stores the posted files in <library folder>/<author>/<series>/<title>
// (MiscController.handleUpload, v2.39.0). A new folder is created; an existing
// one takes files only from a user with the update permission, and an existing
// file is replaced only when the form sets overwrite ("true" or "1") and the
// user may update and delete. A failure removes what this request wrote.
func (h *Handler) upload(w http.ResponseWriter, r *http.Request) error {
	err := h.storeUpload(w, r)
	var coded *uploadError
	if errors.As(err, &coded) {
		slog.Warn("upload refused", "status", coded.status, "reason", coded.message)
		return coded.write(w, r)
	}
	return err
}

func (h *Handler) storeUpload(w http.ResponseWriter, r *http.Request) error {
	user := auth.User(r.Context())
	if !user.CanUpload() {
		return httpx.Forbidden()
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	err := r.ParseMultipartForm(32 << 20)
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll() //nolint:errcheck // temp files of a finished request
	}
	if err != nil {
		return httpx.BadRequest("")
	}
	fields := slices.Sorted(maps.Keys(r.MultipartForm.File))
	var files []uploadFile
	for _, field := range fields {
		for _, header := range r.MultipartForm.File[field] {
			files = append(files, uploadFile{header, sanitizeUploadName(header.Filename)})
		}
	}
	if len(files) == 0 {
		return httpx.BadRequest("")
	}
	title, libraryID, folderID := r.FormValue("title"), r.FormValue("library"), r.FormValue("folder")
	if title == "" || libraryID == "" || folderID == "" {
		return httpx.BadRequest("Invalid request body")
	}
	overwrite := r.FormValue("overwrite") == "true" || r.FormValue("overwrite") == "1"
	if overwrite && (!user.CanUpdate() || !user.CanDelete()) {
		slog.Warn("user attempted to upload with overwrite without permission", "username", db.Val(user.Username))
		return httpx.Forbidden()
	}
	ctx := r.Context()
	var library db.Library
	if err := h.db.Get(ctx, &library, "SELECT * FROM libraries WHERE id = ?", libraryID); err != nil {
		return notFoundOr(err, "Library not found")
	}
	if !user.IsAdmin() && !user.CanAccessLibrary(libraryID) {
		return httpx.Forbidden()
	}
	var folder db.LibraryFolder
	if err := h.db.Get(ctx, &folder, "SELECT * FROM libraryFolders WHERE id = ? AND libraryId = ?", folderID, libraryID); err != nil {
		return notFoundOr(err, "Folder not found")
	}
	// A title that sanitizes to nothing must not fall through to the author
	// folder or the library folder.
	cleanTitle := sanitizeUploadName(title)
	if cleanTitle == "" {
		return errUploadInvalidPath
	}
	root := db.Val(folder.Path)
	dir := root
	if db.Val(library.MediaType) != "podcast" { // podcasts are one folder deep
		for _, part := range []string{r.FormValue("author"), r.FormValue("series")} {
			if part = sanitizeUploadName(part); part != "" {
				dir = filepath.Join(dir, part)
			}
		}
	}
	dir = filepath.Join(dir, cleanTitle)

	existing, err := h.checkUploadDestination(ctx, user, root, dir, files, overwrite)
	if err != nil {
		return err
	}
	createdDir := existing == nil
	var firstCreated string
	if createdDir {
		if firstCreated, err = createUploadDir(dir); err != nil {
			return err
		}
	}
	var createdFiles []string
	for _, f := range files {
		target := filepath.Join(dir, f.name)
		if !overwrite {
			if err := reserveUploadFile(target); err != nil {
				rollbackUpload(dir, firstCreated, createdDir, createdFiles)
				return err
			}
			createdFiles = append(createdFiles, target)
		} else if !existing[f.name] {
			createdFiles = append(createdFiles, target)
		}
		if err := writeUpload(f.header, target); err != nil {
			slog.Error("failed to upload", "path", target, "error", err)
			rollbackUpload(dir, firstCreated, createdDir, createdFiles)
			if err = notWritable(err); errors.Is(err, errUploadNotWritable) {
				return err
			}
			return httpx.Internal("", err)
		}
	}
	slog.Info("uploaded files", "count", len(files), "dir", dir)
	return httpx.Status(w, http.StatusOK)
}

// checkUploadDestination refuses an upload that must not be written
// (assertUploadDestination). It returns nil when dir does not exist yet, else
// the set of file names that exist and will be overwritten.
func (h *Handler) checkUploadDestination(ctx context.Context, user *auth.Principal, root, dir string, files []uploadFile, overwrite bool) (map[string]bool, error) {
	// The library folder itself is not an item folder.
	if rel, err := filepath.Rel(root, dir); err != nil || rel == "." || !filepath.IsLocal(rel) {
		return nil, errUploadInvalidPath
	}
	seen := map[string]bool{}
	for _, f := range files {
		if f.name == "" {
			return nil, httpx.BadRequest("Invalid file name")
		}
		key := strings.ToLower(f.name)
		if seen[key] {
			return nil, &uploadError{status: http.StatusConflict, code: uploadDuplicateFileName, message: "Duplicate file name in upload"}
		}
		seen[key] = true
	}
	if title, found, err := h.parentLibraryItem(ctx, root, dir); err != nil {
		return nil, err
	} else if found {
		return nil, &uploadError{status: http.StatusConflict, code: uploadLibraryItemExists, message: "Library item exists: " + title, libraryItemTitle: &title}
	}
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case errors.Is(err, syscall.ENOTDIR):
		return nil, errUploadPathExists
	case err != nil:
		return nil, notWritable(err)
	case !info.IsDir():
		return nil, errUploadPathExists
	case !user.CanUpdate():
		return nil, httpx.Forbidden()
	}
	if access, found, err := h.itemAccessAt(ctx, dir); err != nil {
		return nil, err
	} else if found && !user.CanAccessItem(db.Val(access.LibraryID), bool(access.Explicit), access.Tags.V) {
		return nil, httpx.Forbidden()
	}
	existing := map[string]bool{}
	for _, f := range files {
		info, err := os.Lstat(filepath.Join(dir, f.name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, notWritable(err)
		}
		if info.IsDir() || info.Mode()&fs.ModeSymlink != 0 || !overwrite {
			return nil, errUploadPathExists
		}
		existing[f.name] = true
	}
	return existing, nil
}

// pathGOOS selects the path comparison; tests set it to check the macOS SQL.
var pathGOOS = runtime.GOOS

// pathMatch is the SQL condition matching column (a library item path)
// against paths: case-insensitive on macOS, whose file systems are. Like
// upstream libraryItemPathWhere it applies SQLite's lower() to both sides, so
// both use the same case folding.
func pathMatch(column string, paths []string) (string, []any) {
	if pathGOOS != "darwin" {
		return column + " IN (?)", []any{paths}
	}
	args := make([]any, len(paths))
	for i, p := range paths {
		args[i] = p
	}
	placeholders := strings.TrimSuffix(strings.Repeat("lower(?), ", len(paths)), ", ")
	return "lower(" + column + ") IN (" + placeholders + ")", args
}

// parentLibraryItem finds a library item one or two folders above dir (below
// root) that an upload into dir would nest inside (issue #4146); "" is an
// item without a title.
func (h *Handler) parentLibraryItem(ctx context.Context, root, dir string) (title string, found bool, err error) {
	rel, err := filepath.Rel(root, dir)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false, nil
	}
	rel = filepath.ToSlash(rel)
	if !strings.Contains(rel, "/") {
		return "", false, nil
	}
	parent := path.Dir(rel)
	paths := []string{filepath.ToSlash(filepath.Join(root, parent))}
	if strings.Contains(parent, "/") {
		paths = append(paths, filepath.ToSlash(filepath.Join(root, path.Dir(parent))))
	}
	cond, args := pathMatch("path", paths)
	var t *string
	switch err := h.db.Get(ctx, &t, "SELECT title FROM libraryItems WHERE "+cond+" LIMIT 1", args...); {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, httpx.Internal("", err)
	}
	return db.Val(t), true, nil
}

type itemAccess struct {
	LibraryID *string           `db:"libraryId"`
	Explicit  db.Bool           `db:"explicit"`
	Tags      db.JSON[[]string] `db:"tags"`
}

// itemAccessAt reads what CanAccessItem needs of the library item stored at dir.
func (h *Handler) itemAccessAt(ctx context.Context, dir string) (itemAccess, bool, error) {
	cond, args := pathMatch("li.path", []string{filepath.ToSlash(dir)})
	var a itemAccess
	err := h.db.Get(ctx, &a, `SELECT li.libraryId, COALESCE(b.explicit, p.explicit) AS explicit, COALESCE(b.tags, p.tags) AS tags
		FROM libraryItems li
		LEFT JOIN books b ON li.mediaType = 'book' AND b.id = li.mediaId
		LEFT JOIN podcasts p ON li.mediaType = 'podcast' AND p.id = li.mediaId
		WHERE `+cond+` LIMIT 1`, args...)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return a, false, nil
	case err != nil:
		return a, false, httpx.Internal("", err)
	}
	return a, true, nil
}

// createUploadDir creates dir and returns the first missing ancestor it had to
// create ("" when only dir itself was new). The last mkdir is not recursive,
// so a folder another request made in between is a conflict, not ours to
// remove later.
func createUploadDir(dir string) (string, error) {
	parent := filepath.Dir(dir)
	first := firstMissing(parent)
	err := os.MkdirAll(parent, 0o755)
	if err == nil {
		err = os.Mkdir(dir, 0o755)
	}
	if err != nil {
		removeEmptyCreated(parent, first)
		if errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENOTDIR) {
			return "", errUploadPathExists
		}
		if err = notWritable(err); errors.Is(err, errUploadNotWritable) {
			return "", err
		}
		return "", httpx.Internal("", err)
	}
	return first, nil
}

// firstMissing is the highest ancestor of dir (or dir) that does not exist;
// "" when dir exists.
func firstMissing(dir string) string {
	missing := ""
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(d); err == nil {
			return missing
		}
		missing = d
		if filepath.Dir(d) == d {
			return missing
		}
	}
}

// removeEmptyCreated removes empty folders from deepest up to first, which
// this request created; folders that already existed are left alone.
func removeEmptyCreated(deepest, first string) {
	if first == "" {
		return
	}
	for d := deepest; ; d = filepath.Dir(d) {
		if rel, err := filepath.Rel(first, d); err != nil || !filepath.IsLocal(rel) {
			return
		}
		if err := os.Remove(d); err != nil { // fails on a folder that is not empty
			return
		}
		if d == first {
			return
		}
	}
}

// reserveUploadFile creates target empty, failing when it exists, so a
// concurrent upload cannot overwrite it.
func reserveUploadFile(target string) error {
	f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.EISDIR) {
			return errUploadPathExists
		}
		if err = notWritable(err); errors.Is(err, errUploadNotWritable) {
			return err
		}
		return httpx.Internal("", err)
	}
	return f.Close()
}

// rollbackUpload removes what a failed upload wrote: the folder it created
// with its empty created parents, or else only the files it created.
func rollbackUpload(dir, firstCreated string, createdDir bool, createdFiles []string) {
	if createdDir {
		if err := os.RemoveAll(dir); err != nil {
			slog.Error("failed to remove partial upload", "dir", dir, "error", err)
		}
		removeEmptyCreated(filepath.Dir(dir), firstCreated)
		return
	}
	for _, f := range createdFiles {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Error("failed to remove partial upload file", "path", f, "error", err)
		}
	}
}

// notFoundOr answers a missing row as 404 with message, anything else as 500.
func notFoundOr(err error, message string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(http.StatusNotFound, message)
	}
	return httpx.Internal("", err)
}

func writeUpload(header *multipart.FileHeader, path string) error {
	in, err := header.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(path), "upload-*.tmp")
	if err != nil {
		return err
	}
	temp := tmp.Name()
	closed := false
	cleanup := true
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if cleanup {
			_ = os.Remove(temp)
		}
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	closed = true
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

var (
	illegalUploadChars = regexp.MustCompile(`[/?<>\\:*|"\x00-\x1f\x80-\x9f]`)
	spaceRun           = regexp.MustCompile(`\s+`)
	reservedUploadName = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\..*)?$`)
)

// sanitizeUploadName is sanitize-filename plus upstream's length cut (255
// UTF-16 units, the extension kept); the result names a folder or file on
// disk. It returns "" for a name that cannot be used.
func sanitizeUploadName(name string) string {
	name = strings.Replace(name, ":", " - ", 1)
	name = illegalUploadChars.ReplaceAllString(name, "")
	if strings.Trim(name, ".") == "" || reservedUploadName.MatchString(name) {
		return ""
	}
	name = spaceRun.ReplaceAllString(strings.TrimRight(name, ". "), " ")
	if utf16Len(name) > 255 {
		ext := filepath.Ext(name)
		if utf16Len(ext) >= 255 {
			// An extension that leaves no room for a base is cut with the name.
			return strings.TrimSpace(cutUTF16(name, 255))
		}
		name = strings.TrimSpace(cutUTF16(strings.TrimSuffix(name, ext), 255-utf16Len(ext))) + ext
	}
	return name
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// cutUTF16 shortens s on a rune boundary to at most max UTF-16 units in O(max).
func cutUTF16(s string, max int) string {
	n := 0
	for i, r := range s {
		rl := utf16.RuneLen(r)
		if n+rl > max {
			return s[:i]
		}
		n += rl
	}
	return s
}
