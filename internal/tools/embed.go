package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/httpx"
	"monstrobook/internal/media"
)

type queueUpdate struct {
	LibraryItemID string `json:"libraryItemId"`
	Queued        bool   `json:"queued"`
}

type trackFinished struct {
	LibraryItemID string `json:"libraryItemId"`
	Ino           string `json:"ino"`
}

// batchEmbed queues every listed item, or none when any is unknown or unfit.
func (h *Handler) batchEmbed(w http.ResponseWriter, r *http.Request) error {
	body, err := httpx.Decode[struct {
		LibraryItemIDs []string `json:"libraryItemIds"`
	}](w, r)
	if err != nil || len(body.LibraryItemIDs) == 0 {
		return httpx.BadRequest("Invalid request payload")
	}
	seen := make(map[string]bool, len(body.LibraryItemIDs))
	books := make([]book, 0, len(body.LibraryItemIDs))
	for _, id := range body.LibraryItemIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		b, err := h.loadBook(r.Context(), id)
		if err != nil {
			return notFoundOr(err)
		}
		books = append(books, b)
	}
	return h.queue(w, r, books...)
}

// queue checks every book, then atomically queues them all and starts the first
// if no embed is already running.
func (h *Handler) queue(w http.ResponseWriter, r *http.Request, books ...book) error {
	seen := make(map[string]bool, len(books))
	deduped := make([]book, 0, len(books))
	for _, b := range books {
		if seen[b.item.ID] {
			continue
		}
		seen[b.item.ID] = true
		if !b.isBook() || len(b.files) == 0 {
			return httpx.Error(http.StatusBadRequest, "")
		}
		deduped = append(deduped, b)
	}
	userID := auth.User(r.Context()).ID
	query := r.URL.Query()
	jobs := make([]*job, 0, len(deduped))
	for _, b := range deduped {
		jobs = append(jobs, h.newEmbedJob(userID, b, query))
	}
	cancelJobs := func() {
		for _, j := range jobs {
			j.cancel()
			close(j.done)
		}
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		cancelJobs()
		return httpx.Status(w, http.StatusOK)
	}
	for _, j := range jobs {
		if h.hasItemLocked(j.itemID) {
			h.mu.Unlock()
			cancelJobs()
			return httpx.BadRequest("Library item is already in queue or processing")
		}
	}
	var startFirst *job
	if len(jobs) > 0 && len(h.queued) == 0 && !slices.ContainsFunc(h.running, func(j *job) bool { return j.Action == "embed-metadata" }) {
		startFirst = jobs[0]
		h.running = append(h.running, startFirst)
		h.wg.Add(1)
		h.queued = append(h.queued, jobs[1:]...)
	} else {
		h.queued = append(h.queued, jobs...)
	}
	h.mu.Unlock()

	for _, j := range jobs {
		h.emit.ToAdmins("metadata_embed_queue_update", queueUpdate{j.itemID, true})
	}
	if startFirst != nil {
		h.emit.ToAdmins("metadata_embed_queue_update", queueUpdate{startFirst.itemID, false})
		h.emit.TaskStarted(startFirst.Task)
		h.spawnJob(startFirst, func() error { return h.runEmbed(startFirst) })
	}
	return httpx.Status(w, http.StatusOK)
}

func (h *Handler) newEmbedJob(userID string, b book, query url.Values) *job {
	j := h.newJob("embed-metadata", userID, b, "Embedding Metadata", "MessageTaskEmbeddingMetadata",
		fmt.Sprintf("Embedding metadata in audiobook %q.", db.Val(b.media.Title)), "MessageTaskEmbeddingMetadataDescription")
	j.data.Options = &embedOptions{ForceEmbedChapters: query.Get("forceEmbedChapters") == "1", BackupFiles: query.Get("backup") == "1"}
	if j.data.Options.ForceEmbedChapters || len(b.files) == 1 {
		j.data.Chapters = append([]db.Chapter{}, b.media.Chapters.V...) // the client shows an empty list, not null
	}
	j.Data = j.data
	return j
}

// next starts the first queued embed unless one is running: they run one at a time.
func (h *Handler) next() {
	h.mu.Lock()
	if h.closed || len(h.queued) == 0 || slices.ContainsFunc(h.running, func(j *job) bool { return j.Action == "embed-metadata" }) {
		h.mu.Unlock()
		return
	}
	j := h.queued[0]
	h.queued = h.queued[1:]
	h.running = append(h.running, j)
	h.wg.Add(1)
	started := j.Task
	h.mu.Unlock()
	h.emit.ToAdmins("metadata_embed_queue_update", queueUpdate{j.itemID, false})
	h.emit.TaskStarted(started)
	h.spawnJob(j, func() error { return h.runEmbed(j) })
}

// runEmbed rewrites every track into j.temp first, then moves the rewritten
// tracks into place, optionally keeping the originals in the item cache.
func (h *Handler) runEmbed(j *job) error {
	b, err := h.loadBook(j.ctx, j.itemID)
	if err != nil {
		return err
	}
	backup := j.data.Options.BackupFiles
	if err = os.MkdirAll(j.temp, 0o755); err != nil {
		return err
	}
	defer func() {
		_ = os.RemoveAll(j.temp)
		if !backup {
			// Remove j.cache only if empty so backups from earlier jobs are preserved.
			_ = os.Remove(j.cache)
		}
	}()
	metadata := filepath.Join(j.temp, "metadata.txt")
	if err = os.WriteFile(metadata, []byte(ffmetadata(b, len(b.files) == 1 || j.data.Options.ForceEmbedChapters)), 0o600); err != nil {
		return err
	}
	cover := b.cover()
	type stagedTrack struct {
		track  track
		staged string
		backup string
	}
	staged := make([]stagedTrack, 0, len(b.files))
	for i, f := range b.files {
		if _, err = os.Stat(f.path); err != nil {
			return fmt.Errorf("audio file %s: %w", f.path, err)
		}
		var bk string
		if backup {
			bk = backupPath(j.cache, b, f.path)
			if err = copyFile(f.path, bk); err != nil {
				return err
			}
		}
		out := filepath.Join(j.temp, fmt.Sprintf("track-%d%s", i, filepath.Ext(f.path)))
		// Every input comes before the output options: an option that follows
		// "-i cover" and precedes it is read as the cover input's option.
		args := []string{"-y", "-i", f.path, "-i", metadata}
		if cover != "" {
			args = append(args, "-i", cover)
		}
		args = append(args, "-map", "0:a", "-map_metadata", "1", "-map_metadata", "0", "-map_chapters", "1")
		if cover != "" {
			args = append(args, "-map", "2:v?", "-disposition:v", "attached_pic")
		}
		args = append(args, "-c", "copy", "-f", muxer(f.path), out)
		if err = media.Run(j.ctx, args...); err != nil {
			if errors.Is(j.ctx.Err(), context.Canceled) {
				return errCanceled
			}
			return fmt.Errorf("ffmpeg metadata embed track %d: %w", i, err)
		}
		staged = append(staged, stagedTrack{track: f, staged: out, backup: bk})
	}
	if j.ctx.Err() != nil {
		return errCanceled
	}
	for i, s := range staged {
		unignore := h.ignoreWatch(filepath.Dir(s.track.path))
		err = moveFile(s.staged, s.track.path)
		unignore()
		if err != nil {
			if backup {
				for k := range i {
					unignoreRestore := h.ignoreWatch(filepath.Dir(staged[k].track.path))
					_ = copyFileWithMode(staged[k].backup, staged[k].track.path, 0o644)
					unignoreRestore()
				}
			}
			return err
		}
		h.emit.ToAdmins("track_finished", trackFinished{b.item.ID, s.track.ino})
	}
	return nil
}

// ffmetadata is the ffmpeg metadata file of the audiobook.
func ffmetadata(b book, withChapters bool) string {
	var out strings.Builder
	out.WriteString(";FFMETADATA1\n")
	title, subtitle := db.Val(b.media.Title), db.Val(b.media.Subtitle)
	album := title
	if subtitle != "" {
		album += ": " + subtitle
	}
	author := db.Val(b.item.AuthorNamesFirstLast)
	for _, field := range [][2]string{{"title", title}, {"artist", author}, {"album_artist", author}, {"album", album}, {"TIT3", subtitle},
		{"genre", strings.Join(b.media.Genres.V, "; ")}, {"date", db.Val(b.media.PublishedYear)}, {"comment", db.Val(b.media.Description)},
		{"description", db.Val(b.media.Description)}, {"composer", strings.Join(b.media.Narrators.V, ", ")}, {"copyright", db.Val(b.media.Publisher)},
		{"publisher", db.Val(b.media.Publisher)}, {"TRACKTOTAL", strconv.Itoa(len(b.files))}, {"grouping", strings.Join(b.seriesLabels, "; ")}} {
		if field[1] != "" {
			fmt.Fprintf(&out, "%s=%s\n", field[0], ffescape(field[1]))
		}
	}
	if withChapters {
		for _, c := range b.media.Chapters.V {
			fmt.Fprintf(&out, "\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=%d\nEND=%d\ntitle=%s\n", int64(c.Start*1000), int64(c.End*1000), ffescape(c.Title))
		}
	}
	return out.String()
}

var ffescaper = strings.NewReplacer("\\", "\\\\", ";", "\\;", "=", "\\=", "\n", "\\\n", "#", "\\#")

func ffescape(s string) string { return ffescaper.Replace(s) }

// muxers maps the extension of a track to the ffmpeg output format that keeps its container.
var muxers = map[string]string{".mp3": "mp3", ".m4b": "mp4", ".m4a": "mp4", ".mp4": "mp4", ".ogg": "ogg", ".oga": "ogg", ".flac": "flac"}

func muxer(path string) string {
	return cmp.Or(muxers[strings.ToLower(filepath.Ext(path))], "matroska")
}
