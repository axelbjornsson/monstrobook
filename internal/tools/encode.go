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

var errEncodeBusy = httpx.BadRequest("Audiobook is already processing")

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
	case h.has(b.item.ID, "encode-m4b"):
		return errEncodeBusy
	}
	params, err := parseEncodeParams(r.URL.Query())
	if err != nil {
		return err
	}
	title := db.Val(b.media.Title)
	j := h.newJob("encode-m4b", auth.User(r.Context()).ID, b, "Encoding M4b", "MessageTaskEncodingM4b",
		fmt.Sprintf("Encoding audiobook %q into a single m4b file.", title), "MessageTaskEncodingM4bDescription")
	h.mu.Lock()
	if h.hasLocked(b.item.ID, "encode-m4b") { // the check and the registration are one section
		h.mu.Unlock()
		j.cancel()
		return errEncodeBusy
	}
	started, ok := h.startLocked(j)
	h.mu.Unlock()
	if ok {
		h.launch(j, started, func() error { return h.merge(j, b, params) })
	}
	return httpx.Status(w, http.StatusOK)
}

// merge encodes the tracks into <item>.m4b: beside a single-file item, inside a
// folder item. The sources are copied to the item cache first.
func (h *Handler) merge(j *job, b book, params encodeParams) error {
	if err := os.MkdirAll(j.cache, 0o755); err != nil {
		return err
	}
	itemPath := db.Val(b.item.Path)
	name, dir := filepath.Base(itemPath), itemPath
	if b.item.IsFile {
		name, dir = strings.TrimSuffix(name, filepath.Ext(name)), filepath.Dir(itemPath)
	}
	target, temp := filepath.Join(dir, name+".m4b"), filepath.Join(j.cache, name+".tmp.m4b")
	_ = os.Remove(temp) // a leftover of an earlier attempt
	args := []string{"-y"}
	inputs := filepath.Join(j.cache, "inputs.txt")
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
		defer os.Remove(inputs)
		args = append(args, "-safe", "0", "-f", "concat", "-i", inputs)
	} else {
		args = append(args, "-i", b.files[0].path)
	}
	metadata := filepath.Join(j.cache, "encode-metadata.txt")
	if err := os.WriteFile(metadata, []byte(ffmetadata(b, true)), 0o600); err != nil {
		return err
	}
	defer os.Remove(metadata)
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
		_ = os.Remove(temp)
		if errors.Is(j.ctx.Err(), context.Canceled) {
			return errCanceled
		}
		return fmt.Errorf("ffmpeg m4b encode: %w", err)
	}
	for _, f := range b.files {
		if j.ctx.Err() != nil {
			_ = os.Remove(temp)
			return errCanceled
		}
		backup := backupPath(j.cache, b, f)
		if _, err := os.Stat(backup); err == nil {
			continue
		}
		if err := copyFile(f.path, backup); err != nil {
			_ = os.Remove(temp)
			return err
		}
	}
	return moveFile(temp, target)
}

// backupPath is where the original track is kept in the item cache: under its
// path relative to the item's folder, so tracks of different discs that share
// a name do not collide.
func backupPath(cache string, b book, f track) string {
	root := db.Val(b.item.Path)
	if b.item.IsFile {
		root = filepath.Dir(root)
	}
	if rel, err := filepath.Rel(root, f.path); err == nil && rel != "." && filepath.IsLocal(rel) {
		return filepath.Join(cache, rel)
	}
	return filepath.Join(cache, filepath.Base(f.path))
}

// moveFile renames src to dst. Across devices (the cache and the library can
// be different mounts) it copies into a dot-prefixed temp beside dst, which
// the scanner ignores, and renames that. src is removed once dst is in place
// or the move failed for good.
func moveFile(src, dst string) error {
	err := os.Rename(src, dst)
	if err == nil {
		return nil
	}
	if errors.Is(err, syscall.EXDEV) {
		beside := filepath.Join(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp")
		if err = copyFile(src, beside); err == nil {
			// copyFile creates 0600; keep the encoded file's mode, as a rename would.
			if info, statErr := os.Stat(src); statErr == nil {
				err = os.Chmod(beside, info.Mode().Perm())
			}
		}
		if err == nil {
			if err = os.Rename(beside, dst); err == nil {
				_ = os.Remove(src)
				return nil
			}
		}
		_ = os.Remove(beside)
	}
	_ = os.Remove(src)
	return err
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}
