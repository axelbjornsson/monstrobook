package item

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"sync"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/events"
	"monstrobook/internal/filterdata"
	"monstrobook/internal/httpx"
	"monstrobook/internal/metadata"
	"monstrobook/internal/settings"
)

// EpisodeDownload is a podcast episode download as clients see it
// (server/objects/PodcastEpisodeDownload.js:30 toJSONForClient). Key order
// follows upstream; a nullable scalar marshals as null.
type EpisodeDownload struct {
	ID                  string  `json:"id"`
	EpisodeDisplayTitle *string `json:"episodeDisplayTitle"`
	URL                 string  `json:"url"`
	LibraryItemID       string  `json:"libraryItemId"`
	LibraryID           *string `json:"libraryId"`
	IsFinished          bool    `json:"isFinished"`
	Failed              bool    `json:"failed"`
	AppendRandomID      bool    `json:"appendRandomId"`
	StartedAt           *int64  `json:"startedAt"`
	CreatedAt           int64   `json:"createdAt"`
	FinishedAt          *int64  `json:"finishedAt"`
	PodcastTitle        *string `json:"podcastTitle"`
	PodcastExplicit     bool    `json:"podcastExplicit"`
	Season              any     `json:"season"` // the episode's feed value: a string, a number or null
	Episode             any     `json:"episode"`
	EpisodeType         any     `json:"episodeType"`
	PublishedAt         any     `json:"publishedAt"`
	GUID                any     `json:"guid"`
	tags                []string
}

// WithTags attaches the podcast's tags to the episode download view so
// realtime broadcasts apply full item access checks.
func (e EpisodeDownload) WithTags(tags []string) EpisodeDownload {
	e.tags = slices.Clone(tags)
	return e
}

// Access reports the podcast item's permission inputs so episode_download_*
// broadcasts respect library, explicit content and tag permissions.
func (e EpisodeDownload) Access() Access {
	return Access{
		LibraryID: db.Val(e.LibraryID),
		Explicit:  e.PodcastExplicit,
		Tags:      e.tags,
	}
}

// ScopedEvent wraps a scalar/arbitrary Socket.IO payload with item access
// rules so realtime delivers the inner payload only to users who can see the item.
type ScopedEvent struct {
	access  Access
	payload any
}

// ScopeEvent wraps payload with item access rules for realtime broadcast filtering.
func ScopeEvent(a Access, payload any) ScopedEvent {
	return ScopedEvent{access: a, payload: payload}
}

// Access reports the item's permission inputs.
func (e ScopedEvent) Access() Access { return e.access }

// EventPayload returns the inner payload to deliver to permitted users.
func (e ScopedEvent) EventPayload() any { return e.payload }

// DownloadQueue reports a podcast item's episode downloads: the ones queued
// and the one running now when it belongs to the item.
type DownloadQueue interface {
	EpisodeDownloads(libraryItemID string) (queued []EpisodeDownload, current *EpisodeDownload)
}

// BookFinder is the provider search behind a quick match.
type BookFinder interface {
	SearchBooks(ctx context.Context, query metadata.BookQuery) []metadata.BookResult
	SearchPodcasts(ctx context.Context, term string) []metadata.PodcastResult
}

// Deps are the collaborators the item routes use outside this package, each a
// genuine upward call. Filters is required; every other field may be nil or empty.
type Deps struct {
	// Filters is the library filter data cache shared with the scanner.
	Filters *filterdata.Cache
	// Downloads feeds GET /api/items/{id}?include=downloads.
	Downloads DownloadQueue
	// Books searches the metadata providers for a quick match.
	Books BookFinder
	// AnnouncePlaylists sends playlist_updated or playlist_removed to the
	// owner of each playlist a deletion changed. It runs after the commit;
	// nil announces nothing.
	AnnouncePlaylists func(ctx context.Context, changes []PlaylistChange)
	// WriteMetadata rewrites the item's metadata.json sidecar.
	WriteMetadata func(ctx context.Context, itemID string) error
	// ScheduleChanged re-evaluates a podcast's auto-download cron entry.
	ScheduleChanged func(ctx context.Context, itemID string)
	// PodcastEpisodes quick matches a podcast's episodes against its feed and
	// returns how many it updated.
	PodcastEpisodes func(ctx context.Context, itemID string, overrideDetails bool) (int, error)
	// CoverCacheDir holds resized covers. ItemMetadataDir holds item metadata
	// and the covers stored outside the library; both are cleaned when an item
	// is deleted, and an empty ItemMetadataDir leaves item metadata alone.
	CoverCacheDir, ItemMetadataDir string
}

// Handler serves the item read, edit, match and delete routes.
type Handler struct {
	db         *db.DB
	settings   *settings.Store
	emit       events.Emitter
	deps       Deps
	client     *http.Client // fetches cover URLs; refuses private addresses
	coverPaths *coverPathCache
	filePaths  *filePathCache

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
	closed bool
}

// New returns a Handler.
func New(d *db.DB, settings *settings.Store, emit events.Emitter, deps Deps) *Handler {
	ctx, cancel := context.WithCancel(context.Background())
	covers := newCoverPathCache()
	files := newFilePathCache()
	if d != nil {
		d.AddWriteHook(covers.onDBWrite)
		d.AddWriteHook(files.onDBWrite)
	}
	return &Handler{
		db:         d,
		settings:   settings,
		emit:       emit,
		deps:       deps,
		client:     httpx.NewSafeClient(),
		coverPaths: covers,
		filePaths:  files,
		ctx:        ctx,
		cancel:     cancel,
	}
}

// Close cancels any running background quick-match tasks and waits for them to
// finish.
func (h *Handler) Close() {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	if h.cancel != nil {
		h.cancel()
	}
	h.wg.Wait()
}

// CoverCacheDir returns the configured cover cache directory.
func (h *Handler) CoverCacheDir() string { return h.deps.CoverCacheDir }

// WriteMetadata rewrites the item's metadata.json sidecar when configured.
func (h *Handler) WriteMetadata(ctx context.Context, itemID string) error {
	if h.deps.WriteMetadata == nil {
		return nil
	}
	return h.deps.WriteMetadata(ctx, itemID)
}

// Routes registers the routes. Every route needs an authenticated user; the
// handlers state their further permission checks.
func (h *Handler) Routes(mux *http.ServeMux) {
	mux.Handle("GET /api/items/{id}", h.authed(h.get))
	mux.Handle("DELETE /api/items/{id}", h.authed(h.delete))
	mux.Handle("PATCH /api/items/{id}/media", h.authed(h.updateMedia))
	mux.Handle("POST /api/items/{id}/match", h.authed(h.match))
	mux.Handle("POST /api/items/batch/get", h.authed(h.batchGet))
	mux.Handle("POST /api/items/batch/delete", h.authed(h.batchDelete))
	mux.Handle("POST /api/items/batch/update", h.authed(h.batchUpdate))
	mux.Handle("POST /api/items/batch/quickmatch", h.authed(h.batchQuickMatch))

	// Files, covers and media edits. The cover read is public (the server
	// passes it no user), as in upstream, so image tags can load it.
	mux.Handle("GET /api/items/{id}/cover", httpx.Handler(h.cover))
	mux.Handle("POST /api/items/{id}/cover", h.authed(h.uploadCover))
	mux.Handle("PATCH /api/items/{id}/cover", h.authed(h.chooseCover))
	mux.Handle("DELETE /api/items/{id}/cover", h.authed(h.removeCover))
	mux.Handle("GET /api/items/{id}/download", h.authed(h.downloadItem))
	mux.Handle("GET /api/items/{id}/file/{ino}", h.authed(h.serveFile))
	mux.Handle("GET /api/items/{id}/file/{ino}/download", h.authed(h.downloadFile))
	mux.Handle("DELETE /api/items/{id}/file/{ino}", h.authed(h.deleteFile))
	mux.Handle("GET /api/items/{id}/ffprobe/{ino}", h.authed(h.ffprobe))
	mux.Handle("POST /api/items/{id}/chapters", h.authed(h.updateChapters))
	mux.Handle("PATCH /api/items/{id}/tracks", h.authed(h.updateTracks))
	mux.Handle("PATCH /api/items/{id}/ebook/{ino}/status", h.authed(h.updateEbookStatus))
	mux.Handle("GET /api/items/{id}/metadata-object", h.authed(h.metadataObject))
	mux.Handle("GET /api/items/{id}/ebook", h.authed(h.serveEbook))
	mux.Handle("GET /api/items/{id}/ebook/{fileId}", h.authed(h.serveEbook))
}

type userHandler func(w http.ResponseWriter, r *http.Request, user *auth.Principal) error

// authed runs next for the authenticated principal (401 without one).
func (h *Handler) authed(next userHandler) httpx.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		if user := auth.User(r.Context()); user != nil {
			return next(w, r, user)
		}
		return httpx.Error(http.StatusUnauthorized, "")
	}
}

func (h *Handler) prefixes() []string { return h.settings.Server().SortingPrefixes }

// itemRef is the part of a libraryItems row the write routes work on.
type itemRef struct {
	ID        string  `db:"id"`
	LibraryID string  `db:"libraryId"`
	MediaType string  `db:"mediaType"`
	MediaID   string  `db:"mediaId"`
	Path      string  `db:"path"`
	IsFile    db.Bool `db:"isFile"`
}

const itemRefColumns = `li.id, COALESCE(li.libraryId,'') AS libraryId, COALESCE(li.mediaType,'') AS mediaType, COALESCE(li.mediaId,'') AS mediaId, COALESCE(li.path,'') AS path, li.isFile`

// loadRef reads the item row: 404 when there is none.
func (h *Handler) loadRef(ctx context.Context, id string) (itemRef, error) {
	var ref itemRef
	err := h.db.Get(ctx, &ref, `SELECT `+itemRefColumns+` FROM libraryItems li WHERE li.id = ?`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return ref, httpx.NotFound()
	}
	if err != nil {
		return ref, httpx.Internal("database read failed", err)
	}
	return ref, nil
}

// refsInQueryOrder reads the existing items among ids in the order Sequelize
// returns them for LibraryItem.findAllExpandedWhere (LibraryItem.js:150-183):
// by the first joined row, ordered by bookAuthors then bookSeries creation
// time. Batch get answers in this order and batch quick match works in it.
func (h *Handler) refsInQueryOrder(ctx context.Context, ids []string) ([]itemRef, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var rows []itemRef
	err := h.db.Select(ctx, &rows, `SELECT `+itemRefColumns+` FROM libraryItems li LEFT JOIN books b ON b.id=li.mediaId AND li.mediaType='book' LEFT JOIN bookAuthors ba ON ba.bookId=b.id LEFT JOIN bookSeries bs ON bs.bookId=b.id WHERE li.id IN (?) ORDER BY ba.createdAt ASC, bs.createdAt ASC`, ids)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(rows))
	refs := rows[:0]
	for _, row := range rows {
		if !seen[row.ID] {
			seen[row.ID] = true
			refs = append(refs, row)
		}
	}
	return refs, nil
}

// requireAccess checks ensureUserCanAccessLibraryItemsForBatch
// (LibraryItemController.js:48-56): every item must pass the library, explicit
// content and tag rules.
func (h *Handler) requireAccess(ctx context.Context, user *auth.Principal, refs []itemRef) error {
	for _, ref := range refs {
		_, exists, allowed, err := user.ReadItem(ctx, h.db, ref.ID)
		if err != nil {
			return httpx.Internal("database read failed", err)
		}
		if !exists || !allowed {
			return httpx.Forbidden()
		}
	}
	return nil
}

// mediaTable is the table of the item's media, "" for another media type.
func (r itemRef) mediaTable() string {
	switch r.MediaType {
	case "book":
		return "books"
	case "podcast":
		return "podcasts"
	}
	return ""
}

// readable loads the item (404) and checks the user's library, explicit content,
// and tag access (403).
func (h *Handler) readable(ctx context.Context, user *auth.Principal, id string) (itemRef, error) {
	ref, err := h.loadRef(ctx, id)
	if err != nil {
		return ref, err
	}
	if !user.CanAccessLibrary(ref.LibraryID) {
		return ref, httpx.Forbidden()
	}
	if err := h.checkContentAccess(ctx, user, ref); err != nil {
		return ref, err
	}
	return ref, nil
}

// checkContentAccess enforces explicit-content and tag rules when the user
// carries content restrictions. Unrestricted active users skip the extra query.
func (h *Handler) checkContentAccess(ctx context.Context, user *auth.Principal, ref itemRef) error {
	perms := user.Permissions.V
	if bool(user.IsActive) && perms.AccessAllTags && perms.AccessExplicitContent {
		return nil
	}
	if ref.mediaTable() == "" {
		return nil
	}
	_, exists, allowed, err := user.ReadItem(ctx, h.db, ref.ID)
	if err != nil {
		return httpx.Internal("database read failed", err)
	}
	if !exists || !allowed {
		return httpx.Forbidden()
	}
	return nil
}

// writable is readable plus the update permission (403).
func (h *Handler) writable(ctx context.Context, user *auth.Principal, id string) (itemRef, error) {
	ref, err := h.readable(ctx, user, id)
	if err == nil && !user.CanUpdate() {
		err = httpx.Forbidden()
	}
	return ref, err
}

// writableBook checks writable access and rejects non-book items with nonBook.
func (h *Handler) writableBook(ctx context.Context, user *auth.Principal, id string, nonBook error) (itemRef, error) {
	ref, err := h.writable(ctx, user, id)
	if err == nil && ref.MediaType != "book" {
		return ref, nonBook
	}
	return ref, err
}

// writeTx runs fn in a transaction, mapping any failure to HTTP 500.
func (h *Handler) writeTx(ctx context.Context, fn func(context.Context) error) error {
	if err := h.db.Tx(ctx, fn); err != nil {
		return httpx.Internal("database write failed", err)
	}
	return nil
}

func (h *Handler) stampItem(ctx context.Context, itemID string, now db.Time) error {
	return h.db.Update(ctx, "libraryItems", &db.LibraryItem{ID: itemID, UpdatedAt: now}, "updatedAt")
}

func refIDs(refs []itemRef) []string {
	ids := make([]string, len(refs))
	for i, ref := range refs {
		ids[i] = ref.ID
	}
	return ids
}

func uniqueNonEmpty(ids []string) []string {
	clean := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "" })
	return slices.Compact(slices.Sorted(slices.Values(clean)))
}
