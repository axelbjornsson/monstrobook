// Package tools implements the audiobook file tools (encode to m4b, embed
// metadata) and the in-memory registry of their background tasks. The tools
// read the catalog and change only files; they write nothing to the database.
package tools

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"monstrobook/internal/auth"
	"monstrobook/internal/config"
	"monstrobook/internal/db"
	"monstrobook/internal/events"
	"monstrobook/internal/httpx"
)

// Handler owns the routes and the task registry. Build one with New and
// release it with Close.
type Handler struct {
	db   *db.DB
	cfg  config.Config
	emit events.Emitter

	mu          sync.Mutex // guards the fields below
	running     []*job     // started order
	queued      []*job     // embed-metadata jobs waiting for their turn
	closed      bool
	wg          sync.WaitGroup
	watchIgnore func(string) func()
}

// New returns a Handler. A nil emit discards events.
func New(d *db.DB, cfg config.Config, emit events.Emitter) *Handler {
	return &Handler{db: d, cfg: cfg, emit: emit}
}

// Routes registers the routes on mux. GET /api/tasks is open to any
// authenticated user; the tool routes are admin-only.
func (h *Handler) Routes(mux *http.ServeMux) {
	mux.Handle("GET /api/tasks", httpx.Handler(h.listTasks))
	admin := func(pattern string, f httpx.Handler) { mux.Handle(pattern, auth.Admin(f)) }
	admin("POST /api/tools/batch/embed-metadata", h.batchEmbed)
	admin("DELETE /api/tools/item/{id}/encode-m4b", h.cancelEncode)
	admin("POST /api/tools/item/{id}/encode-m4b", h.onItem(h.encode))
	admin("POST /api/tools/item/{id}/embed-metadata", h.onItem(func(w http.ResponseWriter, r *http.Request, b book) error { return h.queue(w, r, b) }))
}

// SetWatchIgnore installs a hook called around file rewrites or renames in a
// library directory; the returned func re-enables watching. Passing nil clears
// the hook.
func (h *Handler) SetWatchIgnore(fn func(string) func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.watchIgnore = fn
}

func (h *Handler) ignoreWatch(dir string) func() {
	if dir == "" {
		return func() {}
	}
	h.mu.Lock()
	fn := h.watchIgnore
	h.mu.Unlock()
	if fn == nil {
		return func() {}
	}
	if unignore := fn(dir); unignore != nil {
		return unignore
	}
	return func() {}
}

// Close cancels the running tasks, drops queued ones, and waits for all
// running job goroutines (and their ffmpeg processes) to exit.
func (h *Handler) Close() {
	h.mu.Lock()
	h.closed = true
	for _, j := range h.running {
		j.cancel()
	}
	for _, j := range h.queued {
		j.cancel()
		close(j.done)
	}
	h.queued = nil
	h.mu.Unlock()
	h.wg.Wait()
}

// onItem loads the item of {id} (404 when unknown) before it runs action.
func (h *Handler) onItem(action func(http.ResponseWriter, *http.Request, book) error) httpx.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		b, err := h.loadBook(r.Context(), r.PathValue("id"))
		if err != nil {
			return notFoundOr(err)
		}
		return action(w, r, b)
	}
}

// book is a library item as the tools need it. A podcast item has no files.
type book struct {
	item         db.LibraryItem
	media        db.Book
	files        []track
	seriesLabels []string
	duration     float64
}

type track struct{ ino, path string }

// cover is the path of the cover when its file exists, else "".
func (b book) cover() string {
	if _, err := os.Stat(db.Val(b.media.CoverPath)); err != nil {
		return ""
	}
	return db.Val(b.media.CoverPath)
}

func (b book) isBook() bool { return db.Val(b.item.MediaType) == "book" }

func (h *Handler) loadBook(ctx context.Context, id string) (book, error) {
	var b book
	if err := h.db.Get(ctx, &b.item, "SELECT * FROM libraryItems WHERE id = ?", id); err != nil {
		return b, err
	}
	if !b.isBook() {
		return b, nil
	}
	if err := h.db.Get(ctx, &b.media, "SELECT * FROM books WHERE id = ?", db.Val(b.item.MediaID)); err != nil {
		return b, err
	}
	var seriesRows []struct {
		Name     *string `db:"name"`
		Sequence *string `db:"sequence"`
	}
	if err := h.db.Select(ctx, &seriesRows, `SELECT s.name AS name, bs.sequence AS sequence FROM series s JOIN bookSeries bs ON bs.seriesId = s.id WHERE bs.bookId = ? ORDER BY bs.createdAt ASC, bs.rowid`, b.media.ID); err != nil {
		return b, err
	}
	for _, s := range seriesRows {
		name := db.Val(s.Name)
		if name == "" {
			continue
		}
		if seq := db.Val(s.Sequence); seq != "" {
			name += " #" + seq
		}
		b.seriesLabels = append(b.seriesLabels, name)
	}
	b.duration = db.Val(b.media.Duration)
	for _, f := range b.media.AudioFiles.V {
		if f.Exclude {
			continue
		}
		// The file's path and name are in its metadata (TS AudioFile.metadata).
		path := f.Metadata.Path
		if path == "" {
			path = filepath.Join(db.Val(b.item.Path), filepath.Base(f.Metadata.Filename))
		}
		b.files = append(b.files, track{f.Ino, path})
		if b.duration == 0 {
			b.duration = db.Val(f.Duration)
		}
	}
	return b, nil
}

// hasItemLocked reports a running or queued job (of any action) for the item.
// Caller must hold h.mu.
func (h *Handler) hasItemLocked(itemID string) bool {
	match := func(j *job) bool { return j.itemID == itemID }
	return slices.ContainsFunc(h.running, match) || slices.ContainsFunc(h.queued, match)
}

func (h *Handler) listTasks(w http.ResponseWriter, r *http.Request) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	reply := tasksReply{Tasks: []events.Task{}}
	for _, j := range h.running {
		reply.Tasks = append(reply.Tasks, j.Task)
	}
	if slices.Contains(strings.Split(r.URL.Query().Get("include"), ","), "queue") {
		reply.Queued = &queuedData{EmbedMetadata: []taskData{}}
		for _, j := range h.queued {
			reply.Queued.EmbedMetadata = append(reply.Queued.EmbedMetadata, j.data)
		}
	}
	return httpx.JSON(w, r, reply)
}

// tasksReply is the answer of GET /api/tasks.
type tasksReply struct {
	Tasks  []events.Task `json:"tasks"`
	Queued *queuedData   `json:"queuedTaskData,omitempty"` // only with ?include=queue
}

type queuedData struct {
	EmbedMetadata []taskData `json:"embedMetadata"`
}

func notFoundOr(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.NotFound()
	}
	return httpx.Internal("database read failed", err)
}
