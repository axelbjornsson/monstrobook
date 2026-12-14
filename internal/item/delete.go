package item

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/httpx"
)

// Removal is what deleting items' rows left to do once the transaction that
// deleted them committed: Announce it, then Sweep the parents.
type Removal struct {
	refs            []itemRef
	authors, series []string // parents to sweep
	closedFeeds     []feedView
	playlists       []PlaylistChange
}

// delete is LibraryItemController.delete (js:114-150). Order: 404, 403
// (library/content, then delete permission), 400 for a media type without a table.
func (h *Handler) delete(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	ctx := r.Context()
	ref, err := h.readable(ctx, user, r.PathValue("id"))
	if err != nil {
		return err
	}
	if !user.CanDelete() {
		return httpx.Forbidden()
	}
	if ref.mediaTable() == "" {
		return httpx.BadRequest("")
	}
	var files func(context.Context, itemRef)
	if r.URL.Query().Get("hard") == "1" {
		files = h.removeFiles
	}
	rem, err := h.deleteItem(ctx, ref, files)
	if err != nil {
		return httpx.Internal("database write failed", err)
	}
	h.sweepAuthors(ctx, rem.authors)
	h.sweepSeries(ctx, rem.series)
	h.deps.Filters.Invalidate(ref.LibraryID) // Database.resetLibraryIssuesFilterData
	return httpx.Status(w, http.StatusOK)
}

// deleteItem removes the item and then, in upstream's order, announces changed
// playlists and closed feeds, drops the cover cache and item metadata, runs
// files (nil keeps the files on disk) and announces item_removed. The caller
// sweeps the authors and series it returns.
func (h *Handler) deleteItem(ctx context.Context, ref itemRef, files func(context.Context, itemRef)) (Removal, error) {
	slog.Info("deleting library item", "path", ref.Path, "id", ref.ID)
	var rem Removal
	err := h.db.Tx(ctx, func(ctx context.Context) error {
		var err error
		rem, err = h.deleteRows(ctx, []itemRef{ref})
		return err
	})
	if err != nil {
		return Removal{}, err
	}
	h.announceRemoval(ctx, rem, files)
	return rem, nil
}

// DeleteRows removes the items and what hangs off them (feeds, progress,
// playlist entries, shares, author and series links, media rows) inside the
// caller's transaction: ctx must carry it, so the deletion commits or rolls
// back with the caller's other writes. Unknown ids are skipped. Nothing is
// announced; call Announce and Sweep after the commit.
func (h *Handler) DeleteRows(ctx context.Context, itemIDs []string) (Removal, error) {
	refs, err := selectIn[itemRef](ctx, h.db, `SELECT `+itemRefColumns+` FROM libraryItems li WHERE li.id IN (?)`, "", itemIDs)
	if err != nil {
		return Removal{}, err
	}
	pos := make(map[string]int, len(itemIDs))
	for i, id := range itemIDs {
		pos[id] = i
	}
	slices.SortFunc(refs, func(a, b itemRef) int { return cmp.Compare(pos[a.ID], pos[b.ID]) })
	return h.deleteRows(ctx, refs)
}

// Add merges the removal of another deletion into r, for one Sweep of several.
func (r *Removal) Add(o Removal) {
	r.refs = append(r.refs, o.refs...)
	r.authors, r.series = append(r.authors, o.authors...), append(r.series, o.series...)
	r.closedFeeds, r.playlists = append(r.closedFeeds, o.closedFeeds...), append(r.playlists, o.playlists...)
}

// Announce does what follows the commit of DeleteRows: the changed playlists,
// then per item its closed feeds, the cover cache and item metadata, and
// item_removed.
func (h *Handler) Announce(ctx context.Context, rem Removal) { h.announceRemoval(ctx, rem, nil) }

// Sweep removes the authors and then the series the deleted books left empty.
func (h *Handler) Sweep(ctx context.Context, rem Removal) {
	h.sweepAuthors(ctx, rem.authors)
	h.sweepSeries(ctx, rem.series)
}

func (h *Handler) announceRemoval(ctx context.Context, rem Removal, files func(context.Context, itemRef)) {
	h.announcePlaylists(ctx, rem.playlists)
	for _, ref := range rem.refs {
		for _, feed := range rem.closedFeeds {
			if db.Val(feed.EntityID) == ref.ID {
				h.emit.ToAdmins("rss_feed_closed", feed)
			}
		}
		purgeCoverCache(h.deps.CoverCacheDir, ref.ID)
		if h.deps.ItemMetadataDir != "" {
			if err := os.RemoveAll(filepath.Join(h.deps.ItemMetadataDir, ref.ID)); err != nil {
				slog.Warn("remove item metadata", "id", ref.ID, "error", err)
			}
		}
		if files != nil {
			files(ctx, ref)
		}
		if ref.MediaType == "podcast" && h.deps.ScheduleChanged != nil {
			h.deps.ScheduleChanged(ctx, ref.ID)
		}
		h.emit.ToAll("item_removed", removed{ref.ID, ref.LibraryID})
	}
}

// deleteRows removes the items and what hangs off them inside the caller's
// transaction (ApiRouter.handleDeleteLibraryItem, ApiRouter.js:373-407).
func (h *Handler) deleteRows(ctx context.Context, refs []itemRef) (Removal, error) {
	rem := Removal{refs: refs}
	var itemIDs, bookIDs, podcastIDs []string
	for _, ref := range refs {
		itemIDs = append(itemIDs, ref.ID)
		switch ref.MediaType {
		case "book":
			bookIDs = append(bookIDs, ref.MediaID)
		case "podcast":
			podcastIDs = append(podcastIDs, ref.MediaID)
		}
	}
	var err error
	if rem.authors, err = selectIn[string](ctx, h.db, `SELECT authorId FROM bookAuthors WHERE bookId IN (?) AND authorId IS NOT NULL`, "", bookIDs); err != nil {
		return Removal{}, err
	}
	if rem.series, err = selectIn[string](ctx, h.db, `SELECT seriesId FROM bookSeries WHERE bookId IN (?) AND seriesId IS NOT NULL`, "", bookIDs); err != nil {
		return Removal{}, err
	}
	episodes, err := selectIn[string](ctx, h.db, `SELECT id FROM podcastEpisodes WHERE podcastId IN (?)`, "", podcastIDs)
	if err != nil {
		return Removal{}, err
	}
	mediaIDs := append(slices.Clone(bookIDs), episodes...)
	for _, id := range itemIDs {
		closed, err := h.closeFeeds(ctx, id)
		if err != nil {
			return Removal{}, err
		}
		rem.closedFeeds = append(rem.closedFeeds, closed...)
	}
	if err = execIn(ctx, h.db, `DELETE FROM mediaProgresses WHERE mediaItemId IN (?)`, mediaIDs); err != nil {
		return Removal{}, err
	}
	if rem.playlists, err = RemoveFromPlaylists(ctx, h.db, mediaIDs); err != nil {
		return Removal{}, err
	}
	// The media rows go with their shares; an empty id list matches nothing.
	for _, statement := range []struct {
		query string
		ids   []string
	}{
		{`DELETE FROM mediaItemShares WHERE mediaItemId IN (?)`, mediaIDs},
		{`DELETE FROM bookAuthors WHERE bookId IN (?)`, bookIDs},
		{`DELETE FROM bookSeries WHERE bookId IN (?)`, bookIDs},
		{`DELETE FROM books WHERE id IN (?)`, bookIDs},
		{`DELETE FROM podcastEpisodes WHERE podcastId IN (?)`, podcastIDs},
		{`DELETE FROM podcasts WHERE id IN (?)`, podcastIDs},
		{`DELETE FROM libraryItems WHERE id IN (?)`, itemIDs},
	} {
		if err = execIn(ctx, h.db, statement.query, statement.ids); err != nil {
			return Removal{}, err
		}
	}
	return rem, nil
}

// removeFiles deletes a hard-deleted item's path when it lies inside one of the
// library's folders; failures are logged (LibraryItemController.js:134-139).
func (h *Handler) removeFiles(ctx context.Context, ref itemRef) {
	if ref.Path == "" || !h.inLibrary(ctx, ref.Path, ref.LibraryID) {
		return
	}
	slog.Info("deleting library item from file system", "path", ref.Path)
	if err := os.RemoveAll(ref.Path); err != nil {
		slog.Error("delete library item from file system", "path", ref.Path, "error", err)
	}
}

// within reports whether target, with symlinks resolved, lies inside one of roots.
func within(target string, roots []string) bool {
	resolved, err := resolve(target)
	if err != nil {
		return false
	}
	for _, root := range roots {
		base, err := resolve(root)
		if err != nil {
			continue
		}
		if rel, err := filepath.Rel(base, resolved); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func resolve(path string) (string, error) {
	if path == "" { // Abs("") is the working directory, never a library path
		return "", errors.New("empty path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// purgeCoverCache removes the cached cover variants of itemID.
func purgeCoverCache(dir, itemID string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), itemID+"_") {
			_ = os.Remove(filepath.Join(dir, entry.Name())) // a stale cache file is harmless
		}
	}
}
