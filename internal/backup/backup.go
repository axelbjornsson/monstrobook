// Package backup implements the v2.37.2 .audiobookshelf archive format, the
// backup routes and the automatic backup schedule. It does not migrate or
// initialize databases.
package backup

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	_ "modernc.org/sqlite" // the snapshot opens its own read-only connection

	"monstrobook/internal/config"
	"monstrobook/internal/cronspec"
	"monstrobook/internal/events"
	"monstrobook/internal/settings"
	"monstrobook/internal/version"
)

// Notify delivers a backup lifecycle event (onBackupCompleted, onBackupFailed)
// to the notification system. Its error is logged, never returned to a client.
type Notify func(ctx context.Context, event string, data map[string]any) error

// Restore replaces the database and the metadata folders with the files staged
// from an archive. The server supplies it: it closes and reopens everything
// around the swap.
type Restore func(ctx context.Context, dbTemp, stagedItems, stagedAuthors string) error

// Handler owns the backup index and the schedule. Build one with New and
// release it with Close.
type Handler struct {
	settings *settings.Store
	cfg      config.Config
	emit     events.Emitter
	getenv   func(string) string
	notify   Notify
	restore  Restore

	maxExtractBytes int64 // test override for apply extraction cap; 0 uses maxArchiveBytes

	ctx    context.Context // scheduled backups run under it; Close cancels it
	cancel context.CancelFunc

	mu          sync.Mutex // guards the fields below
	dir         string     // the folder the archives live in
	dirOverride string     // runtime path set by PATCH /api/backups/path when BACKUP_PATH is in env
	applied     bool       // configure has indexed appliedDir and set up appliedSchedule
	appliedDir  string     // the effective folder the index was last read from
	appliedSpec string     // the trimmed schedule last set up
	backups     []Backup   // sorted by CreatedAt
	cron        *cron.Cron
	closed      bool
	configureMu sync.Mutex // serializes configure() and Close() so concurrent calls never orphan a cron
	createMu    sync.Mutex // serializes Create() so same-minute backups do not collide on filenames
}

// New loads the backups in the configured folder and starts the schedule.
// getenv supplies BACKUP_PATH (os.Getenv in production). Later changes of the
// server settings are followed through settings.Store.OnChange. A nil notify or
// emit does nothing; restore is required for the apply route.
func New(store *settings.Store, cfg config.Config, getenv func(string) string, emit events.Emitter, notify Notify, restore Restore) (*Handler, error) {
	h := &Handler{settings: store, cfg: cfg, emit: emit, getenv: getenv, notify: notify, restore: restore}
	h.ctx, h.cancel = context.WithCancel(context.Background())
	if err := h.configure(store.Server()); err != nil {
		h.cancel()
		return nil, err
	}
	store.OnChange(func(server settings.Server) {
		if err := h.configure(server); err != nil {
			slog.Error("[BackupManager] applying settings failed", "error", err)
		}
	})
	return h, nil
}

// Close stops the schedule, waiting for any in-flight configure, scheduled
// backup, or HTTP-triggered backup creation.
func (h *Handler) Close() {
	h.cancel() // before the lock: a running scheduled backup must not hold Close up
	h.configureMu.Lock()
	defer h.configureMu.Unlock()
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	c := h.cron
	h.cron = nil
	h.mu.Unlock()
	if c != nil {
		<-c.Stop().Done()
	}
	h.createMu.Lock()
	h.createMu.Unlock() //nolint:staticcheck // SA2001: barrier waiting for any in-flight Create() to finish
}

// configure follows the server settings: backup folder (re-read when it
// changes) and schedule (restarted when it changes). Settings that change
// neither leave the index and the cron untouched. An invalid schedule is
// logged and leaves automatic backups off.
func (h *Handler) configure(server settings.Server) error {
	h.configureMu.Lock()
	defer h.configureMu.Unlock()
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	override := h.dirOverride
	h.mu.Unlock()
	dir := cmp.Or(override, strings.TrimSpace(server.BackupPath), h.cfg.Dirs().Backups)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create backup directory: %w", err)
	}
	spec := strings.TrimSpace(string(server.BackupSchedule))
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	dirChanged := !h.applied || dir != h.appliedDir
	if !dirChanged && spec == h.appliedSpec {
		h.mu.Unlock()
		return nil
	}
	previous := h.cron
	h.cron, h.dir, h.applied = nil, dir, false
	h.mu.Unlock()
	if previous != nil {
		<-previous.Stop().Done()
	}
	if dirChanged {
		if err := h.reload(dir); err != nil {
			return err
		}
	}
	h.mu.Lock()
	h.applied, h.appliedDir, h.appliedSpec = true, dir, spec
	h.mu.Unlock()
	if spec == "" {
		slog.Info("[BackupManager] Auto Backups are disabled") // BackupManager.js:77
		return nil
	}
	c := cronspec.New()
	if _, err := c.AddFunc(spec, func() { _, _ = h.Create(h.ctx) }); err != nil {
		slog.Error("[BackupManager] invalid backup schedule, automatic backups stay off", "schedule", spec, "error", err)
		return nil
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	c.Start()
	h.cron = c
	h.mu.Unlock()
	slog.Info("[BackupManager] Starting backup schedule", "schedule", spec) // BackupManager.js:94
	return nil
}

// reload indexes the archives in dir. An unreadable archive is skipped.
func (h *Handler) reload(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var loaded []Backup
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), extension) {
			continue
		}
		b, err := readBackup(filepath.Join(dir, entry.Name()))
		if err != nil {
			slog.Warn("[BackupManager] Backup could not be loaded and was ignored", "file", entry.Name(), "error", err) // upstream warns only for pre-sqlite backups (BackupManager.js:312)
		} else if slices.ContainsFunc(loaded, func(x Backup) bool { return x.ID == b.ID }) {
			slog.Warn("[BackupManager] Backup already loaded with id - ignoring", "id", b.ID) // BackupManager.js:318
		} else {
			loaded = append(loaded, b)
		}
	}
	h.mu.Lock()
	h.backups = loaded
	h.sortLocked()
	h.mu.Unlock()
	slog.Info("[BackupManager] Backups Found", "count", len(loaded)) // BackupManager.js:327
	return nil
}

func (h *Handler) sortLocked() {
	slices.SortFunc(h.backups, func(a, b Backup) int { return cmp.Compare(a.CreatedAt, b.CreatedAt) })
}

// list returns a copy of the index; never nil, because the answer is a JSON array.
func (h *Handler) list() []Backup {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Backup{}, h.backups...)
}

// keep is the number of backups to keep: backupsToKeep, 2 when it is not positive.
func (h *Handler) keep() int {
	if n := h.settings.Server().BackupsToKeep; n > 0 {
		return n
	}
	return 2
}

func (h *Handler) folder() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dir
}

// put adds or replaces b in the index when b belongs to the active backup
// directory, reconciling both ID and FullPath collisions, then drops the
// oldest backups beyond keep (0 keeps all) and returns them.
func (h *Handler) put(b Backup, keep int) (expired []Backup) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dir != "" && b.BackupDirPath != "" && h.dir != b.BackupDirPath {
		return nil
	}
	kept := h.backups[:0]
	for _, x := range h.backups {
		if x.ID == b.ID || (b.FullPath != "" && x.FullPath == b.FullPath) {
			if x.ID == b.ID && x.FullPath != "" && x.FullPath != b.FullPath {
				expired = append(expired, x)
			}
			continue
		}
		kept = append(kept, x)
	}
	h.backups = append(kept, b)
	h.sortLocked()
	if excess := len(h.backups) - keep; keep > 0 && excess > 0 {
		expired = append(expired, h.backups[:excess]...)
		h.backups = h.backups[excess:]
	}
	return expired
}

// Create writes a new backup, indexes it, removes backups beyond the retention
// limit and notifies. The archive is a VACUUM INTO snapshot of the database
// plus the item and author metadata folders.
func (h *Handler) Create(ctx context.Context) (Backup, error) {
	h.createMu.Lock()
	defer h.createMu.Unlock()
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return Backup{}, errors.New("backup manager is closed")
	}
	slog.Info("[BackupManager] Running Backup") // BackupManager.js:335
	b, removed, err := h.create(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) && h.ctx.Err() != nil {
			slog.Info("[BackupManager] Backup canceled: shutting down", "error", err)
			return Backup{}, err
		}
		slog.Error("[BackupManager] Backup Failed", "error", err) // BackupManager.js:356
		h.notifyEvent(ctx, "onBackupFailed", map[string]any{"errorMsg": err.Error()})
		return Backup{}, err
	}
	slog.Info("[BackupManager] Backup successful", "id", b.ID) // BackupManager.js:366
	var removedOldest any = "false"                            // NotificationManager.js:69: removedOldest || 'false'
	if removed {
		removedOldest = true
	}
	h.notifyEvent(ctx, "onBackupCompleted", map[string]any{"completionTime": b.CreatedAt, "backupPath": b.FullPath, "backupSize": b.FileSize, "backupCount": len(h.list()), "removedOldest": removedOldest})
	return b, nil
}

func (h *Handler) notifyEvent(ctx context.Context, event string, data map[string]any) {
	if h.notify != nil {
		if err := h.notify(ctx, event, data); err != nil {
			slog.Warn("[BackupManager] notification failed", "event", event, "error", err)
		}
	}
}

func (h *Handler) create(ctx context.Context) (Backup, bool, error) {
	server := h.settings.Server()
	now := time.Now()
	id := now.Format("2006-01-02T1504")
	dir := h.folder()
	b := Backup{ID: id, Key: ptr("sqlite"), BackupDirPath: dir, DatePretty: now.Format(prettyDate), Filename: id + extension,
		FullPath: filepath.Join(dir, id+extension), Path: filepath.Join("backups", id+extension), CreatedAt: now.UnixMilli(), ServerVersion: version.Server}
	snapshot := filepath.Join(h.cfg.ConfigPath, "absdatabase."+id+".sqlite")
	_ = os.Remove(snapshot) // a leftover of a crashed backup
	defer os.Remove(snapshot)
	if err := vacuumInto(ctx, filepath.Join(h.cfg.ConfigPath, dbEntry), snapshot); err != nil {
		return Backup{}, false, fmt.Errorf("snapshot database: %w", err)
	}
	dirs := h.cfg.Dirs()
	var maxBytes int64
	if server.MaxBackupSize > 0 { // 0 is unlimited: BackupManager.js:46
		limit := server.MaxBackupSize * 1_000_000_000
		if limit < float64(math.MaxInt64) {
			maxBytes = max(1, int64(limit))
		}
	}
	if err := writeArchive(ctx, b, snapshot, dirs.Items, dirs.Authors, maxBytes); err != nil {
		return Backup{}, false, err
	}
	info, err := os.Stat(b.FullPath)
	if err != nil {
		return Backup{}, false, err
	}
	b.FileSize = info.Size()
	expired := h.put(b, h.keep())
	for _, old := range expired {
		h.removeFile(old)
	}
	return b, len(expired) > 0, nil
}

// vacuumInto writes a consistent snapshot of the database file, committed WAL
// contents included, through its own connection so the server's single
// connection is not blocked meanwhile.
func vacuumInto(ctx context.Context, dbPath, dest string) error {
	conn, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	conn.SetMaxOpenConns(1)
	_, err = conn.ExecContext(ctx, "VACUUM INTO ?", dest)
	if closeErr := conn.Close(); err == nil {
		err = closeErr
	}
	return err
}

// removeFile deletes the archive of b; failure is logged and keeps nothing.
func (h *Handler) removeFile(b Backup) bool {
	if err := os.Remove(b.FullPath); err != nil && !os.IsNotExist(err) {
		slog.Error("[BackupManager] Failed to remove backup", "error", err) // BackupManager.js:400
		return false
	}
	slog.Info("[BackupManager] Backup Removed", "id", b.ID) // BackupManager.js:398
	return true
}

func ptr[T any](v T) *T { return &v }
