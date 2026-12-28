package item

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/httpx"
	"monstrobook/internal/metadata"
)

// MatchOptions are the overrides of a quick match (Scanner.QuickMatchOptions,
// Scanner.js:14-22). Nil override flags fall back to the server setting
// scannerPreferMatchedMetadata.
type MatchOptions struct {
	Provider        string `json:"provider"`
	Title           string `json:"title"`
	Author          string `json:"author"`
	ISBN            string `json:"isbn"`
	ASIN            string `json:"asin"`
	OverrideCover   *bool  `json:"overrideCover"`
	OverrideDetails *bool  `json:"overrideDetails"`
}

// MatchResult is the answer of Scanner.quickMatchLibraryItem (Scanner.js:37-137):
// {warning} when nothing matched, else {updated, libraryItem}.
type MatchResult struct {
	Warning     *string   `json:"warning,omitempty"`
	Updated     *bool     `json:"updated,omitempty"`
	LibraryItem *Expanded `json:"libraryItem,omitempty"`
}

// QuickMatch searches the metadata providers for the item and applies the best
// result to it (Scanner.quickMatchLibraryItem). Without override a field is
// taken only when the item has none yet. The provider result becomes a typed
// patch here and goes through the same write path as PATCH media.
func (h *Handler) QuickMatch(ctx context.Context, itemID string, opts MatchOptions) (MatchResult, error) {
	it, err := Get(ctx, h.db, itemID, Options{})
	if err != nil {
		return MatchResult{}, err
	}
	server := h.settings.Server()
	if opts.Provider == "" {
		opts.Provider = "google"
	}
	if opts.OverrideCover == nil && opts.OverrideDetails == nil && server.ScannerPreferMatchedData {
		opts.OverrideCover, opts.OverrideDetails = db.Ptr(true), db.Ptr(true)
	}
	overrideCover, overrideDetails := db.Val(opts.OverrideCover), db.Val(opts.OverrideDetails)
	ref := itemRef{ID: it.ID, LibraryID: db.Val(it.LibraryID), MediaType: db.Val(it.MediaType), MediaID: db.Val(it.MediaID), Path: db.Val(it.Path), IsFile: it.IsFile}
	noMatch := func() MatchResult {
		return MatchResult{Warning: db.Ptr(fmt.Sprintf("No %s match found", opts.Provider))}
	}

	var p patch
	var cover string
	var storedCover *string
	var coverDst **string
	switch {
	case it.Book != nil:
		b := it.Book
		search := metadata.BookQuery{Provider: opts.Provider, Title: firstNonEmpty(opts.Title, db.Val(b.Title)), Author: firstNonEmpty(opts.Author, b.AuthorName()),
			ISBN: firstNonEmpty(opts.ISBN, db.Val(b.ISBN)), ASIN: firstNonEmpty(opts.ASIN, db.Val(b.ASIN)), Duration: db.Val(b.Duration), MaxFuzzy: 2}
		results := h.deps.Books.SearchBooks(ctx, search)
		if len(results) == 0 {
			return noMatch(), nil
		}
		bp := bookMatchPatch(b, results[0], overrideDetails)
		p, cover, storedCover, coverDst = patch{book: &bp}, results[0].Cover, b.CoverPath, &bp.coverPath
		if it.IsFile { // a single-file item has no folder to hold the cover
			ref.Path = ""
		}
	case it.Podcast != nil:
		results := h.deps.Books.SearchPodcasts(ctx, firstNonEmpty(opts.Title, db.Val(it.Podcast.Title)))
		if len(results) == 0 {
			return noMatch(), nil
		}
		pp := podcastMatchPatch(&it.Podcast.Podcast, results[0], overrideDetails)
		p, cover, storedCover, coverDst = patch{podcast: &pp}, db.Val(results[0].Cover), it.Podcast.CoverPath, &pp.coverPath
	default:
		return MatchResult{}, fmt.Errorf("unsupported media type %q", ref.MediaType)
	}

	*coverDst = h.matchCover(ctx, ref, server.StoreCoverWithItem, cover, storedCover, overrideCover)
	out, err := h.update(ctx, ref, p, fromMatch)
	if err != nil {
		return MatchResult{}, err
	}
	if *coverDst != nil && out.updated {
		h.coverStored(filepath.Dir(**coverDst), ref.ID, strings.TrimPrefix(filepath.Ext(**coverDst), "."))
	}
	if out.updated && it.Podcast != nil && (db.Val(it.Podcast.FeedURL) != "" || (p.podcast != nil && p.podcast.Metadata != nil && p.podcast.Metadata.FeedURL.Value != "")) && h.deps.PodcastEpisodes != nil {
		// Quick match all unmatched podcast episodes (Scanner.js:113-116).
		if n, err := h.deps.PodcastEpisodes(ctx, ref.ID, overrideDetails); err != nil {
			slog.Error("quick match podcast episodes", "item", ref.ID, "error", err)
		} else if n > 0 {
			slog.Info("quick matched podcast episodes", "item", ref.ID, "updated", n)
		}
	}
	fresh, err := h.finish(ctx, true, out)
	if err != nil {
		return MatchResult{}, err
	}
	expanded := fresh.Expanded(h.prefixes())
	return MatchResult{Updated: &out.updated, LibraryItem: &expanded}, nil
}

// matchCover downloads the match's cover when the item has none or the cover
// is overridden. A failure is logged and does not fail the match.
func (h *Handler) matchCover(ctx context.Context, ref itemRef, withItem bool, cover string, stored *string, override bool) *string {
	if cover == "" || (db.Val(stored) != "" && !override) {
		return nil
	}
	path, err := h.saveCoverFromURL(ctx, h.coverDir(ref, withItem), cover)
	if err != nil {
		slog.Warn("match cover failed to use", "cover", cover, "error", err)
		return nil
	}
	return &path
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

type textMatch struct {
	value  string
	stored *string
	dst    *Text
}

func applyMissingTexts(fields []textMatch, override bool) {
	for _, f := range fields {
		if f.value != "" && (db.Val(f.stored) == "" || override) {
			*f.dst = Text{true, f.value}
		}
	}
}

// bookMatchPatch turns a provider result into the patch that fills the book
// (quickMatchBookBuildUpdatePayload, Scanner.js:214-364): a field is taken
// when the book has none yet, or when the details are overridden.
func bookMatchPatch(b *Book, m metadata.BookResult, override bool) BookPatch {
	md := &BookMetadataPatch{}
	p := BookPatch{Metadata: md}
	applyMissingTexts([]textMatch{
		{m.Title, b.Title, &md.Title}, {m.Subtitle, b.Subtitle, &md.Subtitle}, {m.Description, b.Description, &md.Description},
		{m.Publisher, b.Publisher, &md.Publisher}, {m.PublishedYear, b.PublishedYear, &md.PublishedYear},
		{m.Language, b.Language, &md.Language}, {m.ASIN, b.ASIN, &md.ASIN}, {m.ISBN, b.ISBN, &md.ISBN},
	}, override)
	if m.Narrator != "" && (len(b.Narrators.V) == 0 || override) {
		md.Narrators = db.Ptr(splitNames(m.Narrator))
	}
	list := func(value, stored []string, dst **[]string) {
		if len(value) > 0 && (len(stored) == 0 || override) {
			*dst = db.Ptr(value)
		}
	}
	list(m.Genres, b.Genres.V, &md.Genres)
	list(m.Tags, b.Tags.V, &p.Tags)
	if db.Val(m.Explicit) && (!bool(b.Explicit) || override) {
		md.Explicit = db.Ptr(true)
	}
	if db.Val(m.Abridged) && (!bool(b.Abridged) || override) {
		md.Abridged = db.Ptr(true)
	}
	if m.Author != "" && (len(b.Authors) == 0 || override) {
		if names := splitNames(m.Author); len(names) > 0 {
			authors := make([]AuthorPatch, len(names))
			for i, name := range names {
				authors[i] = AuthorPatch{name}
			}
			md.Authors = &authors
		}
	}
	if len(m.Series) > 0 && (len(b.Series) == 0 || override) {
		series := make([]SeriesPatch, len(m.Series))
		for i, entry := range m.Series {
			series[i] = SeriesPatch{Name: entry.Series, keepSequence: entry.Sequence == ""}
			if entry.Sequence != "" {
				series[i].Sequence = db.Ptr(entry.Sequence)
			}
		}
		md.Series = &series
	}
	return p
}

// podcastMatchPatch is quickMatchPodcastBuildUpdatePayload (Scanner.js:145-182).
func podcastMatchPatch(pod *db.Podcast, m metadata.PodcastResult, override bool) PodcastPatch {
	md := &PodcastMetadataPatch{}
	applyMissingTexts([]textMatch{
		{db.Val(m.Title), pod.Title, &md.Title}, {db.Val(m.ArtistName), pod.Author, &md.Author},
		{idText(m.ID), pod.ItunesID, &md.ItunesID}, {db.Val(m.PageURL), pod.ItunesPageURL, &md.ItunesPageURL},
		{idText(m.ArtistID), pod.ItunesArtistID, &md.ItunesArtistID}, {db.Val(m.ReleaseDate), pod.ReleaseDate, &md.ReleaseDate},
		{db.Val(m.Cover), pod.ImageURL, &md.ImageURL}, {db.Val(m.FeedURL), pod.FeedURL, &md.FeedURL},
		{m.DescriptionPlain, pod.Description, &md.Description},
	}, override)
	if m.Genres != nil && (len(pod.Genres.V) == 0 || override) {
		md.Genres = db.Ptr(m.Genres)
	}
	return PodcastPatch{Metadata: md}
}

// splitNames is `v.split(',').map(trim).filter(Boolean)` for a provider's
// comma-separated author or narrator names.
func splitNames(value string) []string {
	out := []string{}
	for _, part := range strings.Split(value, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// idText is a provider id, a string or a number, as text; absent, null, "" and
// 0 give "" (no id).
func idText(raw json.RawMessage) string {
	var v any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if len(raw) == 0 || decoder.Decode(&v) != nil {
		return ""
	}
	switch id := v.(type) {
	case string:
		return id
	case json.Number:
		if f, err := id.Float64(); err == nil && f == 0 {
			return ""
		}
		return id.String()
	}
	return ""
}

// match is LibraryItemController.match (js:526-548) behind its middleware
// (js:1220-1249). Order: 404, 403 for item access, 403 for the update permission.
func (h *Handler) match(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	ctx := r.Context()
	ref, err := h.loadRef(ctx, r.PathValue("id"))
	if err != nil {
		return err
	}
	if err := h.requireAccess(ctx, user, []itemRef{ref}); err != nil {
		return err
	}
	if !user.CanUpdate() {
		return httpx.Forbidden()
	}
	var opts MatchOptions
	if r.ContentLength != 0 {
		if opts, err = httpx.Decode[MatchOptions](w, r); err != nil {
			return err
		}
	}
	result, err := h.QuickMatch(ctx, ref.ID, opts)
	if err != nil {
		return httpx.Internal("internal error", err)
	}
	return httpx.JSON(w, r, result)
}

// batchQuickMatchRequest is the body of POST /api/items/batch/quickmatch.
type batchQuickMatchRequest struct {
	batchIDs
	Options MatchOptions `json:"options"`
}

// batchQuickMatchResult is the batch_quickmatch_complete payload (js:803-810).
type batchQuickMatchResult struct {
	Success   bool `json:"success"`
	Updates   int  `json:"updates"`
	Unmatched int  `json:"unmatched"`
}

// batchQuickMatch is LibraryItemController.batchQuickMatch (js:763-812): admins
// only; the request is answered at once and the matching runs on, ending with
// batch_quickmatch_complete to the requesting user.
func (h *Handler) batchQuickMatch(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	if !user.IsAdmin() {
		slog.Warn("non-admin user attempted to batch quick match", "user", db.Val(user.Username))
		return httpx.Forbidden()
	}
	body, err := httpx.Decode[batchQuickMatchRequest](w, r)
	if err != nil || len(body.IDs) == 0 {
		return httpx.BadRequest("")
	}
	refs, err := h.refsInQueryOrder(r.Context(), body.IDs)
	if err != nil {
		return httpx.Internal("database read failed", err)
	}
	if len(refs) == 0 {
		return httpx.BadRequest("")
	}
	if err := h.requireAccess(r.Context(), user, refs); err != nil {
		return err
	}
	// A batch takes only the provider and the override flags.
	opts := MatchOptions{Provider: body.Options.Provider, OverrideCover: body.Options.OverrideCover, OverrideDetails: body.Options.OverrideDetails}
	// The work continues after the response, as the source lets a handler's
	// promise continue.
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return httpx.Status(w, http.StatusOK)
	}
	h.wg.Add(1)
	ctx := h.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	h.mu.Unlock()
	go func() {
		defer h.wg.Done()
		var result batchQuickMatchResult
		for _, ref := range refs {
			if ctx.Err() != nil {
				return
			}
			res, err := h.QuickMatch(ctx, ref.ID, opts)
			switch {
			case err != nil:
				slog.Error("batch quick match", "item", ref.ID, "error", err)
			case res.Updated != nil && *res.Updated:
				result.Updates++
			case res.Warning != nil:
				result.Unmatched++
			}
		}
		if ctx.Err() != nil {
			return
		}
		result.Success = result.Updates > 0
		h.emit.ToUser(user.ID, "batch_quickmatch_complete", result)
	}()
	return httpx.Status(w, http.StatusOK)
}
