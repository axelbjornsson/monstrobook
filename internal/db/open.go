package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync/atomic"
	"time"

	"monstrobook/internal/version"

	sqlite "modernc.org/sqlite" // the database/sql driver
)

// ErrSchema marks a database file this server refuses to run on: another
// migration state, or a model column missing from a table.
var ErrSchema = errors.New("db: unsupported or incomplete Audiobookshelf schema")

// FilePath is where the database lives inside the config directory.
func FilePath(configDir string) string { return filepath.Join(configDir, "absdatabase.sqlite") }

// tableRows maps every table of the pinned schema to its row struct. Validate
// compares the two.
var tableRows = []struct {
	table string
	row   any
}{
	{"apiKeys", ApiKey{}}, {"authors", Author{}}, {"bookAuthors", BookAuthor{}},
	{"bookSeries", BookSeries{}}, {"books", Book{}}, {"collectionBooks", CollectionBook{}},
	{"collections", Collection{}}, {"customMetadataProviders", CustomMetadataProvider{}},
	{"devices", Device{}}, {"feedEpisodes", FeedEpisode{}}, {"feeds", Feed{}},
	{"libraries", Library{}}, {"libraryFolders", LibraryFolder{}}, {"libraryItems", LibraryItem{}},
	{"mediaItemShares", MediaItemShare{}}, {"mediaProgresses", MediaProgress{}},
	{"migrationsMeta", MigrationsMeta{}}, {"playbackSessions", PlaybackSession{}},
	{"playlistMediaItems", PlaylistMediaItem{}}, {"playlists", Playlist{}},
	{"podcastEpisodes", PodcastEpisode{}}, {"podcasts", Podcast{}}, {"series", Series{}},
	{"sessions", Session{}}, {"settings", Setting{}}, {"users", User{}},
}

// Connect opens an existing database file with the one set of connection
// settings (a 5 s busy timeout, foreign keys on, a single connection) and
// checks that foreign keys are on. It does not validate the content; Open
// does. No journal-mode pragma is set: the file stays in rollback-journal mode
// so upstream can reopen it.
func Connect(path string) (*DB, error) { return connect(path, nil) }

// ConnectWrapped is Connect with every driver connection passed through wrap,
// so a test can count or fail queries. It is for tests only; production code
// uses Connect or Open.
func ConnectWrapped(path string, wrap func(driver.Conn) driver.Conn) (*DB, error) {
	return connect(path, wrap)
}

func connect(path string, wrap func(driver.Conn) driver.Conn) (*DB, error) {
	if path == "" {
		return nil, errors.New("db: database path is empty")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("db: resolve database path: %w", err)
	}
	if _, err := os.Stat(abs); err != nil {
		return nil, fmt.Errorf("db: database file %q: %w", abs, err)
	}
	u := url.URL{Scheme: "file", Path: abs}
	q := u.Query()
	q.Set("mode", "rw")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(NORMAL)") // standard SQLite setting; connection-local, DB file unchanged
	q.Add("_pragma", "cache_size(-4096)")   // 4 MiB page cache; relies on OS page cache across connections
	u.RawQuery = q.Encode()
	sqlDB := sql.OpenDB(sqliteConnector{dsn: u.String(), wrap: wrap})
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	if err := sqlDB.PingContext(context.Background()); err != nil {
		_ = sqlDB.Close() // the ping error is the one to report
		return nil, fmt.Errorf("db: connect to database: %w", err)
	}
	var foreignKeys int
	if err := sqlDB.QueryRowContext(context.Background(), "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		_ = sqlDB.Close() // the foreign_keys error is the one to report
		if err != nil {
			return nil, fmt.Errorf("db: read SQLite foreign_keys: %w", err)
		}
		return nil, errors.New("db: SQLite foreign_keys is not enabled")
	}
	d := newDB(sqlDB)
	d.path = abs
	return d, nil
}

// sqliteConnector opens SQLite connections wrapped in guardedConn (and an
// optional test wrapper) so a failed transaction never leaves a poisoned
// connection in the single-connection pool.
type sqliteConnector struct {
	dsn  string
	wrap func(driver.Conn) driver.Conn
}

func (c sqliteConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := (&sqlite.Driver{}).Open(c.dsn)
	if err != nil {
		return nil, err
	}
	if c.wrap != nil {
		conn = c.wrap(conn)
	}
	return &guardedConn{Conn: conn}, nil
}

func (c sqliteConnector) Driver() driver.Driver { return &sqlite.Driver{} }

// guardedConn wraps a SQLite driver.Conn so that any failed Begin, Commit, or
// Rollback marks the connection invalid. database/sql checks IsValid inside
// putConn before returning the connection to the pool or handing it to a
// waiting goroutine, so a connection left inside an open SQLite transaction is
// closed and replaced immediately instead of wedging the pool.
type guardedConn struct {
	driver.Conn
	poisoned atomic.Bool
}

var (
	_ driver.Conn               = (*guardedConn)(nil)
	_ driver.ConnBeginTx        = (*guardedConn)(nil)
	_ driver.ConnPrepareContext = (*guardedConn)(nil)
	_ driver.ExecerContext      = (*guardedConn)(nil)
	_ driver.QueryerContext     = (*guardedConn)(nil)
	_ driver.Pinger             = (*guardedConn)(nil)
	_ driver.SessionResetter    = (*guardedConn)(nil)
	_ driver.Validator          = (*guardedConn)(nil)
)

func (g *guardedConn) IsValid() bool {
	if g.poisoned.Load() {
		return false
	}
	if v, ok := g.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (g *guardedConn) ResetSession(ctx context.Context) error {
	if g.poisoned.Load() {
		return driver.ErrBadConn
	}
	if r, ok := g.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (g *guardedConn) Begin() (driver.Tx, error) {
	return g.BeginTx(context.Background(), driver.TxOptions{})
}

func (g *guardedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	var (
		tx  driver.Tx
		err error
	)
	if bt, ok := g.Conn.(driver.ConnBeginTx); ok {
		tx, err = bt.BeginTx(ctx, opts)
	} else {
		tx, err = g.Conn.Begin() //nolint:staticcheck // fallback for driver.Conn test wrappers without ConnBeginTx
	}
	if err != nil {
		g.poisoned.Store(true)
		return nil, err
	}
	return &guardedTx{tx: tx, conn: g}, nil
}

func (g *guardedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if pc, ok := g.Conn.(driver.ConnPrepareContext); ok {
		return pc.PrepareContext(ctx, query)
	}
	return g.Conn.Prepare(query)
}

func (g *guardedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if ec, ok := g.Conn.(driver.ExecerContext); ok {
		return ec.ExecContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (g *guardedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if qc, ok := g.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (g *guardedConn) Ping(ctx context.Context) error {
	if p, ok := g.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

type guardedTx struct {
	tx   driver.Tx
	conn *guardedConn
}

func (t *guardedTx) Commit() error {
	if err := t.tx.Commit(); err != nil {
		t.conn.poisoned.Store(true)
		return err
	}
	return nil
}

func (t *guardedTx) Rollback() error {
	if err := t.tx.Rollback(); err != nil {
		t.conn.poisoned.Store(true)
		return err
	}
	return nil
}

// Open opens an existing database and checks that it is usable: the migration
// state is the pinned release and every column of every row struct exists
// (extra columns are accepted). Go cannot migrate, because upstream runs its
// migrations when it reconnects, so any other database is refused with
// ErrSchema instead of being run on a schema the code does not match. Open
// never creates, migrates or writes.
func Open(path string) (*DB, error) {
	d, err := Connect(path)
	if err != nil {
		return nil, err
	}
	if err := d.validate(context.Background()); err != nil {
		_ = d.Close() // the validation error is the one to report
		return nil, err
	}
	return d, nil
}

// Close closes the read pool (if open), checkpoints and restores DELETE
// journal mode if WAL was enabled so clean shutdown leaves a single file with
// no -wal/-shm files for upstream rollback, and closes the write handle.
func (d *DB) Close() error {
	var errs []error
	if r := d.read.Swap(nil); r != nil {
		if err := r.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close read pool: %w", err))
		}
	}
	if d.walEnabled {
		// Best-effort checkpoint and restore rollback-journal mode; ignore
		// errors if the database is already closed or read-only.
		_, _ = d.x.ExecContext(context.Background(), "PRAGMA wal_checkpoint(TRUNCATE)")
		_, _ = d.x.ExecContext(context.Background(), "PRAGMA journal_mode = DELETE")
		d.walEnabled = false
	}
	if err := d.x.Close(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// schemaVersions are the upstream releases whose SQLite schema is the pinned
// one: v2.38.0, v2.39.0, v3.0.0, and v3.0.1 added no migration after v2.37.2.
var schemaVersions = []string{"2.37.2", "2.38.0", "2.39.0", "3.0.0", "3.0.1"}

// compatibleMigrationVersion reports whether a migrationsMeta version matches
// the pinned schema.
func compatibleMigrationVersion(v string) bool {
	return v == version.Server || slices.Contains(schemaVersions, v)
}

func (d *DB) validate(ctx context.Context) error {
	var current, maxVersion string
	if err := d.Get(ctx, &current, "SELECT value FROM migrationsMeta WHERE key = 'version' LIMIT 1"); err != nil {
		return fmt.Errorf("%w: read migrationsMeta version: %w", ErrSchema, err)
	}
	if err := d.Get(ctx, &maxVersion, "SELECT value FROM migrationsMeta WHERE key = 'maxVersion' LIMIT 1"); err != nil {
		return fmt.Errorf("%w: read migrationsMeta maxVersion: %w", ErrSchema, err)
	}
	if !compatibleMigrationVersion(current) || !compatibleMigrationVersion(maxVersion) {
		return fmt.Errorf("%w: migration state is %q/%q; pinned baseline is %s", ErrSchema, current, maxVersion, version.Server)
	}
	for _, t := range tableRows {
		var have []string
		if err := d.Select(ctx, &have, "SELECT name FROM pragma_table_info(?)", t.table); err != nil {
			return fmt.Errorf("%w: inspect table %s: %w", ErrSchema, t.table, err)
		}
		present := make(map[string]bool, len(have))
		for _, name := range have {
			present[name] = true
		}
		for _, col := range d.columnsOf(reflect.TypeOf(t.row)) {
			if !present[col.name] {
				return fmt.Errorf("%w: table %s is missing column %s", ErrSchema, t.table, col.name)
			}
		}
	}
	return nil
}

// Create makes a new database file at path: the pinned schema, the migration
// rows of the pinned release and the given settings rows, in one transaction.
// The file is created exclusively, so a concurrent creator or an existing file
// yields an error that satisfies errors.Is(err, os.ErrExist) and the file is
// never touched. When anything else fails the half-made file is removed.
func Create(path string, defaults []Setting) (err error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("db: create database: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(path) // best effort; the creation error is the one to report
			_ = os.Remove(path + "-journal")
		}
	}()
	if err = file.Close(); err != nil {
		return fmt.Errorf("db: close new database file: %w", err)
	}
	d, err := Connect(path)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := d.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("db: close new database: %w", closeErr)
		}
	}()
	err = d.Tx(context.Background(), func(ctx context.Context) error {
		if _, err := d.Exec(ctx, Schema); err != nil {
			return fmt.Errorf("apply pinned schema: %w", err)
		}
		for _, key := range []string{"version", "maxVersion"} {
			if err := d.Insert(ctx, "migrationsMeta", MigrationsMeta{Key: key, Value: version.Server}); err != nil {
				return err
			}
		}
		now := Now()
		for _, setting := range defaults {
			setting.CreatedAt, setting.UpdatedAt = now, now
			if err := d.Insert(ctx, "settings", setting); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("db: initialise new database: %w", err)
	}
	return nil
}

// OpenOrCreate opens the database at path, creating it first with Create when
// the file does not exist. An existing file is validated and never modified.
// If another process is creating the file at the same moment, the validation
// is retried for a few seconds until that process has finished.
func OpenOrCreate(path string, defaults []Setting) (*DB, error) {
	err := Create(path, defaults)
	switch {
	case err == nil:
		slog.Info("database created with the pinned schema and default settings", "path", path)
	case !errors.Is(err, os.ErrExist):
		return nil, err
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		d, openErr := Open(path)
		if openErr == nil || err == nil || time.Now().After(deadline) {
			return d, openErr
		}
		if _, statErr := os.Stat(path); statErr != nil {
			return nil, openErr // the other creator gave up and removed the file
		}
		time.Sleep(10 * time.Millisecond)
	}
}
