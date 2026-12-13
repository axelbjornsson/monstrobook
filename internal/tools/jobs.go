package tools

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"

	"monstrobook/internal/db"
	"monstrobook/internal/events"
	"monstrobook/internal/httpx"
	"monstrobook/internal/ids"
)

// taskData is the data of a task record as the client reads it.
type taskData struct {
	LibraryItemID  string        `json:"libraryItemId"`
	LibraryItemDir string        `json:"libraryItemDir"`
	UserID         string        `json:"userId"`
	Duration       float64       `json:"duration"`
	Options        *embedOptions `json:"options,omitempty"` // embed-metadata only
	Chapters       []db.Chapter  `json:"chapters,omitzero"` // embed-metadata of one file or with forced chapters
}

type embedOptions struct {
	ForceEmbedChapters bool `json:"forceEmbedChapters"`
	BackupFiles        bool `json:"backupFiles"`
}

// job is a running or queued task: the client's record plus the work's state.
type job struct {
	events.Task // Data holds the taskData
	data        taskData
	itemID      string
	ctx         context.Context
	cancel      context.CancelFunc
	done        chan struct{}
	cache       string // the item's folder in the item cache
	temp        string // unique per-job temp subdir under the item cache
}

var errCanceled = errors.New("Task canceled by user")

func (h *Handler) newJob(action, userID string, b book, title, key, description, descriptionKey string) *job {
	ctx, cancel := context.WithCancel(context.Background())
	taskID := ids.Must()
	cacheDir := filepath.Join(h.cfg.Dirs().ItemCache, b.item.ID)
	j := &job{
		data:   taskData{LibraryItemID: b.item.ID, LibraryItemDir: db.Val(b.item.Path), UserID: userID, Duration: b.duration},
		itemID: b.item.ID, ctx: ctx, cancel: cancel, done: make(chan struct{}),
		cache: cacheDir,
		temp:  filepath.Join(cacheDir, ".tmp-"+taskID),
	}
	j.Task = events.NewTask(taskID, action, nil).Titled(title, key, []string{}).Described(description, descriptionKey, db.Val(b.media.Title))
	j.Data = j.data
	return j
}

// tryStart atomically checks item-level exclusion and starts j unless the
// handler is closed or another job for the same item is already running/queued.
func (h *Handler) tryStart(j *job, work func() error) (started, duplicate bool) {
	h.mu.Lock()
	if h.hasItemLocked(j.itemID) {
		h.mu.Unlock()
		j.cancel()
		close(j.done)
		return false, true
	}
	if h.closed {
		h.mu.Unlock()
		j.cancel()
		close(j.done)
		return false, false
	}
	h.running = append(h.running, j)
	h.wg.Add(1)
	task := j.Task
	h.mu.Unlock()
	h.emit.TaskStarted(task)
	h.spawnJob(j, work)
	return true, false
}

func (h *Handler) spawnJob(j *job, work func() error) {
	go func() {
		defer h.wg.Done()
		defer close(j.done)
		h.finish(j, work())
		h.next() // a finished embed lets the next queued one run
	}()
}

// finish ends j once: failed with err (when not nil) and announced.
func (h *Handler) finish(j *job, err error) {
	h.mu.Lock()
	i := slices.Index(h.running, j)
	if i < 0 {
		h.mu.Unlock()
		return
	}
	h.running = slices.Delete(h.running, i, i+1)
	j.Task = j.Task.Finished()
	if err != nil {
		// Every failure carries the canceled key: the only message the client translates (AbMergeManager.js:45).
		j.Task = j.Task.Failed(err.Error(), "MessageTaskCanceledByUser")
		if !errors.Is(err, errCanceled) {
			slog.Error("[AbMergeManager] task failed", "action", j.Action, "id", j.ID, "error", err)
		}
	}
	finished := j.Task
	h.mu.Unlock()
	h.emit.TaskFinished(finished)
}

// cancelEncode cancels the running encode of the item and waits for ffmpeg
// and cleanup to finish before returning.
func (h *Handler) cancelEncode(w http.ResponseWriter, r *http.Request) error {
	h.mu.Lock()
	i := slices.IndexFunc(h.running, func(j *job) bool { return j.itemID == r.PathValue("id") && j.Action == "encode-m4b" })
	var j *job
	if i >= 0 {
		j = h.running[i]
	}
	h.mu.Unlock()
	if j == nil {
		return httpx.NotFound()
	}
	j.cancel()
	<-j.done
	return httpx.Status(w, http.StatusOK)
}
