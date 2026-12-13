package author

import (
	"log/slog"
	"net/http"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/httpx"
)

// delete is AuthorController.delete (js:233-258): the author row goes, its
// books lose the link and their metadata.json is rewritten.
func (h *Handler) delete(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	ctx := r.Context()
	a, err := h.load(r, user)
	if err != nil {
		return err
	}
	slog.Info("removing author", "name", db.Val(a.Name))
	itemIDs, err := h.bookItems(ctx, a.ID)
	if err != nil {
		return httpx.Internal("database read failed", err)
	}
	if _, err := h.db.Exec(ctx, `DELETE FROM authors WHERE id = ?`, a.ID); err != nil {
		return httpx.Internal("database write failed", err)
	}
	h.removeAuthorImages(a)
	h.deps.Filters.Invalidate(db.Val(a.LibraryID))
	h.emit.ToAll("author_removed", viewOf(a, nil))
	if err := h.writeMetadata(ctx, itemIDs); err != nil {
		return httpx.Internal("metadata file write failed", err)
	}
	return httpx.Status(w, http.StatusOK)
}
