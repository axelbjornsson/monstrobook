package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/httpx"
	"monstrobook/internal/media"
)

type encodeParams struct {
	codec    string
	channels string
	bitrate  string
}

var (
	codecRe   = regexp.MustCompile(`^[a-zA-Z0-9_]{1,32}$`)
	bitrateRe = regexp.MustCompile(`^[0-9]+[kKmM]?$`)
)

func parseEncodeParams(query url.Values) (encodeParams, error) {
	params := encodeParams{
		codec:    cmp.Or(query.Get("codec"), "aac"),
		channels: cmp.Or(query.Get("channels"), "2"),
		bitrate:  cmp.Or(query.Get("bitrate"), "128k"),
	}
	if !codecRe.MatchString(params.codec) {
		return encodeParams{}, httpx.BadRequest("Invalid codec")
	}
	if len(params.channels) != 1 || params.channels[0] < '1' || params.channels[0] > '8' {
		return encodeParams{}, httpx.BadRequest("Invalid channels")
	}
	if len(params.bitrate) > 16 || !bitrateRe.MatchString(params.bitrate) || strings.Trim(params.bitrate, "0kKmM") == "" {
		return encodeParams{}, httpx.BadRequest("Invalid bitrate")
	}
	return params, nil
}

// encode starts the merge of the audiobook into one m4b file
// (AbMergeManager.startAudiobookMerge).
func (h *Handler) encode(w http.ResponseWriter, r *http.Request, b book) error {
	switch {
	case !b.isBook():
		return httpx.BadRequest("Invalid library item: not a book")
	case len(b.files) == 0:
		return httpx.BadRequest("Invalid audiobook: no audio tracks")
	}
	params, err := parseEncodeParams(r.URL.Query())
	if err != nil {
		return err
	}
	title := db.Val(b.media.Title)
	j := h.newJob("encode-m4b", auth.User(r.Context()).ID, b, "Encoding M4b", "MessageTaskEncodingM4b",
		fmt.Sprintf("Encoding audiobook %q into a single m4b file.", title), "MessageTaskEncodingM4bDescription")
	if _, duplicate := h.tryStart(j, func() error { return h.merge(j, b, params) }); duplicate {
		return httpx.BadRequest("Audiobook is already processing")
	}
	return httpx.Status(w, http.StatusOK)
}

// merge encodes the tracks into <item>.m4b: beside a single-file item, inside a
// folder item. The sources are copied to the item cache first.
func (h *Handler) merge(j *job, b book, params encodeParams) error {
	if err := os.MkdirAll(j.temp, 0o755); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(j.temp) }()
	itemPath := db.Val(b.item.Path)
	name, dir := filepath.Base(itemPath), itemPath
	if b.item.IsFile {
		name, dir = strings.TrimSuffix(name, filepath.Ext(name)), filepath.Dir(itemPath)
	}
	target, temp := filepath.Join(dir, name+".m4b"), filepath.Join(j.temp, name+".tmp.m4b")
	args := []string{"-y"}
	inputs := filepath.Join(j.temp, "inputs.txt")
	if len(b.files) > 1 {
		var list strings.Builder
		for _, f := range b.files {
			abs, err := filepath.Abs(f.path)
			if err != nil {
				return err
			}
			fmt.Fprintf(&list, "file '%s'\n", strings.ReplaceAll(abs, "'", `'\''`))
		}
		if err := os.WriteFile(inputs, []byte(list.String()), 0o600); err != nil {
			return err
		}
		args = append(args, "-safe", "0", "-f", "concat", "-i", inputs)
	} else {
		args = append(args, "-i", b.files[0].path)
	}
	metadata := filepath.Join(j.temp, "metadata.txt")
	if err := os.WriteFile(metadata, []byte(ffmetadata(b, true)), 0o600); err != nil {
		return err
	}
	// Every input comes before the output options: an option that follows
	// "-i cover" and precedes it is read as the cover input's option. The cover
	// is a still image, so it is encoded as mjpeg (the mp4 muxer takes it).
	args = append(args, "-i", metadata)
	var cover []string
	if path := b.cover(); path != "" {
		args = append(args, "-i", path)
		cover = []string{"-map", "2:v?", "-c:v", "mjpeg", "-disposition:v", "attached_pic"}
	}
	args = append(args, "-map", "0:a", "-map_metadata", "1", "-map_chapters", "1")
	args = append(args, cover...)
	args = append(args, "-acodec", params.codec, "-ac", params.channels, "-b:a", params.bitrate, "-f", "mp4", temp)
	if err := media.Run(j.ctx, args...); err != nil {
		if errors.Is(j.ctx.Err(), context.Canceled) {
			return errCanceled
		}
		return fmt.Errorf("ffmpeg m4b encode: %w", err)
	}
	if err := os.MkdirAll(j.cache, 0o755); err != nil {
		return err
	}
	for _, f := range b.files {
		if j.ctx.Err() != nil {
			return errCanceled
		}
		backup := backupPath(j.cache, b, f.path)
		if _, err := os.Stat(backup); err == nil {
			continue
		}
		if err := copyFile(f.path, backup); err != nil {
			return err
		}
	}
	unignore := h.ignoreWatch(dir)
	defer unignore()
	if err := moveFile(temp, target); err != nil {
		return err
	}
	cleanTarget := filepath.Clean(target)
	for _, f := range b.files {
		if filepath.Clean(f.path) == cleanTarget {
			continue
		}
		if _, err := os.Stat(backupPath(j.cache, b, f.path)); err != nil {
			return fmt.Errorf("missing backup for %s: %w", f.path, err)
		}
		if err := os.Remove(f.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func backupPath(cacheDir string, b book, trackPath string) string {
	if !b.item.IsFile {
		if rel, err := filepath.Rel(db.Val(b.item.Path), trackPath); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.Join(cacheDir, rel)
		}
	}
	return filepath.Join(cacheDir, filepath.Base(trackPath))
}

func copyFile(src, dst string) error {
	return copyFileWithMode(src, dst, 0o600)
}

func copyFileWithMode(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".*.tmp")
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// moveFile renames src to dst, falling back to a synced sibling copy + rename
// when src and dst live on different filesystems (EXDEV).
func moveFile(src, dst string) error {
	err := os.Rename(src, dst)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	if err := copyFileWithMode(src, dst, 0o644); err != nil {
		return err
	}
	_ = os.Remove(src)
	return nil
}
