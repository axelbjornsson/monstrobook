package item

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
)

// removed is the payload of item_removed, author_removed, and series_removed.
type removed struct {
	ID        string `json:"id"`
	LibraryID string `json:"libraryId"`
}

// EventLibraryID scopes item_removed, author_removed, and series_removed
// broadcasts to users who can access the library.
func (r removed) EventLibraryID() string { return r.LibraryID }

// orphan is a parent row a sweep deleted.
type orphan struct {
	RowID     int64  `db:"rowid"`
	ID        string `db:"id"`
	LibraryID string `db:"libraryId"`
}

// feedView is Feed.toOldJSONMinified (Feed.js:677): the feed of an item or
// series in rss_feed_closed and in the item's rssFeed. Every column is
// nullable, so a NULL encodes as null.
type feedView struct {
	ID         string   `json:"id"`
	EntityType *string  `json:"entityType"`
	EntityID   *string  `json:"entityId"`
	FeedURL    *string  `json:"feedUrl"`
	Meta       feedMeta `json:"meta"`
}

// feedMeta is the meta object of feedView.
type feedMeta struct {
	Title           *string `json:"title"`
	Description     *string `json:"description"`
	PreventIndexing *bool   `json:"preventIndexing"`
	OwnerName       *string `json:"ownerName"`
	OwnerEmail      *string `json:"ownerEmail"`
}

// feedRow is the part of a feeds row feedView carries.
type feedRow struct {
	ID              string  `db:"id"`
	EntityType      *string `db:"entityType"`
	EntityID        *string `db:"entityId"`
	FeedURL         *string `db:"feedURL"`
	Title           *string `db:"title"`
	Description     *string `db:"description"`
	PreventIndexing *bool   `db:"preventIndexing"`
	OwnerName       *string `db:"ownerName"`
	OwnerEmail      *string `db:"ownerEmail"`
}

// sweepAuthors is ApiRouter.checkRemoveAuthorsWithNoBooks (ApiRouter.js:
// 480-520): an author with no book and no asin, description or image is
// removed and announced with author_removed.
func (h *Handler) sweepAuthors(ctx context.Context, ids []string) {
	guard := `COALESCE(asin,'')='' AND COALESCE(description,'')='' AND COALESCE(imagePath,'')='' AND `
	h.sweep(ctx, "authors", "bookAuthors", "authorId", guard, ids, "author_removed")
}

// sweepSeries is ApiRouter.checkRemoveEmptySeries (ApiRouter.js:417-478): an
// empty series is removed, announced with series_removed and loses its open
// RSS feeds, each announced with rss_feed_closed.
func (h *Handler) sweepSeries(ctx context.Context, ids []string) {
	removedIDs := h.sweep(ctx, "series", "bookSeries", "seriesId", "", ids, "series_removed")
	if len(removedIDs) == 0 {
		return
	}
	closed, err := h.closeFeeds(context.WithoutCancel(ctx), removedIDs)
	if err != nil {
		slog.Error("close feeds of removed series", "count", len(removedIDs), "error", err)
	}
	for _, feed := range closed {
		h.emit.ToAdmins("rss_feed_closed", feed)
	}
}

// sweep deletes the parents in ids that no junction row references (and that
// pass guard) in chunked statements, so a book linked by a concurrent request
// between "is it orphaned?" and the delete keeps its parent. Only rows these
// statements removed are announced and drop their library's filter menus. It runs after the edit
// committed and ignores the request's cancellation: a client that disconnects
// must not leave orphans. It returns the removed ids in creation order.
func (h *Handler) sweep(ctx context.Context, parent, junction, col, guard string, ids []string, event string) []string {
	ids = uniqueNonEmpty(ids)
	if len(ids) == 0 {
		return nil
	}
	var orphans []orphan
	query := `DELETE FROM ` + parent + ` WHERE id IN (?) AND ` + guard + `NOT EXISTS(SELECT 1 FROM ` + junction + ` j WHERE j.` + col + `=` + parent + `.id) RETURNING rowid, id, COALESCE(libraryId,'') AS libraryId`
	bgCtx := context.WithoutCancel(ctx)
	for chunk := range slices.Chunk(ids, 500) {
		var part []orphan
		if err := h.db.Select(bgCtx, &part, query, chunk); err != nil {
			slog.Error("remove orphans", "table", parent, "error", err)
			continue
		}
		orphans = append(orphans, part...)
	}
	slices.SortFunc(orphans, func(a, b orphan) int { return cmp.Compare(a.RowID, b.RowID) })
	out := make([]string, len(orphans))
	for i, o := range orphans {
		h.deps.Filters.Invalidate(o.LibraryID)
		out[i] = o.ID
		h.emit.ToAll(event, removed{o.ID, o.LibraryID})
	}
	return out
}

func (f feedRow) view() feedView {
	return feedView{ID: f.ID, EntityType: f.EntityType, EntityID: f.EntityID, FeedURL: f.FeedURL,
		Meta: feedMeta{Title: f.Title, Description: f.Description, PreventIndexing: f.PreventIndexing, OwnerName: f.OwnerName, OwnerEmail: f.OwnerEmail}}
}

const feedColumns = `id, entityType, entityId, feedURL, title, description, preventIndexing, ownerName, ownerEmail`

// closeFeeds deletes every feed of entityIDs and returns them as
// rss_feed_closed payloads (RssFeedManager.handleCloseFeed, :355-361),
// grouped in entityIDs order and by rowid within each entity.
func (h *Handler) closeFeeds(ctx context.Context, entityIDs []string) ([]feedView, error) {
	unique := uniqueNonEmpty(entityIDs)
	if len(unique) == 0 {
		return nil, nil
	}
	rows, err := selectIn[feedRow](ctx, h.db, `SELECT `+feedColumns+` FROM feeds WHERE entityId IN (?)`, ` ORDER BY rowid`, unique)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	if err := execIn(ctx, h.db, `DELETE FROM feeds WHERE entityId IN (?)`, unique); err != nil {
		return nil, err
	}
	byEntity := make(map[string][]feedView, len(unique))
	for _, f := range rows {
		if f.EntityID != nil {
			byEntity[*f.EntityID] = append(byEntity[*f.EntityID], f.view())
		}
	}
	out := make([]feedView, 0, len(rows))
	seen := make(map[string]struct{}, len(unique))
	for _, id := range entityIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, byEntity[id]...)
	}
	return out, nil
}
