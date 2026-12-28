package scan

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/httpx"
)

// Routes registers the scan endpoints; all of them are admin-only.
func (s *Scanner) Routes(mux *http.ServeMux) {
	mux.Handle("POST /api/items/batch/scan", auth.Admin(httpx.Handler(s.batchScan)))
	mux.Handle("POST /api/libraries/{id}/scan", auth.Admin(httpx.Handler(s.scanLibraryRoute)))
	mux.Handle("POST /api/items/{id}/scan", auth.Admin(httpx.Handler(s.scanItemRoute)))
}

// batchScan rescans the listed items in the background.
func (s *Scanner) batchScan(w http.ResponseWriter, r *http.Request) error {
	body, err := httpx.Decode[struct {
		LibraryItemIDs []string `json:"libraryItemIds"`
	}](w, r)
	if err != nil || len(body.LibraryItemIDs) == 0 {
		return httpx.BadRequest("")
	}
	type scanTarget struct {
		ID     string  `db:"id"`
		IsFile db.Bool `db:"isFile"`
	}
	// Deduplicate before chunking so duplicate IDs across chunk boundaries do
	// not trigger redundant rescans.
	unique := make([]string, 0, len(body.LibraryItemIDs))
	seen := make(map[string]struct{}, len(body.LibraryItemIDs))
	for _, id := range body.LibraryItemIDs {
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			unique = append(unique, id)
		}
	}
	var found []scanTarget
	for chunk := range slices.Chunk(unique, 500) {
		var rows []scanTarget
		if err := s.db.Select(r.Context(), &rows, `SELECT id, isFile FROM libraryItems WHERE id IN (?)`, chunk); err != nil {
			return httpx.Internal("", err)
		}
		found = append(found, rows...)
	}
	if len(found) == 0 {
		return httpx.BadRequest("")
	}
	user := auth.User(r.Context())
	for _, it := range found {
		_, exists, allowed, err := user.ReadItem(r.Context(), s.db, it.ID)
		if err != nil {
			return httpx.Internal("", err)
		}
		if !exists || !allowed {
			return httpx.Forbidden()
		}
	}
	if s.addTask() {
		ctx := s.baseCtx()
		go func() {
			defer s.wg.Done()
			for _, it := range found {
				if ctx.Err() != nil {
					return
				}
				if it.IsFile {
					continue
				}
				if _, err := s.RescanItem(ctx, it.ID); err != nil {
					slog.Error("item scan failed", "item", it.ID, "error", err)
				}
			}
		}()
	}
	return httpx.Status(w, http.StatusOK)
}

func (s *Scanner) scanLibraryRoute(w http.ResponseWriter, r *http.Request) error {
	if err := rejectInvalidJSONBody(w, r); err != nil {
		return err
	}
	id, err := url.PathUnescape(r.PathValue("id"))
	if err != nil {
		return httpx.BadRequest("")
	}
	if _, err := s.loadLibrary(r.Context(), id); err != nil {
		return httpx.NotFound()
	}
	force := httpx.QueryBool(r, "force") || strings.EqualFold(r.URL.Query().Get("force"), "true")
	if s.addTask() {
		ctx := s.baseCtx()
		go func() {
			defer s.wg.Done()
			if _, err := s.Scan(ctx, id, force); err != nil {
				slog.Error("library scan failed", "library", id, "error", err)
			}
		}()
	}
	return httpx.Text(w, http.StatusOK, "OK")
}

func (s *Scanner) scanItemRoute(w http.ResponseWriter, r *http.Request) error {
	if err := rejectInvalidJSONBody(w, r); err != nil {
		return err
	}
	var row db.LibraryItem
	if err := s.db.Get(r.Context(), &row, `SELECT * FROM libraryItems WHERE id = ?`, r.PathValue("id")); err != nil {
		return httpx.NotFound()
	}
	if row.IsFile {
		return httpx.Error(http.StatusInternalServerError, "")
	}
	res, err := s.RescanItem(r.Context(), row.ID)
	if err != nil && !res.Canceled {
		return httpx.Internal("", err)
	}
	result := "UPTODATE"
	switch {
	case res.Added+res.Updated > 0:
		result = "UPDATED"
	case res.Nothing:
		result = "NOTHING"
	}
	return httpx.JSON(w, r, map[string]string{"result": result})
}

// rejectInvalidJSONBody mirrors Express's express.json() middleware on
// bodyless POST routes: an empty body passes, a malformed JSON payload with a
// JSON Content-Type fails with 400 before triggering a scan.
func rejectInvalidJSONBody(w http.ResponseWriter, r *http.Request) error {
	if r.Body == nil {
		return nil
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || (mt != "application/json" && !strings.HasSuffix(mt, "+json")) {
		return nil
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, httpx.DefaultBodyLimit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return httpx.Error(http.StatusRequestEntityTooLarge, "Request body too large")
		}
		return httpx.BadRequest("Invalid JSON body")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if !json.Valid(raw) {
		return httpx.BadRequest("Invalid JSON body")
	}
	return nil
}
