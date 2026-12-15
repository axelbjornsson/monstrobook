package db

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// monstroIndexes are non-breaking additive indexes created by Tune. They use
// the idx_monstro_* prefix so they never collide with upstream schema names.
var monstroIndexes = []string{
	`CREATE INDEX IF NOT EXISTS idx_monstro_playback_sessions_user_created ON playbackSessions (userId, createdAt)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_playback_sessions_user_date ON playbackSessions (userId, date)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_playback_sessions_time_listening ON playbackSessions (timeListening)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_media_progresses_user_type_finished_at ON mediaProgresses (userId, mediaItemType, finishedAt)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_media_progresses_user_finished_updated ON mediaProgresses (userId, isFinished, updatedAt)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_media_progresses_media_item_id ON mediaProgresses (mediaItemId)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_series_library_name_ignore_prefix ON series (libraryId, nameIgnorePrefix COLLATE NOCASE)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_series_library_name ON series (libraryId, name COLLATE NOCASE)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_series_library_created ON series (libraryId, createdAt)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_series_library_updated ON series (libraryId, updatedAt)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_authors_library_name ON authors (libraryId, name COLLATE NOCASE)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_authors_library_last_first ON authors (libraryId, lastFirst COLLATE NOCASE)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_authors_library_created ON authors (libraryId, createdAt)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_authors_library_updated ON authors (libraryId, updatedAt)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_library_items_library_updated ON libraryItems (libraryId, updatedAt)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_library_items_library_issues ON libraryItems (libraryId, isMissing, isInvalid)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_library_items_folder_id ON libraryItems (libraryFolderId)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_books_updated_at ON books (updatedAt)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_books_duration_id ON books (duration, id)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_books_publisher ON books (publisher)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_books_language ON books (language)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_collection_books_collection_order ON collectionBooks (collectionId, "order")`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_playlist_media_items_playlist_order ON playlistMediaItems (playlistId, "order")`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_playlist_media_items_media_item_id ON playlistMediaItems (mediaItemId)`,
	`CREATE INDEX IF NOT EXISTS idx_monstro_feeds_entity_id ON feeds (entityId)`,
}

// Tune configures WAL mode with a concurrent read-only pool (unless
// SQLITE_JOURNAL_MODE overrides the default "WAL" or the DB has no file path)
// and creates non-breaking additive query indexes.
func (d *DB) Tune(ctx context.Context) error {
	mode := strings.TrimSpace(os.Getenv("SQLITE_JOURNAL_MODE"))
	if mode == "" {
		mode = "WAL"
	}
	if strings.EqualFold(mode, "WAL") && d.path != "" {
		var actual string
		if err := d.x.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&actual); err != nil {
			return fmt.Errorf("enable WAL journal mode: %w", err)
		}
		if !strings.EqualFold(actual, "wal") {
			return fmt.Errorf("enable WAL journal mode: got %q", actual)
		}
		d.walEnabled = true
		if d.read.Load() == nil {
			readDB, err := openReadPool(ctx, d.path)
			if err != nil {
				return err
			}
			d.read.Store(readDB)
		}
	}
	if err := d.Tx(ctx, func(ctx context.Context) error {
		for _, stmt := range monstroIndexes {
			if _, err := d.Exec(ctx, stmt); err != nil {
				return fmt.Errorf("create index (%s): %w", stmt, err)
			}
		}
		return nil
	}); err != nil {
		if r := d.read.Swap(nil); r != nil {
			_ = r.Close() // best-effort cleanup on Tune failure
		}
		return err
	}
	return nil
}

func openReadPool(ctx context.Context, path string) (*sqlx.DB, error) {
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Set("mode", "ro")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "cache_size(-2048)")
	u.RawQuery = q.Encode()

	sqlDB := sql.OpenDB(sqliteConnector{dsn: u.String()})
	sqlDB.SetMaxOpenConns(4)
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetConnMaxIdleTime(2 * time.Minute)
	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close() // the ping error is the one to report
		return nil, fmt.Errorf("ping read pool: %w", err)
	}
	readDB := sqlx.NewDb(sqlDB, "sqlite")
	readDB.Mapper = dbMapper()
	return readDB, nil
}
