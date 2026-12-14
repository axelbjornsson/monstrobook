package podcast

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"monstrobook/internal/db"
	"monstrobook/internal/events"
	"monstrobook/internal/ids"
	"monstrobook/internal/item"
	"monstrobook/internal/media"
)

// maxEpisodeBytes bounds one downloaded episode.
const maxEpisodeBytes = 8 << 30

// episodeExts are the audio extensions kept in a download's file name; any
// other becomes .mp3.
var episodeExts = []string{".mp3", ".m4a", ".m4b", ".aac", ".wav", ".ogg", ".oga", ".flac", ".opus", ".mp4"}

// download is one episode in the queue. Handler.mu guards its fields once it
// is queued.
type download struct {
	id, url, filename                string
	itemID                           string
	libraryID                        *string
	podcastTitle                     *string
	podcastExplicit                  bool
	episode                          feedEpisode
	auto                             bool
	createdAt, startedAt, finishedAt int64
	finished, failed, appendID       bool
}

func (d *download) title() string {
	return cmp.Or(strings.TrimSpace(d.episode.Title), "Episode")
}

// view is the download as clients see it (PodcastEpisodeDownload.toJSONForClient).
func (d *download) view() item.EpisodeDownload {
	title := d.title()
	out := item.EpisodeDownload{ID: d.id, EpisodeDisplayTitle: &title, URL: d.url, LibraryItemID: d.itemID, IsFinished: d.finished, Failed: d.failed,
		AppendRandomID: d.appendID, CreatedAt: d.createdAt, PodcastTitle: d.podcastTitle, PodcastExplicit: d.podcastExplicit, Season: d.episode.Season,
		Episode: d.episode.Episode, EpisodeType: cmp.Or(d.episode.EpisodeType, "full"), PublishedAt: d.episode.PublishedAt, GUID: d.episode.GUID,
		LibraryID: d.libraryID}
	if d.startedAt != 0 {
		out.StartedAt = &d.startedAt
	}
	if d.finishedAt != 0 {
		out.FinishedAt = &d.finishedAt
	}
	return out
}

// task is the download's 'download-podcast-episode' task record, unfinished.
func (d *download) task() events.Task {
	title := d.title()
	t := events.NewTask(d.id, "download-podcast-episode", struct {
		LibraryID     string `json:"libraryId"`
		LibraryItemID string `json:"libraryItemId"`
	}{LibraryID: db.Val(d.libraryID), LibraryItemID: d.itemID}).
		Titled("Downloading episode", "MessageDownloadingEpisode", nil).
		Described(`Downloading episode "`+title+`".`, "MessageTaskDownloadingEpisodeDescription", title)
	t.StartedAt = d.startedAt
	return t
}

// enqueue queues the episodes of it, one at a time. An episode already running
// or queued for the item is skipped; the first download starts at once and is
// announced as started, later ones as queued.
func (h *Handler) enqueue(it *item.Item, episodes []feedEpisode, auto bool) error {
	added := make([]*download, 0, len(episodes))
	for _, episode := range episodes {
		if episode.Enclosure.URL == "" {
			return errors.New("Invalid episode: enclosure URL is required")
		}
		link := httpURL(episode.Enclosure.URL)
		if link == "" {
			return errors.New("Invalid episode enclosure URL")
		}
		d := &download{
			id:              ids.Must(),
			itemID:          it.ID,
			libraryID:       it.LibraryID,
			podcastTitle:    it.Podcast.Title,
			podcastExplicit: bool(it.Podcast.Explicit),
			episode:         episode,
			url:             link,
			auto:            auto,
			createdAt:       time.Now().UnixMilli(),
		}
		d.filename = episodeFilename(d.title(), link)
		added = append(added, d)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	for _, d := range added {
		duplicate := func(o *download) bool { return o != nil && o.itemID == d.itemID && o.url == d.url }
		switch {
		case duplicate(h.current), slices.ContainsFunc(h.queue, duplicate):
		case h.current == nil:
			h.start(d)
			h.wg.Add(1)
			go h.work(d)
		default:
			h.queue = append(h.queue, d)
			h.emit.ToAll("episode_download_queued", d.view())
		}
	}
	return nil
}

// start makes d the running download and announces it. h.mu is held.
func (h *Handler) start(d *download) {
	h.current = d
	d.startedAt = time.Now().UnixMilli()
	h.emit.ToAll("episode_download_started", d.view())
	h.emit.TaskStarted(d.task())
}

// work downloads d, then each download that was queued behind it.
func (h *Handler) work(d *download) {
	defer h.wg.Done()
	for d != nil {
		err := h.downloadOne(d)
		d = h.finish(d, err)
	}
}

func (h *Handler) downloadOne(d *download) error {
	it, err := h.load(h.ctx, d.itemID)
	if err != nil {
		slog.Error("podcast: episode download failed", "episode", d.title(), "error", err)
		return err
	}
	if it.Podcast == nil {
		err := errors.New("item is not a podcast")
		slog.Error("podcast: episode download failed", "episode", d.title(), "error", err)
		return err
	}
	h.mu.Lock()
	d.libraryID = it.LibraryID
	d.podcastTitle = it.Podcast.Title
	d.podcastExplicit = bool(it.Podcast.Explicit)
	h.mu.Unlock()

	unignore := h.ignoreWatch(db.Val(it.Path))
	defer unignore()
	path, err := h.fetch(d, it)
	if err == nil {
		err = h.register(d, it, path)
	}
	if err != nil {
		slog.Error("podcast: episode download failed", "episode", d.title(), "error", err)
		if path != "" {
			_ = os.Remove(path) // the file is not in the library; best effort
		}
	} else {
		slog.Info("podcast: downloaded episode", "episode", d.title())
	}
	return err
}

// finish records the outcome of d and starts the next queued download, which
// it returns.
func (h *Handler) finish(d *download, runErr error) *download {
	h.mu.Lock()
	defer h.mu.Unlock()
	d.failed, d.finished, d.finishedAt = runErr != nil, true, time.Now().UnixMilli()
	t := d.task()
	t.IsFinished, t.FinishedAt = true, &d.finishedAt
	if runErr != nil {
		t = t.Failed("Failed", "MessageTaskFailed")
	}
	h.emit.TaskFinished(t)
	h.emit.ToAll("episode_download_finished", d.view())
	h.current = nil
	if h.closed || len(h.queue) == 0 {
		return nil
	}
	next := h.queue[0]
	h.queue = h.queue[1:]
	h.start(next)
	return next
}

// fetch downloads the episode into the item folder through a temporary file,
// tags it with ffmpeg (falling back to the raw file if ffmpeg/ffprobe fails,
// PodcastManager.js:125-160), and returns its final path. A name already taken
// gets " (<download id>)".
func (h *Handler) fetch(d *download, it *item.Item) (string, error) {
	dir := it.Path
	if dir == nil {
		return "", errors.New("item has no path")
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		return "", err
	}
	target := filepath.Join(*dir, d.filename)
	if _, err := os.Stat(target); err == nil {
		h.mu.Lock()
		d.appendID = true
		h.mu.Unlock()
		target = filepath.Join(*dir, episodeFilename(d.title()+" ("+d.id+")", d.url))
	}
	timeout := h.downloadTimeout
	if timeout <= 0 {
		timeout = defaultDownloadTimeout
	}
	ctx, cancel := context.WithTimeout(h.ctx, timeout)
	defer cancel()

	resp, err := h.getEpisodeResponse(ctx, d.url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	tmp, err := os.CreateTemp(*dir, ".episode-*.download")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name()) // gone after the rename; removes a failed download
	written, err := io.Copy(tmp, io.LimitReader(resp.Body, maxEpisodeBytes+1))
	if err == nil && written > maxEpisodeBytes {
		err = errors.New("episode download exceeds 8 GiB limit")
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	if media.FFmpegAvailable() {
		if err := tagEpisodeFile(ctx, *dir, tmp.Name(), target, it, d); err == nil {
			return target, nil
		}
	}
	return target, os.Rename(tmp.Name(), target)
}

func (h *Handler) getEpisodeResponse(ctx context.Context, rawURL string) (*http.Response, error) {
	// Some podcast hosts require the iTMS user agent while others reject it (ffmpegHelpers.js:112).
	userAgents := []string{
		"audiobookshelf (+https://audiobookshelf.org; like iTMS)",
		"audiobookshelf (+https://audiobookshelf.org)",
	}
	var lastErr error
	for _, ua := range userAgents {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "*/*")
		req.Header.Set("User-Agent", ua)
		resp, err := h.client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}
		lastErr = fmt.Errorf("episode download returned %s", resp.Status)
		resp.Body.Close()
	}
	return nil, lastErr
}

// tagEpisodeFile muxes rawPath with ID3/container metadata tags into target
// (ffmpegHelpers.js:153-196). An error leaves target untouched so the caller
// can fall back to the untagged download.
func tagEpisodeFile(ctx context.Context, dir, rawPath, target string, it *item.Item, d *download) error {
	tagged, err := os.CreateTemp(dir, ".episode-*.tagged"+filepath.Ext(target))
	if err != nil {
		return err
	}
	taggedPath := tagged.Name()
	// CreateTemp makes the file 0600; downloaded media keeps 0644 like upstream.
	if err := tagged.Chmod(0o644); err != nil {
		_ = tagged.Close()
		_ = os.Remove(taggedPath)
		return err
	}
	_ = tagged.Close()
	defer os.Remove(taggedPath) // gone after rename or cleanup on error

	tagArgs := []string{"-c:a", "copy", "-map", "0:a", "-metadata", "podcast=1"}
	for _, tag := range episodeMetadataTags(it, d.episode) {
		val := tag.val
		if val == "" {
			continue
		}
		if len(val) > 10000 { // ffmpegHelpers.js:188: clamp very long descriptions
			val = val[:10000]
		}
		tagArgs = append(tagArgs, "-metadata", tag.key+"="+val)
	}
	tagArgs = append(tagArgs, taggedPath)

	// Upstream streams into ffmpeg stdin (pipe:0), which produces slightly
	// different MP3 duration padding than a seekable file input; keep pipe:0
	// first for non-MP4 formats to preserve 1-to-1 parity, and read rawPath
	// directly for MP4/M4A (where a trailing moov atom requires seeking) or
	// whenever pipe:0 fails.
	runDirect := func() error {
		return media.Run(ctx, append([]string{"-y", "-i", rawPath}, tagArgs...)...)
	}
	runPipe := func() error {
		rawFile, err := os.Open(rawPath)
		if err != nil {
			return err
		}
		defer rawFile.Close()
		return media.RunWithStdin(ctx, rawFile, append([]string{"-y", "-i", "pipe:0"}, tagArgs...)...)
	}
	ext := strings.ToLower(filepath.Ext(target))
	switch ext {
	case ".m4a", ".mp4", ".m4b", ".mov":
		err = runDirect()
	default:
		if err = runPipe(); err != nil && ctx.Err() == nil {
			err = runDirect()
		}
	}
	if err != nil {
		slog.Warn("podcast: ffmpeg episode tag failed, falling back to raw download", "episode", d.title(), "error", err)
		return err
	}
	probed, err := media.ProbeAudio(ctx, taggedPath)
	if err != nil || probed == nil {
		slog.Warn("podcast: tagged episode probe failed, falling back to raw download", "episode", d.title(), "error", err)
		if err == nil {
			err = errors.New("tagged file has no audio stream")
		}
		return err
	}
	return os.Rename(taggedPath, target)
}

type metadataTag struct {
	key, val string
}

func episodeMetadataTags(it *item.Item, ep feedEpisode) []metadataTag {
	p := it.Podcast
	var pubYear string
	if ep.PublishedAt != nil && *ep.PublishedAt != 0 {
		pubYear = strconv.Itoa(time.UnixMilli(*ep.PublishedAt).In(time.Local).Year())
	}
	return []metadataTag{
		{"album", db.Val(p.Title)},
		{"album-sort", db.Val(p.Title)},
		{"artist", db.Val(p.Author)},
		{"artist-sort", db.Val(p.Author)},
		{"comment", ep.Description},
		{"subtitle", ep.Subtitle},
		{"disc", ep.Season},
		{"genre", strings.Join(p.Genres.V, ";")},
		{"language", db.Val(p.Language)},
		{"MVNM", db.Val(p.Title)},
		{"MVIN", ep.Episode},
		{"track", ep.Episode},
		{"series-part", ep.Episode},
		{"title", ep.Title},
		{"title-sort", ep.Title},
		{"year", pubYear},
		{"date", ep.PubDate},
		{"releasedate", ep.PubDate},
		{"itunes-id", db.Val(p.ItunesID)},
		{"podcast-type", db.Val(p.PodcastType)},
		{"episode-type", ep.EpisodeType},
	}
}

// episodeFilename is the download's file name: the title without characters
// that are unsafe in file names, and an audio extension from the URL.
func episodeFilename(title, rawURL string) string {
	ext := ".mp3"
	if u, err := url.Parse(rawURL); err == nil {
		if e := strings.ToLower(filepath.Ext(u.Path)); slices.Contains(episodeExts, e) {
			ext = e
		}
	}
	name := strings.TrimSpace(strings.NewReplacer("/", " ", "\\", " ", "?", "", ":", " - ", "*", "", "|", "", "\"", "", "<", "", ">", "").Replace(strings.TrimSpace(title)))
	return cmp.Or(name, "Episode") + ext
}

// downloadsOf reports the queued downloads of an item and its running one.
func (h *Handler) downloadsOf(match func(*item.Item) bool) (queued []item.EpisodeDownload, current *item.EpisodeDownload) {
	h.mu.Lock()
	defer h.mu.Unlock()
	itemFor := func(d *download) *item.Item {
		return &item.Item{LibraryItem: db.LibraryItem{ID: d.itemID, LibraryID: d.libraryID}}
	}
	queued = []item.EpisodeDownload{}
	for _, d := range h.queue {
		if match(itemFor(d)) {
			queued = append(queued, d.view())
		}
	}
	if h.current != nil && match(itemFor(h.current)) {
		view := h.current.view()
		current = &view
	}
	return queued, current
}

// EpisodeDownloads reports the queued downloads of a library item and the one
// running now, if it belongs to the item (LibraryItemController.findOne).
func (h *Handler) EpisodeDownloads(libraryItemID string) (queued []item.EpisodeDownload, current *item.EpisodeDownload) {
	return h.downloadsOf(func(it *item.Item) bool { return it.ID == libraryItemID })
}

// clear drops the queued downloads of itemID and tells the clients. The running
// download finishes.
func (h *Handler) clear(itemID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	before := len(h.queue)
	h.queue = slices.DeleteFunc(h.queue, func(d *download) bool { return d.itemID == itemID })
	if len(h.queue) != before {
		h.emit.ToAdmins("episode_download_queue_cleared", itemID)
	}
}
