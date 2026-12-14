package backup

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	extension       = ".audiobookshelf"
	dbEntry         = "absdatabase.sqlite"
	maxArchiveBytes = 20 << 30 // restore and upload cap
	prettyDate      = "Mon, Jan 2 2006 15:04"
)

// Backup is one archive, in the JSON shape of upstream's Backup.toJSON().
type Backup struct {
	ID            string  `json:"id"`
	Key           *string `json:"key"` // "sqlite"; null for the legacy value 1
	BackupDirPath string  `json:"backupDirPath"`
	DatePretty    string  `json:"datePretty"`
	FullPath      string  `json:"fullPath"`
	Path          string  `json:"path"`
	Filename      string  `json:"filename"`
	FileSize      int64   `json:"fileSize"`
	CreatedAt     int64   `json:"createdAt"`
	ServerVersion string  `json:"serverVersion"`
}

var errBackupTooLarge = errors.New("backup exceeds configured maximum size")

type limitWriter struct {
	w        io.Writer
	written  int64
	maxBytes int64
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if l.maxBytes > 0 && int64(len(p)) > l.maxBytes-l.written {
		return 0, errBackupTooLarge
	}
	n, err := l.w.Write(p)
	l.written += int64(n)
	return n, err
}

// writeArchive creates the zip of b: the database snapshot, the item and author
// metadata folders and the details file upstream reads back. When maxBytes is
// positive, writing stops mid-stream with errBackupTooLarge as soon as the
// output would exceed maxBytes. The archive is built in a temporary file beside
// b.FullPath (its name does not end in extension, so it is never indexed) and
// renamed into place when complete: a failure or cancellation removes the
// temporary file and leaves an existing archive of the same name intact.
func writeArchive(ctx context.Context, b Backup, snapshot, itemsDir, authorsDir string, maxBytes int64) error {
	out, err := os.CreateTemp(filepath.Dir(b.FullPath), ".backup-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := out.Name()
	cleanup := func() {
		_ = os.Remove(tmpPath)
	}
	// CreateTemp makes the file 0600; archives keep os.Create's usual mode.
	if err := out.Chmod(0o644); err != nil {
		_ = out.Close()
		cleanup()
		return err
	}
	var dst io.Writer = out
	if maxBytes > 0 {
		dst = &limitWriter{w: out, maxBytes: maxBytes}
	}
	zw := zip.NewWriter(dst)
	add := func(path, name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = io.Copy(w, f)
		return err
	}
	addTree := func(root, name string) error {
		if _, err := os.Stat(root); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fs.WalkDir(os.DirFS(root), ".", func(rel string, d fs.DirEntry, err error) error {
			switch {
			case err != nil || rel == ".":
				return err
			case d.IsDir():
				_, err = zw.Create(name + "/" + rel + "/")
				return err
			case d.Type()&fs.ModeSymlink != 0:
				// A link to a regular file is archived as that file; a dangling
				// link or a link to a directory would abort the whole backup.
				if info, statErr := os.Stat(filepath.Join(root, rel)); statErr != nil || !info.Mode().IsRegular() {
					slog.Warn("[BackupManager] Skipping symlink without a regular file target", "path", filepath.Join(root, rel), "error", statErr)
					return nil
				}
			case !d.Type().IsRegular():
				slog.Warn("[BackupManager] Skipping special file", "path", filepath.Join(root, rel))
				return nil
			}
			return add(filepath.Join(root, rel), name+"/"+rel)
		})
	}
	err = add(snapshot, dbEntry)
	if err == nil {
		err = addTree(itemsDir, "metadata-items")
	}
	if err == nil {
		err = addTree(authorsDir, "metadata-authors")
	}
	if err == nil {
		var w io.Writer
		if w, err = zw.Create("details"); err == nil {
			key := ""
			if b.Key != nil {
				key = *b.Key
			}
			_, err = fmt.Fprintf(w, "%s\n%s\n%d\n%s", b.ID, key, b.CreatedAt, b.ServerVersion)
		}
	}
	if err != nil {
		_ = out.Close()
		cleanup()
		return err
	}
	if err = errors.Join(zw.Close(), out.Sync(), out.Close()); err != nil {
		cleanup()
		return err
	}
	if err = os.Rename(tmpPath, b.FullPath); err != nil {
		cleanup()
		return err
	}
	return nil
}

// readBackup reads the details of an archive. The messages are upstream's
// (BackupManager.js:296-312); the upload route sends them to the client.
func readBackup(path string) (Backup, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return Backup{}, errors.New("Failed to read backup file - backup might not be a valid .zip file")
	}
	defer zr.Close()
	if _, err := fs.Stat(zr, dbEntry); err != nil {
		return Backup{}, errors.New("Invalid backup with no absdatabase.sqlite file - might be a backup created on an old Audiobookshelf server.")
	}
	const maxDetailsBytes = 1 << 20
	details, err := fs.Stat(zr, "details")
	if err != nil {
		return Backup{}, errors.New("Invalid backup file - missing details entry")
	}
	if details.Size() > maxDetailsBytes {
		return Backup{}, errors.New("Invalid backup file - details entry too large")
	}
	df, err := zr.Open("details")
	if err != nil {
		return Backup{}, errors.New("Invalid backup file - missing details entry")
	}
	defer df.Close()
	raw, err := io.ReadAll(io.LimitReader(df, maxDetailsBytes+1))
	if err != nil {
		return Backup{}, err
	}
	if len(raw) > maxDetailsBytes {
		return Backup{}, errors.New("Invalid backup file - details entry too large")
	}
	lines := strings.Split(string(raw), "\n")
	if len(lines) < 4 || strings.TrimSpace(lines[3]) == "" {
		return Backup{}, errors.New("Invalid backup. Might be from before version 2.0.0.")
	}
	created, _ := strconv.ParseInt(strings.TrimSpace(lines[2]), 10, 64) // upstream's Number() reads garbage as NaN, shown as 0
	key := ptr(strings.TrimSpace(lines[1]))
	if *key == "1" {
		key = nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return Backup{}, err
	}
	name := filepath.Base(path)
	return Backup{ID: strings.TrimSpace(lines[0]), Key: key, BackupDirPath: filepath.Dir(path), DatePretty: time.UnixMilli(created).Format(prettyDate),
		FullPath: path, Path: filepath.Join("backups", name), Filename: name, FileSize: info.Size(), CreatedAt: created, ServerVersion: strings.TrimSpace(lines[3])}, nil
}
