package db_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"monstrobook/internal/db"
	"monstrobook/internal/db/dbtest"
	"monstrobook/internal/testassert"
	"monstrobook/internal/version"
)

func newPath(t *testing.T) string { return filepath.Join(t.TempDir(), "absdatabase.sqlite") }

func defaultSetting(key, value string) db.Setting {
	return db.Setting{Key: key, Value: db.JSON[json.RawMessage]{V: json.RawMessage(value)}}
}

func TestCreateMakesThePinnedFreshDatabase(t *testing.T) {
	path := newPath(t)
	testassert.NoError(t, db.Create(path, []db.Setting{defaultSetting("server-settings", `{"id":"server-settings"}`)}))
	d, err := db.Open(path)
	if err != nil {
		t.Fatalf("a fresh database must validate: %v", err)
	}
	defer d.Close()
	ctx := context.Background()

	var tables int
	if err := d.Get(ctx, &tables, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table'"); err != nil || tables != 26 {
		t.Fatalf("tables = %d, %v; want 26", tables, err)
	}
	var meta []db.MigrationsMeta
	testassert.NoError(t, d.Select(ctx, &meta, "SELECT * FROM migrationsMeta ORDER BY key"))
	want := []db.MigrationsMeta{{Key: "maxVersion", Value: version.Server}, {Key: "version", Value: version.Server}}
	if len(meta) != 2 || meta[0] != want[0] || meta[1] != want[1] {
		t.Fatalf("migrationsMeta = %v, want %v", meta, want)
	}
	// The settings row is JSON text with timestamps, never a BLOB.
	var stored struct {
		Value   string `db:"value"`
		Kind    string `db:"kind"`
		Created string `db:"created"`
	}
	testassert.NoError(t, d.Get(ctx, &stored, "SELECT value, typeof(value) || typeof(createdAt) AS kind, createdAt AS created FROM settings WHERE key = 'server-settings'"))
	if stored.Value != `{"id":"server-settings"}` || stored.Kind != "texttext" || stored.Created == "" {
		t.Fatalf("settings row = %+v", stored)
	}
	// The schema equals what dbtest.New builds from the same pinned text.
	var got, pinned []string
	const query = "SELECT sql FROM sqlite_master WHERE sql IS NOT NULL ORDER BY name"
	testassert.NoError(t, d.Select(ctx, &got, query))
	testassert.NoError(t, dbtest.New(t).Select(ctx, &pinned, query))
	if len(got) == 0 || len(got) != len(pinned) {
		t.Fatalf("schema objects %d, want %d", len(got), len(pinned))
	}
	for i := range got {
		if got[i] != pinned[i] {
			t.Fatalf("schema object %d differs:\n%s\n%s", i, got[i], pinned[i])
		}
	}
}

func TestCreateNeverTouchesAnExistingFile(t *testing.T) {
	path := newPath(t)
	testassert.NoError(t, os.WriteFile(path, []byte("not a database"), 0o600))
	if err := db.Create(path, nil); !errors.Is(err, os.ErrExist) {
		t.Fatalf("Create over an existing file = %v, want os.ErrExist", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "not a database" {
		t.Fatal("Create modified an existing file")
	}
}

func TestCreateRemovesTheFileOnFailure(t *testing.T) {
	path := newPath(t)
	dup := []db.Setting{defaultSetting("a", `{}`), defaultSetting("a", `{}`)} // primary key clash
	if err := db.Create(path, dup); err == nil {
		t.Fatal("Create accepted duplicate settings keys")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("failed Create left the file behind: %v", err)
	}
}

func TestOpenDoesNotCreateMissingDatabase(t *testing.T) {
	path := newPath(t)
	if _, err := db.Open(path); err == nil {
		t.Fatal("Open of a missing file succeeded")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("Open created the file: %v", err)
	}
}

// createdCopy makes a valid database file that a test may then damage.
func createdCopy(t *testing.T) string {
	t.Helper()
	path := newPath(t)
	testassert.NoError(t, db.Create(path, nil))
	return path
}

// exec runs statements on a raw connection to path.
func exec(t *testing.T, path string, statements ...string) {
	t.Helper()
	d, err := db.Connect(path)
	testassert.NoError(t, err)
	defer d.Close()
	for _, statement := range statements {
		if _, err := d.Exec(context.Background(), statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

// A database from another server version is refused: Go cannot migrate, and
// upstream would have migrated it when it reconnected after a restore.
func TestOpenRefusesOtherMigrationState(t *testing.T) {
	for _, key := range []string{"version", "maxVersion"} {
		path := createdCopy(t)
		exec(t, path, "UPDATE migrationsMeta SET value = '2.36.0' WHERE key = '"+key+"'")
		if _, err := db.Open(path); !errors.Is(err, db.ErrSchema) {
			t.Fatalf("%s 2.36.0: Open = %v, want ErrSchema", key, err)
		}
		d, err := db.Connect(path)
		if err != nil {
			t.Fatalf("Connect does not validate: %v", err)
		}
		d.Close()
	}
}

// Releases that share the pinned schema open, so an upgrade from v2.38.0 works.
func TestOpenAcceptsReleasesWithThePinnedSchema(t *testing.T) {
	for _, v := range []string{"2.37.2", "2.38.0", "2.39.0", "3.0.0", "3.0.1"} {
		path := createdCopy(t)
		exec(t, path, "UPDATE migrationsMeta SET value = '"+v+"'")
		d, err := db.Open(path)
		if err != nil {
			t.Fatalf("%s: Open = %v", v, err)
		}
		d.Close()
	}
}

func TestOpenRefusesAMissingColumnButAcceptsExtraOnes(t *testing.T) {
	path := createdCopy(t)
	exec(t, path, "ALTER TABLE users ADD COLUMN futureColumn TEXT")
	d, err := db.Open(path)
	if err != nil {
		t.Fatalf("an extra column must be accepted: %v", err)
	}
	d.Close()

	exec(t, path, "ALTER TABLE libraryFolders DROP COLUMN path")
	if _, err := db.Open(path); !errors.Is(err, db.ErrSchema) {
		t.Fatalf("missing column: Open = %v, want ErrSchema", err)
	}
	if _, err := db.Open(path); err == nil || !bytes.Contains([]byte(err.Error()), []byte("libraryFolders is missing column path")) {
		t.Fatalf("the error must name the column: %v", err)
	}
}

func TestOpenRefusesAMissingTable(t *testing.T) {
	path := createdCopy(t)
	exec(t, path, "DROP TABLE mediaItemShares")
	if _, err := db.Open(path); !errors.Is(err, db.ErrSchema) {
		t.Fatalf("missing table: Open = %v, want ErrSchema", err)
	}
}

func TestOpenAcceptsTheUpstreamFixture(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "testmachine", "testdata", "install", "config", "absdatabase.sqlite"))
	testassert.NoError(t, err)
	path := newPath(t)
	testassert.NoError(t, os.WriteFile(path, src, 0o600))
	d, err := db.Open(path)
	if err != nil {
		t.Fatalf("a database written by upstream must validate: %v", err)
	}
	d.Close()
}

func TestOpenOrCreateConcurrentFirstBoot(t *testing.T) {
	path := newPath(t)
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, err := db.OpenOrCreate(path, []db.Setting{defaultSetting("server-settings", `{}`)})
			if err == nil {
				err = d.Close()
			}
			errs[i] = err
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("concurrent OpenOrCreate: %v", err)
		}
	}
}

func TestOpenOrCreateLeavesAnExistingDatabaseAlone(t *testing.T) {
	path := createdCopy(t)
	before, err := os.ReadFile(path)
	testassert.NoError(t, err)
	d, err := db.OpenOrCreate(path, []db.Setting{defaultSetting("server-settings", `{}`)})
	testassert.NoError(t, err)
	d.Close()
	after, err := os.ReadFile(path)
	testassert.NoError(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("OpenOrCreate rewrote an existing database")
	}
}

func TestTuneWALReadPoolIndexesAndCleanClose(t *testing.T) {
	path := createdCopy(t)
	d, err := db.Open(path)
	testassert.NoError(t, err)
	closed := false
	defer func() {
		if !closed {
			_ = d.Close()
		}
	}()

	ctx := context.Background()
	if err := d.Tune(ctx); err != nil {
		t.Fatalf("Tune: %v", err)
	}
	// Calling Tune a second time must be idempotent.
	if err := d.Tune(ctx); err != nil {
		t.Fatalf("second Tune: %v", err)
	}

	var journalMode string
	if err := d.Get(ctx, &journalMode, "PRAGMA journal_mode"); err != nil {
		t.Fatalf("read journal_mode: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", journalMode)
	}

	// Mutating PRAGMAs and DML ... RETURNING via Get/Select must route to the write handle.
	var checkpoint struct {
		Busy         int `db:"busy"`
		Log          int `db:"log"`
		Checkpointed int `db:"checkpointed"`
	}
	if err := d.Get(ctx, &checkpoint, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatalf("wal_checkpoint via Get: %v", err)
	}
	if err := d.Insert(ctx, "authors", db.Author{
		ID:        "returning-author",
		Name:      db.Ptr("Returning"),
		CreatedAt: db.Now(),
		UpdatedAt: db.Now(),
	}); err != nil {
		t.Fatalf("insert returning-author: %v", err)
	}
	var deleted []string
	if err := d.Select(ctx, &deleted, "DELETE FROM authors WHERE id = ? RETURNING id", "returning-author"); err != nil {
		t.Fatalf("DELETE RETURNING via Select: %v", err)
	}
	if len(deleted) != 1 || deleted[0] != "returning-author" {
		t.Fatalf("deleted = %v, want [returning-author]", deleted)
	}

	var indexes []string
	if err := d.Select(ctx, &indexes, "SELECT name FROM sqlite_master WHERE type = 'index' AND name LIKE 'idx_monstro_%'"); err != nil {
		t.Fatalf("list indexes: %v", err)
	}
	if len(indexes) != 25 {
		t.Fatalf("created %d idx_monstro_* indexes, want 25: %v", len(indexes), indexes)
	}

	// Verify reads use the separate read pool and do not block on an open write tx.
	txStarted := make(chan struct{})
	releaseTx := make(chan struct{})
	txDone := make(chan error, 1)
	go func() {
		txDone <- d.Tx(ctx, func(txCtx context.Context) error {
			if err := d.Insert(txCtx, "authors", db.Author{
				ID:        "wal-tx-author",
				Name:      db.Ptr("Tx Author"),
				CreatedAt: db.Now(),
				UpdatedAt: db.Now(),
			}); err != nil {
				return err
			}
			close(txStarted)
			<-releaseTx
			return nil
		})
	}()

	<-txStarted
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var count int
	if err := d.Get(readCtx, &count, "SELECT COUNT(*) FROM authors"); err != nil {
		close(releaseTx)
		t.Fatalf("concurrent read while write tx open: %v", err)
	}
	close(releaseTx)
	if err := <-txDone; err != nil {
		t.Fatalf("write tx: %v", err)
	}

	// Concurrent reads and writes under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			a := db.Author{
				ID:        filepath.Join("author", string(rune('a'+id))),
				Name:      db.Ptr("Concurrent"),
				CreatedAt: db.Now(),
				UpdatedAt: db.Now(),
			}
			if err := d.Tx(ctx, func(txCtx context.Context) error {
				return d.Insert(txCtx, "authors", a)
			}); err != nil {
				errs <- err
			}
		}(i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			var rows []db.Author
			if err := d.Select(ctx, &rows, "SELECT * FROM authors"); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent read/write: %v", err)
		}
	}

	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closed = true

	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(path + suffix); !os.IsNotExist(err) {
			t.Fatalf("file %s still exists after Close (err=%v)", path+suffix, err)
		}
	}

	reopened, err := db.Open(path)
	if err != nil {
		t.Fatalf("reopen after Close: %v", err)
	}
	defer reopened.Close()

	if err := reopened.Get(ctx, &journalMode, "PRAGMA journal_mode"); err != nil {
		t.Fatalf("reopened journal_mode: %v", err)
	}
	if journalMode != "delete" {
		t.Fatalf("reopened journal_mode = %q, want delete", journalMode)
	}
	var finalAuthors int
	if err := reopened.Get(ctx, &finalAuthors, "SELECT COUNT(*) FROM authors"); err != nil {
		t.Fatalf("count authors after reopen: %v", err)
	}
	if finalAuthors != 9 {
		t.Fatalf("authors after reopen = %d, want 9", finalAuthors)
	}
}

func TestTuneRespectsDeleteJournalModeEnv(t *testing.T) {
	t.Setenv("SQLITE_JOURNAL_MODE", "DELETE")
	path := createdCopy(t)
	d, err := db.Open(path)
	testassert.NoError(t, err)
	defer d.Close()

	ctx := context.Background()
	if err := d.Tune(ctx); err != nil {
		t.Fatalf("Tune: %v", err)
	}
	var journalMode string
	if err := d.Get(ctx, &journalMode, "PRAGMA journal_mode"); err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	if journalMode != "delete" {
		t.Fatalf("journal_mode = %q, want delete", journalMode)
	}
	var indexes int
	if err := d.Get(ctx, &indexes, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name LIKE 'idx_monstro_%'"); err != nil {
		t.Fatalf("count indexes: %v", err)
	}
	if indexes != 25 {
		t.Fatalf("indexes = %d, want 25", indexes)
	}
}
