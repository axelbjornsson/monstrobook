// Package media runs ffprobe and ffmpeg, and knows which file extensions are
// audio, image, ebook or other kinds (see kinds.go). It is the only place that resolves the tool paths (FFPROBE_PATH,
// FFMPEG_PATH) and the only reader of their output.
package media

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const commandWaitDelay = time.Second

func binary(env, name string) string {
	if p := strings.TrimSpace(os.Getenv(env)); p != "" {
		return p
	}
	return name
}

type Info struct {
	Format   Format    `json:"format"`
	Streams  []Stream  `json:"streams"`
	Chapters []Chapter `json:"chapters"`
}

type Format struct {
	Name     string            `json:"format_name"`
	LongName string            `json:"format_long_name"`
	Duration string            `json:"duration"`
	BitRate  string            `json:"bit_rate"`
	Tags     map[string]string `json:"tags"`
}

type Stream struct {
	Codec         string            `json:"codec_name"`
	CodecLong     string            `json:"codec_long_name"`
	Type          string            `json:"codec_type"`
	Index         int               `json:"index"`
	Channels      int               `json:"channels"`
	ChannelLayout string            `json:"channel_layout"`
	TimeBase      string            `json:"time_base"`
	BitRate       string            `json:"bit_rate"`
	Tags          map[string]string `json:"tags"`
	Disposition   struct {
		Default int `json:"default"`
	} `json:"disposition"`
}

type Chapter struct {
	StartTime string            `json:"start_time"`
	EndTime   string            `json:"end_time"`
	Start     json.Number       `json:"start"`
	End       json.Number       `json:"end"`
	TimeBase  string            `json:"time_base"`
	Tags      map[string]string `json:"tags"`
}

// Seconds are the chapter's start and end; ticks in the chapter's time base
// stand in for a missing start_time or end_time.
func (c Chapter) Seconds() (start, end float64) {
	start, _ = strconv.ParseFloat(c.StartTime, 64)
	end, _ = strconv.ParseFloat(c.EndTime, 64)
	if c.StartTime == "" {
		start = c.seconds(c.Start)
	}
	if c.EndTime == "" {
		end = c.seconds(c.End)
	}
	return start, end
}

func (c Chapter) seconds(ticks json.Number) float64 {
	n, _ := ticks.Int64()
	den := 1.0
	if parts := strings.Split(c.TimeBase, "/"); len(parts) == 2 {
		if parsed, err := strconv.ParseFloat(parts[1], 64); err == nil && parsed != 0 {
			den = parsed
		}
	}
	return float64(n) / den
}

func Probe(ctx context.Context, path string) (Info, error) {
	var info Info
	raw, err := run(ctx, binary("FFPROBE_PATH", "ffprobe"), "-v", "error", "-show_format", "-show_streams", "-show_chapters", "-of", "json", path)
	if err != nil {
		return info, err
	}
	return info, json.Unmarshal(raw, &info)
}

// ProbeRaw is ffprobe's full JSON report of a file (programs and private data
// included), for the route that hands it to the client unchanged.
func ProbeRaw(ctx context.Context, path string) (any, error) {
	raw, err := run(ctx, binary("FFPROBE_PATH", "ffprobe"), "-hide_banner", "-loglevel", "fatal", "-show_error", "-show_format", "-show_streams", "-show_programs", "-show_chapters", "-show_private_data", "-print_format", "json", path)
	if err != nil {
		return nil, err
	}
	var out any
	return out, json.Unmarshal(raw, &out)
}

// Run runs ffmpeg with the arguments. On failure the error carries what
// ffmpeg wrote to stderr.
func Run(ctx context.Context, args ...string) error {
	return RunStarted(ctx, nil, args...)
}

// RunWithStdin runs ffmpeg with stdin connected and the given arguments. On
// failure the error carries what ffmpeg wrote to stderr.
func RunWithStdin(ctx context.Context, stdin io.Reader, args ...string) error {
	_, err := runStarted(ctx, nil, stdin, false, binary("FFMPEG_PATH", "ffmpeg"), append([]string{"-hide_banner", "-loglevel", "error"}, args...))
	return err
}

// RunStarted runs ffmpeg and calls onStarted only after the executable starts
// successfully. The callback runs synchronously before waiting for completion.
// It shares Run's command configuration and error handling.
func RunStarted(ctx context.Context, onStarted func(), args ...string) error {
	_, err := runStarted(ctx, onStarted, nil, false, binary("FFMPEG_PATH", "ffmpeg"), append([]string{"-hide_banner", "-loglevel", "error"}, args...))
	return err
}

func run(ctx context.Context, bin string, args ...string) ([]byte, error) {
	return runStarted(ctx, nil, nil, true, bin, args)
}

// runStarted runs bin. Stdout is returned only when captureStdout is set
// (ffprobe); otherwise it is discarded. Stderr is kept as a bounded tail for
// the error.
func runStarted(ctx context.Context, onStarted func(), stdin io.Reader, captureStdout bool, bin string, args []string) ([]byte, error) {
	var stdout bytes.Buffer
	stderr := &tailBuffer{max: stderrTailBytes}
	cmd := exec.CommandContext(ctx, bin, args...)
	// WaitDelay bounds pipe draining after cancellation or direct-child exit;
	// it does not impose a runtime limit on a command that is still running.
	cmd.WaitDelay = commandWaitDelay
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, io.Discard, stderr
	if captureStdout {
		cmd.Stdout = &stdout
	}
	if err := cmd.Start(); err != nil {
		return nil, commandError(err, stderr.String())
	}
	if onStarted != nil {
		onStarted()
	}
	if err := cmd.Wait(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("%w: %w", ctxErr, commandError(err, stderr.String()))
		}
		return nil, commandError(err, stderr.String())
	}
	return stdout.Bytes(), nil
}

const stderrTailBytes = 4096

// tailBuffer keeps only the last max bytes written to it.
type tailBuffer struct {
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) >= t.max {
		t.buf = append(t.buf[:0], p[len(p)-t.max:]...)
		return n, nil
	}
	if over := len(t.buf) + len(p) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

func (t *tailBuffer) String() string { return string(t.buf) }

func commandError(err error, stderr string) error {
	if msg := strings.TrimSpace(stderr); msg != "" {
		return fmt.Errorf("%w: %s", err, msg[max(0, len(msg)-1024):])
	}
	return err
}

func FFmpegAvailable() bool {
	_, err := exec.LookPath(binary("FFMPEG_PATH", "ffmpeg"))
	return err == nil
}

// resizeSem bounds concurrent ffmpeg image-resize subprocesses across cover
// and author-image requests.
var resizeSem = make(chan struct{}, max(1, runtime.GOMAXPROCS(0)))

type resizeFlight struct {
	done   chan struct{}
	cancel context.CancelFunc
	err    error
	refs   int
}

var (
	resizeMu      sync.Mutex
	resizeFlights = map[string]*resizeFlight{}
)

// runAtomicOutput runs ffmpeg writing into a sibling temp file that preserves
// output's extension (required for ffmpeg muxer selection), removing the temp
// file on error and atomically renaming it into output on success.
func runAtomicOutput(ctx context.Context, output string, buildArgs func(tmp string) []string) error {
	dir := filepath.Dir(output)
	ext := filepath.Ext(output)
	tmp, err := os.CreateTemp(dir, ".ffmpeg-*"+ext)
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := Run(ctx, buildArgs(tmpPath)...); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, output); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// ResizeImage is ffmpegHelpers.resizeImage: scale to width/height, with -1
// preserving the aspect ratio; the output extension selects the muxer.
// JPEG and PNG outputs are resized natively in Go; other formats fall back to
// bounded, deduplicated, atomic ffmpeg execution.
func ResizeImage(ctx context.Context, input, output string, width, height int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key := filepath.Clean(output)
	resizeMu.Lock()
	flight := resizeFlights[key]
	if flight == nil {
		flightCtx, cancel := context.WithCancel(context.Background())
		flight = &resizeFlight{done: make(chan struct{}), cancel: cancel, refs: 1}
		resizeFlights[key] = flight
		go func() {
			defer func() {
				cancel()
				resizeMu.Lock()
				delete(resizeFlights, key)
				resizeMu.Unlock()
				close(flight.done)
			}()
			flight.err = runResizeImage(flightCtx, input, output, width, height)
		}()
	} else {
		flight.refs++
	}
	resizeMu.Unlock()

	select {
	case <-flight.done:
		return flight.err
	case <-ctx.Done():
		resizeMu.Lock()
		flight.refs--
		if flight.refs == 0 {
			flight.cancel()
		}
		resizeMu.Unlock()
		return ctx.Err()
	}
}

func runResizeImage(ctx context.Context, input, output string, width, height int) error {
	if !forceExternalMedia() {
		ok, err := resizeImageNative(input, output, width, height)
		if err != nil {
			return err // a decompression bomb is refused, not handed to ffmpeg
		}
		if ok {
			return nil
		}
	}
	select {
	case resizeSem <- struct{}{}:
		defer func() { <-resizeSem }()
	case <-ctx.Done():
		return ctx.Err()
	}
	return runAtomicOutput(ctx, output, func(tmp string) []string {
		return []string{"-y", "-i", input, "-vf", fmt.Sprintf("scale=%d:%d", width, height), tmp}
	})
}

// ExtractCover extracts embedded cover art from audioPath to coverPath using
// pure-Go parsers when the embedded image format matches coverPath's extension,
// falling back to atomic ffmpeg output otherwise.
func ExtractCover(ctx context.Context, audioPath, coverPath string) error {
	if !forceExternalMedia() && extractCoverNative(audioPath, coverPath) {
		return nil
	}
	return runAtomicOutput(ctx, coverPath, func(tmp string) []string {
		return []string{"-y", "-i", audioPath, "-map", "0:v:0", "-frames:v", "1", tmp}
	})
}
