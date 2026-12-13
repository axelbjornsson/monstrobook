package library

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"monstrobook/internal/httpx"
	"monstrobook/internal/item"
)

// deleteItem removes one item in its own transaction and announces it; the
// caller sweeps the removal.
func (h *Handler) deleteItem(ctx context.Context, itemID string) (item.Removal, error) {
	var rem item.Removal
	err := h.db.Tx(ctx, func(ctx context.Context) (err error) {
		rem, err = h.deps.Items.DeleteRows(ctx, []string{itemID})
		return err
	})
	if err == nil {
		h.deps.Items.Announce(ctx, rem)
	}
	return rem, err
}

func (h *Handler) authorImageCacheDir() string {
	if h.deps.ImageCacheDir != "" {
		return h.deps.ImageCacheDir
	}
	if h.deps.Items != nil {
		if coverCache := h.deps.Items.CoverCacheDir(); coverCache != "" && filepath.Base(coverCache) == "covers" {
			return filepath.Join(filepath.Dir(coverCache), "images")
		}
	}
	return ""
}

func (h *Handler) purgeAuthorImageCache(authorID string) {
	cacheDir := h.authorImageCacheDir()
	if cacheDir == "" || authorID == "" {
		return
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), authorID) {
			if err := os.Remove(filepath.Join(cacheDir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				slog.Error("remove cached author image", "file", entry.Name(), "error", err)
			}
		}
	}
}

// remove is DELETE /api/libraries/{id} (LibraryController.delete, js:535-595):
// the library, its items, authors, series, collections and folders go in ONE
// transaction, playback sessions keep their rows without a library, and the
// other libraries are renumbered. Events and file cleanup follow the commit.
func (h *Handler) remove(w http.ResponseWriter, r *http.Request) error {
	ctx, id := r.Context(), r.PathValue("id")
	defer h.deps.Filters.Invalidate(id) // LibraryController.js:591
	view, err := h.view(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(http.StatusNotFound, "Library not found")
	}
	if err != nil {
		return httpx.Internal("database read failed", err)
	}
	var rem item.Removal
	var authors []struct {
		ID        string `db:"id"`
		ImagePath string `db:"imagePath"`
	}
	var itemCount int
	err = h.db.Tx(ctx, func(ctx context.Context) error {
		itemIDs, err := selectAll[string](ctx, h.db, `SELECT id FROM libraryItems WHERE libraryId = ?`, id)
		if err != nil {
			return err
		}
		itemCount = len(itemIDs)
		if rem, err = h.deps.Items.DeleteRows(ctx, itemIDs); err != nil {
			return err
		}
		if err := h.db.Select(ctx, &authors, `SELECT id, COALESCE(imagePath,'') AS imagePath FROM authors WHERE libraryId = ?`, id); err != nil {
			return err
		}
		seriesIDs, err := selectAll[string](ctx, h.db, `SELECT id FROM series WHERE libraryId = ?`, id)
		if err != nil {
			return err
		}
		collectionIDs, err := selectAll[string](ctx, h.db, `SELECT id FROM collections WHERE libraryId = ?`, id)
		if err != nil {
			return err
		}
		for chunk := range slices.Chunk(seriesIDs, 500) {
			if _, err := h.db.Exec(ctx, `DELETE FROM feeds WHERE entityType = 'series' AND entityId IN (?)`, chunk); err != nil {
				return err
			}
		}
		for chunk := range slices.Chunk(collectionIDs, 500) {
			if _, err := h.db.Exec(ctx, `DELETE FROM feeds WHERE entityType = 'collection' AND entityId IN (?)`, chunk); err != nil {
				return err
			}
		}
		for _, statement := range []string{
			`DELETE FROM authors WHERE libraryId = ?`,
			`DELETE FROM series WHERE libraryId = ?`,
			`DELETE FROM collectionBooks WHERE collectionId IN (SELECT id FROM collections WHERE libraryId = ?)`,
			`DELETE FROM collections WHERE libraryId = ?`,
			`UPDATE playbackSessions SET libraryId = NULL WHERE libraryId = ?`, // LibraryController.js:580
			`DELETE FROM libraryFolders WHERE libraryId = ?`,
			`DELETE FROM libraries WHERE id = ?`,
		} {
			if _, err = h.db.Exec(ctx, statement, id); err != nil {
				return err
			}
		}
		remaining, err := selectAll[string](ctx, h.db, `SELECT id FROM libraries ORDER BY displayOrder, id`)
		for order, libraryID := range remaining {
			if err == nil {
				_, err = h.db.Exec(ctx, `UPDATE libraries SET displayOrder = ? WHERE id = ?`, order+1, libraryID)
			}
		}
		return err
	})
	if err != nil {
		return httpx.Internal("database write failed", err)
	}
	slog.Info("removing library items in library", "items", itemCount, "library", view.Name) // LibraryController.js:557
	for _, a := range authors {
		if a.ImagePath != "" {
			if err := os.Remove(a.ImagePath); err != nil && !errors.Is(err, os.ErrNotExist) {
				slog.Warn("remove author image", "path", a.ImagePath, "error", err)
			}
		}
		h.purgeAuthorImageCache(a.ID)
	}
	h.changed(id)
	h.deps.Items.Announce(ctx, rem)
	h.emit.ToAll("library_removed", view)
	return httpx.JSON(w, r, view)
}

// removeIssues is DELETE /api/libraries/{id}/issues (admin only): it removes
// every item flagged missing or invalid, then the authors and series those
// items leave empty (LibraryController.js:650-722).
func (h *Handler) removeIssues(w http.ResponseWriter, r *http.Request, scope Scope) error {
	ctx := r.Context()
	if !isAdmin(scope.User) {
		return httpx.Forbidden()
	}
	itemIDs, err := selectAll[string](ctx, h.db, `SELECT id FROM libraryItems WHERE libraryId = ? AND (isMissing=1 OR isInvalid=1)`, scope.ID)
	if err != nil {
		return httpx.Internal("database read failed", err)
	}
	var all item.Removal
	defer func() {
		h.deps.Items.Sweep(ctx, all)
		h.deps.Filters.Invalidate(scope.ID) // LibraryController.js:727-730
	}()
	for _, id := range itemIDs {
		rem, err := h.deleteItem(ctx, id)
		if err != nil {
			return httpx.Internal("database write failed", err)
		}
		all.Add(rem)
	}
	return httpx.Status(w, http.StatusOK)
}
