package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"monstrobook/internal/config"
	"monstrobook/internal/db"
	"monstrobook/internal/settings"
)

// OpenDatabase makes the config and metadata directories, recovers any
// interrupted backup restore, and opens the database in the config directory.
// A missing file is created as a fresh install; an existing one is validated
// and tuned.
func OpenDatabase(cfg config.Config) (*db.DB, error) {
	for _, dir := range []string{cfg.ConfigPath, cfg.MetadataPath} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create directory: %w", err)
		}
	}
	if err := recoverInterruptedRestore(cfg); err != nil {
		return nil, fmt.Errorf("recover interrupted restore: %w", err)
	}
	dbPath := db.FilePath(cfg.ConfigPath)
	if _, err := os.Stat(dbPath + previousSuffix); err == nil {
		if _, dbErr := os.Stat(dbPath); errors.Is(dbErr, fs.ErrNotExist) {
			return nil, fmt.Errorf("database missing while %s exists; refusing to create fresh database", dbPath+previousSuffix)
		}
	}
	defaults, err := settings.Fresh(cfg.Dirs().Backups)
	if err != nil {
		return nil, err
	}
	d, err := db.OpenOrCreate(dbPath, defaults)
	if err != nil {
		return nil, err
	}
	if err := d.Tune(context.Background()); err != nil {
		_ = d.Close()
		return nil, fmt.Errorf("tune database: %w", err)
	}
	return d, nil
}

// openAndTune opens an existing database file and applies runtime tuning (WAL,
// read-only pool, additive indexes).
func openAndTune(dbPath string) (*db.DB, error) {
	d, err := db.Open(dbPath)
	if err != nil {
		return nil, err
	}
	if err := d.Tune(context.Background()); err != nil {
		_ = d.Close()
		return nil, fmt.Errorf("tune database: %w", err)
	}
	return d, nil
}
