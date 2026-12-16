package author

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/text"
)

// View is Author.toOldJSON; with NumBooks it is toOldJSONExpanded, the
// payload of author_updated. NumBooks is omitted when nil.
type View struct {
	ID          string  `json:"id"`
	ASIN        *string `json:"asin"`
	Name        *string `json:"name"`
	Description *string `json:"description"`
	ImagePath   *string `json:"imagePath"`
	LibraryID   string  `json:"libraryId"`
	AddedAt     int64   `json:"addedAt"`
	UpdatedAt   int64   `json:"updatedAt"`
	NumBooks    *int    `json:"numBooks,omitempty"`
}

// EventLibraryID scopes author_updated and author_removed broadcasts to users
// who can access the author's library.
func (v View) EventLibraryID() string { return v.LibraryID }

// viewOf is the JSON of a row; numBooks may be nil. The description is
// sanitized on the way out too, for rows written before v2.39.0.
func viewOf(a db.Author, numBooks *int) View {
	return View{ID: a.ID, ASIN: a.ASIN, Name: a.Name, Description: text.SanitizeOptional(a.Description), ImagePath: a.ImagePath,
		LibraryID: db.Val(a.LibraryID), AddedAt: a.CreatedAt.Millis(), UpdatedAt: a.UpdatedAt.Millis(), NumBooks: numBooks}
}

// Listed is an entry of the library author list: the expanded author and its
// lastFirst name.
type Listed struct {
	View
	LastFirst *string `json:"lastFirst"`
}

type authorRow struct {
	db.Author
	NumBooks int `db:"numBooks"`
}

func authorQuery(user *auth.Principal, libraryID string) (selectSQL, countSQL string, selectArgs, countArgs []any) {
	clause, args := user.MediaClause("b")
	if clause == "" {
		// No book filtering needed: aggregate bookAuthors joined only to authors
		// (zero books table lookups). Admins keep authors with 0 books via LEFT JOIN;
		// non-admins exclude them via INNER JOIN.
		sub := `(SELECT ba.authorId, COUNT(*) AS numBooks FROM bookAuthors ba JOIN authors a2 ON a2.id=ba.authorId WHERE a2.libraryId=? GROUP BY ba.authorId) bc ON bc.authorId=a.id`
		if user.IsAdmin() {
			return `SELECT a.*, COALESCE(bc.numBooks, 0) AS numBooks FROM authors a LEFT JOIN ` + sub + ` WHERE a.libraryId=?`,
				`SELECT COUNT(*) FROM authors WHERE libraryId=?`,
				[]any{libraryID, libraryID},
				[]any{libraryID}
		}
		return `SELECT a.*, bc.numBooks AS numBooks FROM authors a JOIN ` + sub + ` WHERE a.libraryId=?`,
			`SELECT COUNT(DISTINCT ba.authorId) FROM bookAuthors ba JOIN authors a ON a.id=ba.authorId WHERE a.libraryId=?`,
			[]any{libraryID, libraryID},
			[]any{libraryID}
	}
	if user.IsAdmin() {
		sub := `(SELECT ba.authorId, COUNT(DISTINCT ba.bookId) AS numBooks FROM bookAuthors ba JOIN authors a2 ON a2.id=ba.authorId JOIN books b ON b.id=ba.bookId WHERE a2.libraryId=?` + clause + ` GROUP BY ba.authorId) bc ON bc.authorId=a.id`
		return `SELECT a.*, COALESCE(bc.numBooks, 0) AS numBooks FROM authors a LEFT JOIN ` + sub + ` WHERE a.libraryId=?`,
			`SELECT COUNT(*) FROM authors WHERE libraryId=?`,
			append(append([]any{libraryID}, args...), libraryID),
			[]any{libraryID}
	}
	return `SELECT a.*, COUNT(DISTINCT ba.bookId) AS numBooks FROM authors a JOIN bookAuthors ba ON ba.authorId=a.id JOIN books b ON b.id=ba.bookId WHERE a.libraryId=?` + clause + ` GROUP BY a.id`,
		`SELECT COUNT(DISTINCT a.id) FROM authors a JOIN bookAuthors ba ON ba.authorId=a.id JOIN books b ON b.id=ba.bookId WHERE a.libraryId=?` + clause,
		append([]any{libraryID}, args...),
		append([]any{libraryID}, args...)
}

func orderClause(sortBy string, desc bool) string {
	var key string
	switch sortBy {
	case "name":
		key = "COALESCE(a.name,'') COLLATE NOCASE"
	case "lastFirst":
		key = "COALESCE(a.lastFirst,'') COLLATE NOCASE"
	case "addedAt":
		key = "a.createdAt"
	case "updatedAt":
		key = "a.updatedAt"
	case "numBooks":
		key = "numBooks"
	default:
		return " ORDER BY a.rowid ASC"
	}
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	return " ORDER BY " + key + " " + dir + ", a.rowid ASC"
}

func listedOf(rows []authorRow) []Listed {
	out := make([]Listed, len(rows))
	for i := range rows {
		n := rows[i].NumBooks
		out[i] = Listed{viewOf(rows[i].Author, &n), rows[i].LastFirst}
	}
	return out
}

// List is a library's authors with the number of books the user may see
// (explicit and tag rules). Only admins see authors without such a book.
func List(ctx context.Context, d *db.DB, user *auth.Principal, libraryID string) ([]Listed, error) {
	selectSQL, _, args, _ := authorQuery(user, libraryID)
	var rows []authorRow
	if err := d.Select(ctx, &rows, selectSQL+` ORDER BY a.rowid`, args...); err != nil {
		return nil, err
	}
	return listedOf(rows), nil
}

// ListPaged returns one sorted page of a library's authors and the total number
// of matching authors. Only admins see authors without a visible book.
func ListPaged(ctx context.Context, d *db.DB, user *auth.Principal, libraryID, sortBy string, desc bool, limit, offset int) ([]Listed, int, error) {
	clause, _ := user.MediaClause("b")
	if clause == "" && user.IsAdmin() {
		return listPagedAdmin(ctx, d, libraryID, sortBy, desc, limit, offset)
	}
	selectSQL, countSQL, selectArgs, countArgs := authorQuery(user, libraryID)
	var total int
	if err := d.Get(ctx, &total, countSQL, countArgs...); err != nil {
		return nil, 0, err
	}
	if total == 0 || limit <= 0 || offset >= total {
		return []Listed{}, total, nil
	}
	if offset < 0 {
		offset = 0
	}
	var rows []authorRow
	query := selectSQL + orderClause(sortBy, desc) + ` LIMIT ? OFFSET ?`
	if err := d.Select(ctx, &rows, query, append(selectArgs, limit, offset)...); err != nil {
		return nil, 0, err
	}
	return listedOf(rows), total, nil
}

const idBatchSize = 500

func listPagedAdmin(ctx context.Context, d *db.DB, libraryID, sortBy string, desc bool, limit, offset int) ([]Listed, int, error) {
	var total int
	if err := d.Get(ctx, &total, `SELECT COUNT(*) FROM authors WHERE libraryId=?`, libraryID); err != nil {
		return nil, 0, err
	}
	if total == 0 || limit <= 0 || offset >= total {
		return []Listed{}, total, nil
	}
	if offset < 0 {
		offset = 0
	}
	if sortBy == "numBooks" {
		return listPagedAdminByNumBooks(ctx, d, libraryID, desc, total, limit, offset)
	}
	var authors []db.Author
	query := `SELECT * FROM authors a WHERE a.libraryId=?` + orderClause(sortBy, desc) + ` LIMIT ? OFFSET ?`
	if err := d.Select(ctx, &authors, query, libraryID, limit, offset); err != nil {
		return nil, 0, err
	}
	if len(authors) == 0 {
		return []Listed{}, total, nil
	}
	ids := make([]string, len(authors))
	for i := range authors {
		ids[i] = authors[i].ID
	}
	type authorCount struct {
		AuthorID string `db:"authorId"`
		NumBooks int    `db:"numBooks"`
	}
	counts := make(map[string]int, len(authors))
	for chunk := range slices.Chunk(ids, idBatchSize) {
		var rows []authorCount
		if err := d.Select(ctx, &rows, `SELECT authorId, COUNT(*) AS numBooks FROM bookAuthors WHERE authorId IN (?) GROUP BY authorId`, chunk); err != nil {
			return nil, 0, err
		}
		for _, r := range rows {
			counts[r.AuthorID] = r.NumBooks
		}
	}
	out := make([]Listed, len(authors))
	for i := range authors {
		n := counts[authors[i].ID]
		out[i] = Listed{viewOf(authors[i], &n), authors[i].LastFirst}
	}
	return out, total, nil
}

func listPagedAdminByNumBooks(ctx context.Context, d *db.DB, libraryID string, desc bool, total, limit, offset int) ([]Listed, int, error) {
	type pagedCount struct {
		ID       string `db:"id"`
		NumBooks int    `db:"numBooks"`
	}
	query := `SELECT a.id, (SELECT COUNT(*) FROM bookAuthors ba WHERE ba.authorId=a.id) AS numBooks FROM authors a WHERE a.libraryId=?` + orderClause("numBooks", desc) + ` LIMIT ? OFFSET ?`
	var paged []pagedCount
	if err := d.Select(ctx, &paged, query, libraryID, limit, offset); err != nil {
		return nil, 0, err
	}
	if len(paged) == 0 {
		return []Listed{}, total, nil
	}
	ids := make([]string, len(paged))
	for i := range paged {
		ids[i] = paged[i].ID
	}
	byID := make(map[string]db.Author, len(paged))
	for chunk := range slices.Chunk(ids, idBatchSize) {
		var rows []db.Author
		if err := d.Select(ctx, &rows, `SELECT * FROM authors WHERE id IN (?)`, chunk); err != nil {
			return nil, 0, err
		}
		for _, a := range rows {
			byID[a.ID] = a
		}
	}
	out := make([]Listed, 0, len(paged))
	for _, p := range paged {
		a, ok := byID[p.ID]
		if !ok {
			continue
		}
		n := p.NumBooks
		out = append(out, Listed{viewOf(a, &n), a.LastFirst})
	}
	return out, total, nil
}

func isNoRows(err error) bool { return errors.Is(err, sql.ErrNoRows) }

// same reports whether two nullable texts are equal (nil only equals nil).
func same(a, b *string) bool { return (a == nil) == (b == nil) && db.Val(a) == db.Val(b) }

// count is the number of books the author has.
func (h *Handler) count(ctx context.Context, authorID string) (int, error) {
	var n int
	err := h.db.Get(ctx, &n, `SELECT COUNT(*) FROM bookAuthors WHERE authorId = ?`, authorID)
	return n, err
}

// save writes the changed columns of a, stamps updatedAt and drops the filter
// menus of the author's library (the name is a menu entry).
func (h *Handler) save(ctx context.Context, a *db.Author, cols ...string) error {
	a.UpdatedAt = db.Now()
	if err := h.db.Update(ctx, "authors", a, append(cols, "updatedAt")...); err != nil {
		return err
	}
	h.deps.Filters.Invalidate(db.Val(a.LibraryID))
	return nil
}

// announce sends author_updated with the author's book count.
func (h *Handler) announce(ctx context.Context, a db.Author) error {
	n, err := h.count(ctx, a.ID)
	if err != nil {
		return err
	}
	h.emit.ToAll("author_updated", viewOf(a, &n))
	return nil
}
