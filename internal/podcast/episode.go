package podcast

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"monstrobook/internal/db"
	"monstrobook/internal/httpx"
	"monstrobook/internal/ids"
	"monstrobook/internal/item"
	"monstrobook/internal/media"
	"monstrobook/internal/text"
)

// audioOf maps a probed audio report of the downloaded file to the audioFile
// document of an episode. It fails when the file has no audio stream.
func audioOf(path string, st os.FileInfo, probed *media.AudioProbe, now db.Time) (db.AudioFile, error) {
	if probed == nil {
		return db.AudioFile{}, errors.New("Invalid media file: no audio stream found")
	}
	chapters := make([]db.Chapter, len(probed.Chapters))
	for i, ch := range probed.Chapters {
		chapters[i] = db.Chapter{ID: ch.ID, Start: ch.Start, End: ch.End, Title: ch.Title}
	}
	ext, base, ms := filepath.Ext(path), filepath.Base(path), float64(st.ModTime().UnixMilli())
	duration := probed.Duration
	return db.AudioFile{
		Index:            1,
		Ino:              inode(st),
		AddedAt:          now.Millis(),
		UpdatedAt:        now.Millis(),
		Metadata:         db.FileMetadata{Filename: base, Ext: ext, Path: filepath.ToSlash(path), RelPath: base, Size: st.Size(), MtimeMs: ms, CtimeMs: ms, BirthtimeMs: ms},
		Format:           probed.Format,
		Duration:         &duration,
		BitRate:          probed.BitRate,
		Language:         probed.Language,
		Codec:            probed.Codec,
		TimeBase:         probed.TimeBase,
		Channels:         probed.Channels,
		ChannelLayout:    probed.ChannelLayout,
		Chapters:         chapters,
		EmbeddedCoverArt: probed.EmbeddedCoverArt,
		MetaTags:         db.AudioMetaTags(probed.MetaTags),
		MimeType:         media.AudioMime(ext),
	}, nil
}

// register adds the downloaded file at path to the podcast as an episode, then
// trims old episodes (auto downloads only) and announces the change.
func (h *Handler) register(d *download, it *item.Item, path string) error {
	ctx := h.ctx
	probed, err := media.ProbeAudio(ctx, path)
	if err != nil {
		return fmt.Errorf("ffprobe audio file: %w", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	now := db.Now()
	audio, err := audioOf(path, st, probed, now)
	if err != nil {
		return err
	}
	ep, enc := d.episode, d.episode.Enclosure
	extra := db.EpisodeExtra{}
	if ep.GUID != nil && *ep.GUID != "" {
		extra.GUID = ep.GUID
	}
	chapters := []db.Chapter{}
	if len(audio.Chapters) > 0 {
		chapters = slices.Clone(audio.Chapters)
	} else if len(ep.Chapters) > 0 {
		chapters = make([]db.Chapter, len(ep.Chapters))
		for i, ch := range ep.Chapters {
			chapters[i] = db.Chapter{ID: int64(ch.ID), Start: float64(ch.Start), End: float64(ch.End), Title: ch.Title}
		}
	}
	row := db.PodcastEpisode{ID: ids.Must(), Season: ptrIfSet(ep.Season), Episode: ptrIfSet(ep.Episode), EpisodeType: db.Ptr(cmp.Or(ep.EpisodeType, "full")),
		Title: db.Ptr(d.title()), Subtitle: ptrIfSet(ep.Subtitle), Description: ptrIfSet(ep.Description), PubDate: ptrIfSet(ep.PubDate),
		EnclosureURL: ptrIfSet(enc.URL), EnclosureType: ptrIfSet(enc.Type), AudioFile: db.JSON[db.AudioFile]{V: audio},
		Chapters: db.JSON[[]db.Chapter]{V: chapters}, ExtraData: db.JSON[*db.EpisodeExtra]{V: &extra}, CreatedAt: now, UpdatedAt: now, PodcastID: &it.Podcast.ID}
	if size, err := strconv.ParseInt(enc.Length, 10, 64); err == nil {
		row.EnclosureSize = &size
	}
	if ms := ep.PublishedAt; ms != nil && *ms != 0 {
		row.PublishedAt = db.FromMillis(*ms)
	}
	err = h.db.Tx(ctx, func(ctx context.Context) error {
		if err := h.db.Insert(ctx, "podcastEpisodes", &row); err != nil {
			return err
		}
		var li db.LibraryItem
		if err := h.db.Get(ctx, &li, `SELECT * FROM libraryItems WHERE id=?`, it.ID); err != nil {
			return err
		}
		size := audio.Metadata.Size
		for _, f := range li.LibraryFiles.V {
			size += f.Metadata.Size
		}
		li.Size, li.UpdatedAt = &size, now
		li.LibraryFiles.V = append(li.LibraryFiles.V, db.LibraryFile{Ino: audio.Ino, Metadata: audio.Metadata, AddedAt: now.Millis(), UpdatedAt: now.Millis(), FileType: "audio"})
		if err := h.db.Update(ctx, "libraryItems", &li, "libraryFiles", "size", "updatedAt"); err != nil {
			return err
		}
		return h.recount(ctx, it.Podcast.ID, now)
	})
	if err != nil {
		return err
	}
	updated, err := h.load(ctx, it.ID)
	if err != nil {
		slog.Warn("podcast: reload item after episode download", "item", it.ID, "error", err)
		return nil
	}
	if d.auto && db.Val(updated.Podcast.MaxEpisodesToKeep) > 0 {
		if err := h.trimOldest(ctx, updated, row.ID); err != nil {
			slog.Warn("podcast: trim oldest episodes", "item", it.ID, "error", err)
		} else if reloaded, err := h.load(ctx, it.ID); err != nil {
			slog.Warn("podcast: reload item after trim", "item", it.ID, "error", err)
		} else {
			updated = reloaded
		}
	}
	view := h.expanded(updated)
	h.emit.ToAdmins("item_updated", view)
	i := slices.IndexFunc(updated.Podcast.Episodes, func(e item.Episode) bool { return e.ID == row.ID })
	if i < 0 {
		return nil
	}
	h.emit.ToAll("episode_added", episodeAddedEvent{
		EpisodeExpanded: updated.Podcast.Episodes[i].Expanded(it.ID),
		LibraryItem:     view,
	})
	if d.auto { // PodcastManager.js:257: notifications only for auto downloaded episodes
		h.notifyEpisodeDownloaded(updated, updated.Podcast.Episodes[i])
	}
	return nil
}

// recount stores the episode count of the podcast.
func (h *Handler) recount(ctx context.Context, podcastID string, now db.Time) error {
	_, err := h.db.Exec(ctx, `UPDATE podcasts SET numEpisodes=(SELECT COUNT(*) FROM podcastEpisodes WHERE podcastId=?),updatedAt=? WHERE id=?`, podcastID, now, podcastID)
	return err
}

// episodeAddedEvent is the payload of episode_added; Access scopes it to users
// who can see the podcast item.
type episodeAddedEvent struct {
	item.EpisodeExpanded
	LibraryItem item.Expanded `json:"libraryItem"`
}

func (e episodeAddedEvent) Access() item.Access { return e.LibraryItem.Access() }

// trimOldest deletes the oldest episode (and its file after the DB transaction
// commits) once the podcast has more dated episodes than maxEpisodesToKeep,
// never the one just added (PodcastManager.removeOldestEpisode).
func (h *Handler) trimOldest(ctx context.Context, it *item.Item, justAdded string) error {
	var dated []item.Episode
	for _, ep := range it.Podcast.Episodes {
		if !ep.PublishedAt.IsZero() {
			dated = append(dated, ep)
		}
	}
	if int64(len(dated)) <= db.Val(it.Podcast.MaxEpisodesToKeep) {
		return nil
	}
	slices.SortStableFunc(dated, func(a, b item.Episode) int { return a.PublishedAt.Compare(b.PublishedAt.Time) })
	for _, ep := range dated {
		file := ep.AudioFile.V
		if ep.ID == justAdded || file.Metadata.Path == "" {
			continue
		}
		if !pathInDir(file.Metadata.Path, db.Val(it.Path)) {
			slog.Warn("podcast: refusing to remove oldest episode file outside item directory", "path", file.Metadata.Path, "itemDir", db.Val(it.Path))
			continue
		}
		if err := h.deleteEpisodes(ctx, []episodeGroup{{it, []item.Episode{ep}}}); err != nil {
			return err
		}
		unignore := h.ignoreWatch(db.Val(it.Path))
		if err := os.Remove(file.Metadata.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("podcast: remove oldest episode file", "path", file.Metadata.Path, "error", err)
		}
		unignore()
		return nil
	}
	return nil
}

// episodeGroup is episodes of one podcast item.
type episodeGroup struct {
	item     *item.Item
	episodes []item.Episode
}

// deleteEpisodes removes the episodes' playlist entries, rows and progress,
// drops their audio files from each item's libraryFiles and recomputes
// libraryItems.size and podcasts.numEpisodes in one transaction, then
// announces playlist changes after commit.
func (h *Handler) deleteEpisodes(ctx context.Context, groups []episodeGroup) error {
	var episodeIDs []string
	for _, g := range groups {
		for _, ep := range g.episodes {
			episodeIDs = append(episodeIDs, ep.ID)
		}
	}
	var changes []item.PlaylistChange
	err := h.db.Tx(ctx, func(ctx context.Context) error {
		var err error
		changes, err = item.DeleteEpisodeRows(ctx, h.db, episodeIDs)
		if err != nil {
			return err
		}
		now := db.Now()
		for _, g := range groups {
			inos := map[string]bool{}
			for _, ep := range g.episodes {
				// an empty ino must not match every file whose stat failed at scan time
				if ino := ep.AudioFile.V.Ino; ino != "" {
					inos[ino] = true
				}
			}
			var stored db.JSON[[]db.LibraryFile]
			if err := h.db.Get(ctx, &stored, `SELECT libraryFiles FROM libraryItems WHERE id=?`, g.item.ID); err != nil {
				return err
			}
			files := nonNilFiles(slices.DeleteFunc(stored.V, func(f db.LibraryFile) bool { return inos[f.Ino] }))
			var size int64
			for _, f := range files {
				size += f.Metadata.Size
			}
			row := db.LibraryItem{ID: g.item.ID, Size: &size, UpdatedAt: now}
			row.LibraryFiles.V = files
			if err := h.db.Update(ctx, "libraryItems", &row, "libraryFiles", "size", "updatedAt"); err != nil {
				return err
			}
			podcastID := g.item.Podcast.ID
			if _, err := h.db.Exec(ctx, `UPDATE podcasts SET numEpisodes=(SELECT COUNT(*) FROM podcastEpisodes WHERE podcastId=?),updatedAt=? WHERE id=?`, podcastID, now, podcastID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(changes) > 0 && h.announcePlaylists != nil {
		h.announcePlaylists(ctx, changes)
	}
	return nil
}

func nonNilFiles(files []db.LibraryFile) []db.LibraryFile {
	if files == nil {
		return []db.LibraryFile{}
	}
	return files
}

type episodeDownloadedNote struct {
	LibraryItemID      string `json:"libraryItemId"`
	LibraryID          string `json:"libraryId"`
	LibraryName        string `json:"libraryName"`
	MediaTags          string `json:"mediaTags"`
	PodcastTitle       string `json:"podcastTitle"`
	PodcastAuthor      string `json:"podcastAuthor"`
	PodcastDescription string `json:"podcastDescription"`
	PodcastGenres      string `json:"podcastGenres"`
	EpisodeID          string `json:"episodeId"`
	EpisodeTitle       string `json:"episodeTitle"`
	EpisodeSubtitle    string `json:"episodeSubtitle"`
	EpisodeDescription string `json:"episodeDescription"`
}

func (n episodeDownloadedNote) toMap() map[string]any {
	return map[string]any{
		"libraryItemId": n.LibraryItemID, "libraryId": n.LibraryID, "libraryName": n.LibraryName,
		"mediaTags": n.MediaTags, "podcastTitle": n.PodcastTitle, "podcastAuthor": n.PodcastAuthor,
		"podcastDescription": n.PodcastDescription, "podcastGenres": n.PodcastGenres,
		"episodeId": n.EpisodeID, "episodeTitle": n.EpisodeTitle, "episodeSubtitle": n.EpisodeSubtitle,
		"episodeDescription": n.EpisodeDescription,
	}
}

type feedFailureNote struct {
	FeedURL   string `json:"feedUrl"`
	NumFailed int    `json:"numFailed"`
	Title     string `json:"title"`
	LibraryID string `json:"libraryId"`
}

func (n feedFailureNote) toMap() map[string]any {
	return map[string]any{"feedUrl": n.FeedURL, "numFailed": n.NumFailed, "title": n.Title, "libraryId": n.LibraryID}
}

type notePayload interface {
	toMap() map[string]any
}

// notifyEpisodeDownloaded fires onPodcastEpisodeDownloaded
// (NotificationManager.js:21-46); delivery is not awaited, as upstream.
func (h *Handler) notifyEpisodeDownloaded(it *item.Item, ep item.Episode) {
	p := it.Podcast
	var library db.Library
	_ = h.db.Get(h.ctx, &library, `SELECT * FROM libraries WHERE id=?`, db.Val(it.LibraryID)) // a missing library is named "Unknown"
	libraryName := cmp.Or(db.Val(library.Name), "Unknown")
	h.notifyAsync("onPodcastEpisodeDownloaded", episodeDownloadedNote{
		LibraryItemID: it.ID, LibraryID: db.Val(it.LibraryID), LibraryName: libraryName,
		MediaTags: strings.Join(p.Tags.V, ", "), PodcastTitle: db.Val(p.Title), PodcastAuthor: db.Val(p.Author),
		PodcastDescription: db.Val(p.Description), PodcastGenres: strings.Join(p.Genres.V, ", "),
		EpisodeID: ep.ID, EpisodeTitle: db.Val(ep.Title), EpisodeSubtitle: db.Val(ep.Subtitle), EpisodeDescription: db.Val(ep.Description),
	})
}

// notifyFeedFailure fires onRSSFeedDisabled or onRSSFeedFailed
// (NotificationManager.js:81-121, PodcastManager.js:346-351).
func (h *Handler) notifyFeedFailure(event string, it *item.Item, numFailed int) {
	h.notifyAsync(event, feedFailureNote{FeedURL: db.Val(it.Podcast.FeedURL), NumFailed: numFailed, Title: cmp.Or(db.Val(it.Podcast.Title), "Unknown Title"), LibraryID: db.Val(it.LibraryID)})
}

func (h *Handler) notifyAsync(event string, payload notePayload) {
	if h.notify == nil {
		return
	}
	data := payload.toMap()
	h.spawn(func() {
		if err := h.notify(h.ctx, event, data); err != nil {
			slog.Error("podcast: notification failed", "event", event, "error", err)
		}
	})
}

// episodeOf finds an episode of the loaded item.
func episodeOf(it *item.Item, id string) (item.Episode, bool) {
	i := slices.IndexFunc(it.Podcast.Episodes, func(e item.Episode) bool { return e.ID == id })
	if i < 0 {
		return item.Episode{}, false
	}
	return it.Podcast.Episodes[i], true
}

func (h *Handler) getEpisode(w http.ResponseWriter, r *http.Request, it *item.Item) error {
	ep, ok := episodeOf(it, r.PathValue("episodeId"))
	if !ok {
		return httpx.NotFound()
	}
	return httpx.JSON(w, r, ep.Full(it.ID))
}

// nullable tells an absent JSON key from an explicit null.
type nullable[T any] struct {
	Set bool
	V   *T
}

func (n *nullable[T]) UnmarshalJSON(data []byte) error {
	n.Set = true
	if string(data) == "null" {
		return nil
	}
	n.V = new(T)
	return json.Unmarshal(data, n.V)
}

// episodePatch is the body of PATCH /api/podcasts/{id}/episode/{episodeId}; a
// nil field is absent. Enclosure null clears the enclosure.
type episodePatch struct {
	Title       *string                  `json:"title"`
	Subtitle    *string                  `json:"subtitle"`
	Description *string                  `json:"description"`
	PubDate     *string                  `json:"pubDate"`
	Episode     *string                  `json:"episode"`
	Season      *string                  `json:"season"`
	EpisodeType *string                  `json:"episodeType"`
	Enclosure   nullable[enclosurePatch] `json:"enclosure"`
	Chapters    *[]chapterPatch          `json:"chapters"`
	PublishedAt *int64                   `json:"publishedAt"`
}

// enclosurePatch replaces the enclosure when it has a url.
type enclosurePatch struct {
	URL    *string       `json:"url"`
	Type   string        `json:"type"`
	Length enclosureSize `json:"length"`
}

// enclosureSize is an enclosure length sent as a number or a numeric string;
// anything else, negative or not finite, is no size (v2.39.0). A fraction is
// truncated.
type enclosureSize struct{ V *int64 }

func (s *enclosureSize) UnmarshalJSON(data []byte) error {
	s.V = nil
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var n float64
	switch v := raw.(type) {
	case float64:
		n = v
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return nil
		}
		n = parsed
	default:
		return nil
	}
	if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
		return nil
	}
	s.V = db.Ptr(int64(n))
	return nil
}

// chapterPatch is a chapter of the request; Valid reports a title and a start.
type chapterPatch struct {
	db.Chapter
	hasTitle, hasStart bool
}

func (c *chapterPatch) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &c.Chapter); err != nil {
		return err
	}
	var present struct {
		Title *string  `json:"title"`
		Start *float64 `json:"start"`
	}
	_ = json.Unmarshal(data, &present) // the same bytes decoded above
	c.hasTitle, c.hasStart = present.Title != nil && *present.Title != "", present.Start != nil
	return nil
}

// patchedColumns are the columns apply may change.
var patchedColumns = []string{"season", "episode", "episodeType", "title", "subtitle", "description", "pubDate", "enclosureURL", "enclosureSize",
	"enclosureType", "publishedAt", "chapters", "updatedAt"}

// apply writes the present fields of p to row. Description and subtitle are
// sanitized HTML (buildEpisodeUpdatePayload). Chapters are ignored unless
// every one has a non-empty title and a start (0 included since v2.39.0).
func (p episodePatch) apply(row *db.PodcastEpisode) {
	set := func(dst **string, v *string) {
		if v != nil && db.Val(*dst) != *v {
			*dst = v
		}
	}
	clean := func(v *string) *string {
		if v == nil || *v == "" {
			return v
		}
		return db.Ptr(text.Sanitize(*v))
	}
	set(&row.Title, p.Title)
	set(&row.Subtitle, clean(p.Subtitle))
	set(&row.Description, clean(p.Description))
	set(&row.PubDate, p.PubDate)
	set(&row.Episode, p.Episode)
	set(&row.Season, p.Season)
	set(&row.EpisodeType, p.EpisodeType)
	if p.Enclosure.Set {
		if e := p.Enclosure.V; e == nil {
			row.EnclosureURL, row.EnclosureSize, row.EnclosureType = nil, nil, nil
		} else if e.URL != nil {
			row.EnclosureURL, row.EnclosureSize, row.EnclosureType = e.URL, e.Length.V, ptrIfSet(e.Type)
		}
	}
	if c := p.Chapters; c != nil && !slices.ContainsFunc(*c, func(ch chapterPatch) bool { return !ch.hasTitle || !ch.hasStart }) {
		row.Chapters.V = make([]db.Chapter, len(*c))
		for i, ch := range *c {
			row.Chapters.V[i] = ch.Chapter
		}
	}
	if ms := p.PublishedAt; ms != nil && (row.PublishedAt.IsZero() || row.PublishedAt.Millis() != *ms) {
		row.PublishedAt = db.FromMillis(*ms)
	}
}

func (h *Handler) updateEpisode(w http.ResponseWriter, r *http.Request, it *item.Item) error {
	id := r.PathValue("episodeId")
	if _, ok := episodeOf(it, id); !ok {
		return httpx.Error(http.StatusNotFound, "Episode not found")
	}
	patch, err := httpx.DecodeLimit[episodePatch](w, r, 2<<20)
	if err != nil {
		return err
	}
	changed := false
	err = h.db.Tx(r.Context(), func(ctx context.Context) error {
		var row db.PodcastEpisode
		if err := h.db.Get(ctx, &row, `SELECT * FROM podcastEpisodes WHERE id=?`, id); err != nil {
			return err
		}
		before := row
		patch.apply(&row)
		if changed = !reflect.DeepEqual(before, row); !changed {
			return nil
		}
		row.UpdatedAt = db.Now()
		return h.db.Update(ctx, "podcastEpisodes", &row, patchedColumns...)
	})
	if err != nil {
		return httpx.Internal("database write failed", err)
	}
	if changed {
		if updated := h.announce(r.Context(), it.ID); updated != nil {
			it = updated
		}
	}
	return httpx.JSON(w, r, h.expanded(it))
}

func (h *Handler) removeEpisode(w http.ResponseWriter, r *http.Request, it *item.Item) error {
	id := r.PathValue("episodeId")
	ep, ok := episodeOf(it, id)
	if !ok {
		return httpx.NotFound()
	}
	if err := h.deleteEpisodes(r.Context(), []episodeGroup{{it, []item.Episode{ep}}}); err != nil {
		return httpx.Internal("database write failed", err)
	}
	if r.URL.Query().Get("hard") == "1" {
		h.removeEpisodeFile(it, ep)
	}
	updated := h.announce(r.Context(), it.ID)
	if updated == nil {
		return httpx.Internal("database read failed", errors.New("reload item after episode delete"))
	}
	return httpx.JSON(w, r, updated.Full())
}

// removeEpisodeFile deletes the audio file of an episode at its stored path
// (PodcastController.js removeEpisodeAudioFiles).
func (h *Handler) removeEpisodeFile(it *item.Item, ep item.Episode) {
	file := ep.AudioFile.V.Metadata.Path
	if file == "" {
		return
	}
	unignore := h.ignoreWatch(db.Val(it.Path))
	defer unignore()
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("podcast: hard delete episode file", "path", file, "error", err)
		return
	}
	slog.Info("podcast: hard deleted episode file", "path", file)
}

func pathInDir(filePath, dirPath string) bool {
	if filePath == "" || dirPath == "" {
		return false
	}
	absDir, err := filepath.Abs(dirPath)
	if err != nil {
		return false
	}
	absFile, err := filepath.Abs(filePath)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absDir, absFile)
	if err != nil {
		return false
	}
	return rel != "" && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
