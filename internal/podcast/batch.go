package podcast

import (
	"archive/zip"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/httpx"
	"monstrobook/internal/item"
)

// Batch episode routes (PodcastController batch*, v2.39.0). Each takes a
// non-empty list of {libraryItemId, episodeId} pairs without duplicates. Every
// requested podcast must be readable by the user (403); unknown items, items
// that are not podcasts and episodes of another podcast are skipped. Results
// keep the request order.

// episodeRef names one episode of one podcast item.
type episodeRef struct {
	LibraryItemID string `json:"libraryItemId"`
	EpisodeID     string `json:"episodeId"`
}

// episodeUpdate is an entry of POST /api/podcasts/episodes/batch/update.
type episodeUpdate struct {
	episodeRef
	Payload *episodePatch `json:"payload"`
}

// resolvedEpisode is a requested episode with its loaded item; index is the
// position of the entry in the request.
type resolvedEpisode struct {
	item    *item.Item
	episode item.Episode
	index   int
}

var (
	errInvalidBatch   = httpx.BadRequest("Invalid payload")
	errBatchForbidden = httpx.Forbidden()
)

// batchFailure passes the client errors of resolve through and answers any
// other failure as a 500 with the route's fixed upstream message.
func batchFailure(err error, message string) error {
	if errors.Is(err, errInvalidBatch) || errors.Is(err, errBatchForbidden) {
		return err
	}
	return httpx.Internal(message, err)
}

// checkRefs validates the pairs: none empty, no pair twice.
func checkRefs(refs []episodeRef) error {
	if len(refs) == 0 {
		return errInvalidBatch
	}
	seen := make(map[episodeRef]bool, len(refs))
	for _, ref := range refs {
		if ref.LibraryItemID == "" || ref.EpisodeID == "" || seen[ref] {
			return errInvalidBatch
		}
		seen[ref] = true
	}
	return nil
}

// resolve loads the podcast items the pairs name and returns the episodes
// found, in request order, with the number of podcast items found.
func (h *Handler) resolve(ctx context.Context, user *auth.Principal, refs []episodeRef) ([]resolvedEpisode, int, error) {
	if err := checkRefs(refs); err != nil {
		return nil, 0, err
	}
	items := map[string]*item.Item{}
	for _, ref := range refs {
		if _, done := items[ref.LibraryItemID]; done {
			continue
		}
		it, err := h.load(ctx, ref.LibraryItemID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			items[ref.LibraryItemID] = nil
			continue
		case err != nil:
			return nil, 0, err
		}
		if it.Podcast == nil {
			items[ref.LibraryItemID] = nil
			continue
		}
		if a := it.Access(); !user.CanAccessItem(a.LibraryID, a.Explicit, a.Tags) {
			return nil, 0, errBatchForbidden
		}
		items[ref.LibraryItemID] = it
	}
	podcasts := 0
	for _, it := range items {
		if it != nil {
			podcasts++
		}
	}
	var out []resolvedEpisode
	for i, ref := range refs {
		it := items[ref.LibraryItemID]
		if it == nil {
			continue
		}
		if ep, ok := episodeOf(it, ref.EpisodeID); ok {
			out = append(out, resolvedEpisode{it, ep, i})
		}
	}
	return out, podcasts, nil
}

// batchUser is the authenticated caller; nil answers 401.
func batchUser(r *http.Request) (*auth.Principal, error) {
	if user := auth.User(r.Context()); user != nil {
		return user, nil
	}
	return nil, httpx.Error(http.StatusUnauthorized, "")
}

// episodesBody is the body of the get, delete and download batch routes.
type episodesBody struct {
	Episodes []episodeRef `json:"episodes"`
}

func decodeEpisodes(w http.ResponseWriter, r *http.Request) ([]episodeRef, error) {
	body, err := httpx.Decode[episodesBody](w, r)
	if err != nil {
		return nil, errInvalidBatch
	}
	return body.Episodes, nil
}

// batchGet is POST /api/podcasts/episodes/batch/get: {episodes: [expanded episode]}.
func (h *Handler) batchGet(w http.ResponseWriter, r *http.Request) error {
	user, err := batchUser(r)
	if err != nil {
		return err
	}
	refs, err := decodeEpisodes(w, r)
	if err != nil {
		return err
	}
	found, _, err := h.resolve(r.Context(), user, refs)
	if err != nil {
		return batchFailure(err, "Failed to get episodes")
	}
	episodes := make([]item.EpisodeExpanded, len(found))
	for i, f := range found {
		episodes[i] = f.episode.Expanded(f.item.ID)
	}
	return httpx.JSON(w, r, struct {
		Episodes []item.EpisodeExpanded `json:"episodes"`
	}{episodes})
}

// batchUpdate is POST /api/podcasts/episodes/batch/update (update
// permission): the body is a list of {libraryItemId, episodeId, payload}, each
// payload a PATCH /api/podcasts/{id}/episode/{episodeId} body. Changes are
// saved in one transaction; each changed podcast gets one item_updated.
func (h *Handler) batchUpdate(w http.ResponseWriter, r *http.Request) error {
	user, err := batchUser(r)
	if err != nil {
		return err
	}
	if !user.CanUpdate() {
		slog.Warn("user attempted to batch update episodes without permission", "user", db.Val(user.Username))
		return httpx.Forbidden()
	}
	entries, err := httpx.DecodeLimit[[]episodeUpdate](w, r, 8<<20)
	if err != nil {
		return errInvalidBatch
	}
	refs := make([]episodeRef, len(entries))
	for i, e := range entries {
		if e.Payload == nil {
			return errInvalidBatch
		}
		refs[i] = e.episodeRef
	}
	ctx := r.Context()
	found, _, err := h.resolve(ctx, user, refs)
	if err != nil {
		return batchFailure(err, "Failed to update episodes")
	}
	if len(found) == 0 {
		return httpx.Error(http.StatusNotFound, "Episodes not found")
	}
	updates := 0
	var changedItems []string
	err = h.db.Tx(ctx, func(ctx context.Context) error {
		updates, changedItems = 0, nil
		for _, f := range found {
			var row db.PodcastEpisode
			if err := h.db.Get(ctx, &row, `SELECT * FROM podcastEpisodes WHERE id=?`, f.episode.ID); err != nil {
				return err
			}
			before := row
			entries[f.index].Payload.apply(&row)
			if reflect.DeepEqual(before, row) {
				continue
			}
			row.UpdatedAt = db.Now()
			if err := h.db.Update(ctx, "podcastEpisodes", &row, patchedColumns...); err != nil {
				return err
			}
			updates++
			changedItems = appendUnique(changedItems, f.item.ID)
		}
		return nil
	})
	if err != nil {
		return httpx.Internal("Failed to update episodes", err)
	}
	for _, id := range changedItems {
		h.announce(ctx, id)
	}
	return httpx.JSON(w, r, struct {
		Success bool `json:"success"`
		Updates int  `json:"updates"`
	}{true, updates})
}

func appendUnique(ids []string, id string) []string {
	if slices.Contains(ids, id) {
		return ids
	}
	return append(ids, id)
}

// batchDelete is POST /api/podcasts/episodes/batch/delete[?hard=1] (delete
// permission): the episodes, their progress, playlist entries and library
// files go in one transaction; hard=1 also removes the audio files. Each
// changed podcast gets one item_updated.
func (h *Handler) batchDelete(w http.ResponseWriter, r *http.Request) error {
	user, err := batchUser(r)
	if err != nil {
		return err
	}
	if !user.CanDelete() {
		slog.Warn("user attempted to batch delete episodes without permission", "user", db.Val(user.Username))
		return httpx.Forbidden()
	}
	refs, err := decodeEpisodes(w, r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	found, _, err := h.resolve(ctx, user, refs)
	if err != nil {
		return batchFailure(err, "Failed to delete episodes")
	}
	if len(found) == 0 {
		return httpx.Error(http.StatusNotFound, "Episodes not found")
	}
	var groups []episodeGroup
	index := map[string]int{} // item id -> position in groups
	for _, f := range found {
		i, ok := index[f.item.ID]
		if !ok {
			i = len(groups)
			index[f.item.ID] = i
			groups = append(groups, episodeGroup{item: f.item})
		}
		groups[i].episodes = append(groups[i].episodes, f.episode)
	}
	if err := h.deleteEpisodes(ctx, groups); err != nil {
		return httpx.Internal("Failed to delete episodes", err)
	}
	if r.URL.Query().Get("hard") == "1" {
		for _, g := range groups {
			for _, ep := range g.episodes {
				h.removeEpisodeFile(g.item, ep)
			}
		}
	}
	for _, g := range groups {
		slog.Info("batch deleted episodes", "podcast", db.Val(g.item.Podcast.Title), "count", len(g.episodes))
		h.announce(ctx, g.item.ID)
	}
	return httpx.JSON(w, r, struct {
		Success bool `json:"success"`
		Removed int  `json:"removed"`
	}{true, len(found)})
}

// batchDownload is POST /api/podcasts/episodes/batch/download (download
// permission): the audio files as a stored zip named
// PodcastEpisodes-<ms>.zip. Episodes of more than one podcast are put in a
// folder per podcast; a repeated name gets " (2)", " (3)" and so on.
func (h *Handler) batchDownload(w http.ResponseWriter, r *http.Request) error {
	user, err := batchUser(r)
	if err != nil {
		return err
	}
	if !user.CanDownload() {
		slog.Warn("user attempted to download episodes without permission", "user", db.Val(user.Username))
		return httpx.Forbidden()
	}
	refs, err := decodeEpisodes(w, r)
	if err != nil {
		return err
	}
	found, podcasts, err := h.resolve(r.Context(), user, refs)
	if err != nil {
		return batchFailure(err, "Download failed")
	}
	type entry struct{ path, name string }
	var entries []entry
	used := map[string]bool{}
	for _, f := range found {
		file := f.episode.AudioFile.V
		if file.Metadata.Path == "" {
			continue
		}
		name := cmp.Or(file.Metadata.Filename, filepath.Base(file.Metadata.Path))
		if podcasts > 1 {
			name = filepath.Base(db.Val(f.item.Path)) + "/" + name
		}
		entries = append(entries, entry{file.Metadata.Path, uniqueZipName(used, name)})
	}
	if len(entries) == 0 {
		slog.Warn("no downloadable episode files found", "user", db.Val(user.Username))
		return httpx.Error(http.StatusNotFound, "No downloadable episode files found")
	}
	// A file that cannot be read fails before anything is sent
	// (zipHelpers.handleDownloadError): missing is a 404, anything else a 500.
	for _, e := range entries {
		info, err := os.Stat(e.path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return httpx.Error(http.StatusNotFound, "File not found")
		case err != nil:
			return httpx.Internal("Download failed", err)
		case info.IsDir():
			return httpx.Internal("Download failed", errors.New("episode audio path is a directory"))
		}
	}
	filename := "PodcastEpisodes-" + strconv.FormatInt(time.Now().UnixMilli(), 10) + ".zip"
	slog.Info("episode zip download", "user", db.Val(user.Username), "episodes", len(entries), "file", filename)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.WriteHeader(http.StatusOK)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush() // no Content-Length: the archive is streamed
	}
	archive := zip.NewWriter(w)
	for _, e := range entries {
		if err := addFileToZip(archive, e.path, e.name); err != nil {
			// The status is sent; log and end the archive.
			slog.Error("episode zip download", "path", e.path, "error", err)
			break
		}
	}
	_ = archive.Close() // a client that went away is not a server error
	return nil
}

// uniqueZipName is name, or name with " (n)" before its extension when used.
func uniqueZipName(used map[string]bool, name string) string {
	candidate := name
	ext := path.Ext(name)
	for n := 2; used[candidate]; n++ {
		candidate = strings.TrimSuffix(name, ext) + " (" + strconv.Itoa(n) + ")" + ext
	}
	used[candidate] = true
	return candidate
}

func addFileToZip(archive *zip.Writer, file, name string) error {
	source, err := os.Open(file)
	if err != nil {
		return err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return err
	}
	header := &zip.FileHeader{Name: name, Method: zip.Store, Modified: info.ModTime()}
	header.SetMode(info.Mode())
	out, err := archive.CreateHeader(header)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, source)
	return err
}
