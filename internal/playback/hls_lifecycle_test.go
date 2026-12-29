package playback

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"monstrobook/internal/db"
	"monstrobook/internal/testassert"
)

// The oracle is server/objects/Stream.js:219,343-376: short successful
// transcodes open once, do not emit ready, and close only when requested.
func TestStreamLifecycleRealCompletion(t *testing.T) {
	binary, err := exec.LookPath("ffmpeg")
	testassert.NoError(t, err)
	e := newEnv(t)
	if output, err := exec.Command(binary, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "sine=duration=1", "-c:a", "aac", "-f", "adts", "-y", e.media).CombinedOutput(); err != nil {
		t.Fatalf("generate media: %v: %s", err, output)
	}
	t.Setenv("FFMPEG_PATH", binary)
	id, dir := e.startTranscoded(t)
	st := e.streamOf(id)
	select {
	case <-st.done:
	case <-time.After(10 * time.Second):
		t.Fatal("ffmpeg did not exit")
	}
	if n := e.events("stream_open"); n != 1 {
		t.Errorf("stream_open = %d, want 1", n)
	}
	if n := e.events("stream_progress"); n != 1 {
		t.Errorf("initial progress count = %d, want 1", n)
	}
	e.mu.Lock()
	openJSON, openErr := json.Marshal(e.payload["stream_open"])
	progressJSON, progressErr := json.Marshal(e.payload["stream_progress"])
	e.mu.Unlock()
	if openErr != nil || progressErr != nil {
		t.Fatalf("encode event: %v, %v", openErr, progressErr)
	}
	var opened struct {
		ID                 string  `json:"id"`
		UserID             string  `json:"userId"`
		SegmentLength      int     `json:"segmentLength"`
		PlaylistPath       string  `json:"playlistPath"`
		ClientPlaylistURI  string  `json:"clientPlaylistUri"`
		StartTime          float64 `json:"startTime"`
		SegmentStartNumber int     `json:"segmentStartNumber"`
		Complete           bool    `json:"isTranscodeComplete"`
		LibraryItem        struct {
			ID string `json:"id"`
		} `json:"libraryItem"`
		Episode *json.RawMessage `json:"episode"`
	}
	testassert.NoError(t, json.Unmarshal(openJSON, &opened))
	if opened.ID != id || opened.UserID != listenerID || opened.SegmentLength != 6 || opened.ClientPlaylistURI != "/hls/"+id+"/output.m3u8" || opened.PlaylistPath != filepath.Join(dir, "output.m3u8") || opened.StartTime != 27.5 || opened.SegmentStartNumber != 0 || opened.Complete || opened.LibraryItem.ID != sagaItem || opened.Episode != nil {
		t.Errorf("open payload = %s", openJSON)
	}
	var initial struct {
		Stream      string `json:"stream"`
		Percent     string `json:"percent"`
		Chunks      []any  `json:"chunks"`
		NumSegments int    `json:"numSegments"`
	}
	testassert.NoError(t, json.Unmarshal(progressJSON, &initial))
	if initial.Stream != id || initial.Percent != "0%" || initial.Chunks == nil || len(initial.Chunks) != 0 || initial.NumSegments != 0 {
		t.Errorf("initial progress = %s", progressJSON)
	}
	time.Sleep(2200 * time.Millisecond) // allow a wrongly retained completion timer to fire
	if n := e.events("stream_ready"); n != 0 {
		t.Errorf("stream_ready = %d; upstream clears completion timer", n)
	}
	if _, err := os.Stat(filepath.Join(dir, "output-0.ts")); err != nil {
		t.Error(err)
	}
	e.expect(t, 200, listenerID, "POST", "/api/session/"+id+"/close", "")
	if n := e.events("stream_closed"); n != 1 {
		t.Errorf("stream_closed = %d, want 1", n)
	}
	e.mu.Lock()
	closedID, _ := e.payload["stream_closed"].(string)
	e.mu.Unlock()
	if closedID != id {
		t.Errorf("closed payload = %q, want %q", closedID, id)
	}
	e.Close()
	if n := e.events("stream_closed"); n != 1 {
		t.Errorf("duplicate stream_closed = %d", n)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, event := range e.sent {
		if event.Event == "stream_open" || event.Event == "stream_progress" || event.Event == "stream_closed" {
			if event.Audience != listenerID {
				t.Errorf("event %s leaked to %q", event.Event, event.Audience)
			}
		}
	}
}

func TestStreamLifecycleRealFailure(t *testing.T) {
	binary, err := exec.LookPath("ffmpeg")
	testassert.NoError(t, err)
	e := newEnv(t)
	t.Setenv("FFMPEG_PATH", binary)
	id, dir := lifecycleStart(t, e)
	waitLifecycleEvent(e, "stream_error")
	assertStreamError(t, e, id)
	if n := e.events("stream_error"); n != 1 {
		t.Errorf("stream_error = %d, want 1", n)
	}
	if n := e.events("stream_open"); n != 0 {
		t.Errorf("failed stream opened %d times", n)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("failed stream directory survived: %v", err)
	}
	testassert.CheckStatus(t, e.serve(t, "", "GET", "/hls/"+id+"/output.m3u8", ""), 404, "failed stream HLS")
	if open := e.openIDs(t); len(open) != 0 {
		t.Errorf("failed transcode left zombie open sessions: %v", open)
	}
	if n := e.events("user_session_closed"); n != 1 {
		t.Errorf("user_session_closed = %d, want 1", n)
	}
	e.expect(t, 404, listenerID, "POST", "/api/session/"+id+"/close", "")
	if n := e.events("stream_closed"); n != 0 {
		t.Errorf("failed stream also closed %d times", n)
	}
}

func TestStreamLifecycleMissingFileFailsAsynchronously(t *testing.T) {
	binary, err := exec.LookPath("ffmpeg")
	testassert.NoError(t, err)
	e := newEnv(t)
	t.Setenv("FFMPEG_PATH", binary)
	testassert.NoError(t, os.Remove(e.media))
	id, dir := lifecycleStart(t, e)
	waitLifecycleEvent(e, "stream_error")
	assertStreamError(t, e, id)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("failed stream directory survived: %v", err)
	}
	testassert.CheckStatus(t, e.serve(t, "", "GET", "/hls/"+id+"/output.m3u8", ""), 404, "failed stream HLS")
}

// Files are the externally visible HLS output, not emulated JS/TS objects.
// Stream.js:151-214 polls this output and reports contiguous segment ranges.
func TestStreamLifecycleIncrementalFiles(t *testing.T) {
	e := newEnv(t)
	id, dir := e.startTranscoded(t)
	for _, name := range []string{"output-1.ts", "output-3.ts", "output-4.ts"} {
		testassert.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("segment"), 0600))
	}
	deadline := time.Now().Add(3 * time.Second)
	for e.events("stream_progress") < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	e.mu.Lock()
	raw, err := json.Marshal(e.payload["stream_progress"])
	e.mu.Unlock()
	testassert.NoError(t, err)
	var got struct {
		Stream      string `json:"stream"`
		Percent     string `json:"percent"`
		Chunks      []any  `json:"chunks"`
		NumSegments int    `json:"numSegments"`
	}
	testassert.NoError(t, json.Unmarshal(raw, &got))
	if got.Stream != id || got.Percent != "27.27%" || got.NumSegments != 11 || !reflect.DeepEqual(got.Chunks, []any{float64(1), "3-4"}) {
		t.Errorf("incremental progress = %s", raw)
	}
	if n := e.events("stream_open"); n != 0 {
		t.Errorf("opened with only three segments: %d", n)
	}
	for _, name := range []string{"output-0.ts", "output-2.ts", "output-5.ts", "output-6.ts"} {
		testassert.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("segment"), 0600))
	}
	deadline = time.Now().Add(3 * time.Second)
	for e.events("stream_open") == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := e.events("stream_open"); n != 1 {
		t.Errorf("opened with seven segments = %d, want 1", n)
	}
}

func TestStreamLifecycleExecStartupFailure(t *testing.T) {
	e := newEnv(t)
	binary := filepath.Join(t.TempDir(), "ffmpeg")
	testassert.NoError(t, os.WriteFile(binary, []byte("#!/nonexistent/abs-ffmpeg-interpreter\n"), 0700))
	t.Setenv("FFMPEG_PATH", binary)
	id, dir := lifecycleStart(t, e)
	waitLifecycleEvent(e, "stream_error")
	assertStreamError(t, e, id)
	if n := e.events("stream_error"); n != 1 {
		t.Errorf("stream_error = %d, want 1", n)
	}
	if n := e.events("stream_progress"); n != 0 {
		t.Errorf("exec failure emitted %d progress events before process start", n)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("failed exec directory survived: %v", err)
	}
}

func TestStreamLifecycleHandlerCloseReapsAndClosesOnce(t *testing.T) {
	e := newEnv(t)
	bin := filepath.Join(t.TempDir(), "ffmpeg")
	testassert.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\nwhile :; do :; done\n"), 0700))
	t.Setenv("FFMPEG_PATH", bin)
	id, _ := lifecycleStart(t, e)
	waitLifecycleEvent(e, "stream_progress")
	st := e.streamOf(id)
	e.Handler.Close()
	select {
	case <-st.done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler close returned before the FFmpeg supervisor was reaped")
	}
	if n := e.events("stream_closed"); n != 1 {
		t.Fatalf("stream_closed = %d, want 1", n)
	}
	time.Sleep(100 * time.Millisecond)
	if n := e.events("stream_closed"); n != 1 || e.events("stream_error") != 0 {
		t.Fatalf("events after close: stream_closed=%d stream_error=%d", n, e.events("stream_error"))
	}
}

func TestStreamLifecycleHandlerCloseBoundsInheritedPipeDrain(t *testing.T) {
	e := newEnv(t)
	marker := filepath.Join(t.TempDir(), "child.pid")
	bin := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\nsleep 30 &\necho $! > '" + marker + "'\nwhile :; do :; done\n"
	testassert.NoError(t, os.WriteFile(bin, []byte(script), 0700))
	t.Setenv("FFMPEG_PATH", bin)
	id, _ := lifecycleStart(t, e)
	waitLifecycleEvent(e, "stream_progress")
	var pid int
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(marker)
		if err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(data))) // retry while the shell is still writing the marker
			if pid > 0 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("fixture child did not start")
	}
	closed := make(chan struct{})
	t.Cleanup(func() {
		process, err := os.FindProcess(pid)
		if err != nil {
			t.Errorf("find inherited-pipe fixture child: %v", err)
		} else if err := process.Kill(); err != nil {
			// The child may have exited on its own before cleanup.
			t.Logf("kill inherited-pipe fixture child: %v", err)
		}
		<-closed
	})
	go func() {
		e.Handler.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(4 * time.Second):
		t.Errorf("Close blocked beyond four seconds after cancellation with inherited output pipe, stream=%s", id)
		process, err := os.FindProcess(pid)
		if err == nil {
			if err := process.Kill(); err != nil {
				// The child may have exited independently after the timeout.
				t.Logf("kill inherited-pipe fixture child after timeout: %v", err)
			}
		}
		<-closed
	}
}

func TestStreamLifecycleRetriesAACAfterCopyFailure(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	var books []db.Book
	testassert.NoError(t, e.d.Select(ctx, &books, `SELECT * FROM books`))
	for _, book := range books {
		for i := range book.AudioFiles.V {
			book.AudioFiles.V[i].Metadata.Ext = ".m4b"
		}
		testassert.NoError(t, e.d.Update(ctx, "books", &book, "audioFiles"))
	}
	seen := filepath.Join(t.TempDir(), "codecs")
	bin := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\nprevious=\ncodec=\nfor arg in \"$@\"; do if [ \"$previous\" = -c:a ]; then codec=$arg; fi; previous=$arg; done\nprintf '%s\\n' \"$codec\" >> '" + seen + "'\nif [ \"$codec\" = copy ]; then echo 'Invalid data found when processing input' >&2; exit 1; fi\nexit 0\n"
	testassert.NoError(t, os.WriteFile(bin, []byte(script), 0700))
	t.Setenv("FFMPEG_PATH", bin)
	id, _ := lifecycleStart(t, e)
	waitLifecycleEvent(e, "stream_open")
	codecs, err := os.ReadFile(seen)
	testassert.NoError(t, err)
	if string(codecs) != "copy\naac\n" {
		t.Fatalf("FFmpeg codecs = %q, want copy then aac", codecs)
	}
	if e.events("stream_error") != 0 {
		t.Fatal("AAC retry emitted stream_error")
	}
	st := e.streamOf(id)
	e.Handler.Close() // cancel while the AAC retry's delayed ready loop is pending
	select {
	case <-st.done:
	case <-time.After(time.Second):
		t.Fatal("close did not stop the completed retry supervisor")
	}
}

func TestWriteConcatFileMultiTrackBoundaries(t *testing.T) {
	dir := t.TempDir()
	files := []db.AudioFile{
		{Index: 1, Duration: db.Ptr(100.0), Metadata: db.FileMetadata{Path: "/audio/01-part'one.mp3"}},
		{Index: 2, Duration: db.Ptr(150.0), Metadata: db.FileMetadata{Path: "/audio/02-part.mp3"}},
		{Index: 3, Duration: db.Ptr(120.0), Metadata: db.FileMetadata{Path: "/audio/03-part.mp3"}},
	}
	cases := map[string]struct {
		start     float64
		wantStart float64
		wantBody  string
	}{
		"from start": {
			start:     0,
			wantStart: 0,
			wantBody:  "file '/audio/01-part'\\''one.mp3'\nduration 100\n\nfile '/audio/02-part.mp3'\nduration 150\n\nfile '/audio/03-part.mp3'\nduration 120",
		},
		"exact track 2 boundary": {
			start:     100,
			wantStart: 100,
			wantBody:  "file '/audio/02-part.mp3'\nduration 150\n\nfile '/audio/03-part.mp3'\nduration 120",
		},
		"inside track 3": {
			start:     270,
			wantStart: 250,
			wantBody:  "file '/audio/03-part.mp3'\nduration 120",
		},
		"past end keeps last track": {
			start:     500,
			wantStart: 250,
			wantBody:  "file '/audio/03-part.mp3'\nduration 120",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(dir, "files.txt")
			gotStart, err := writeConcatFile(files, out, tc.start)
			testassert.NoError(t, err)
			if gotStart != tc.wantStart {
				t.Errorf("trackStartTime = %v, want %v", gotStart, tc.wantStart)
			}
			raw, err := os.ReadFile(out)
			testassert.NoError(t, err)
			if string(raw) != tc.wantBody {
				t.Errorf("files.txt =\n%s\nwant:\n%s", raw, tc.wantBody)
			}
		})
	}
}

func TestMultiFileHLSTranscodeSeekAndResume(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	mediaDir := t.TempDir()
	trackPaths := []string{
		filepath.Join(mediaDir, "track1.mp3"),
		filepath.Join(mediaDir, "track2.mp3"),
		filepath.Join(mediaDir, "track3.mp3"),
	}
	for _, p := range trackPaths {
		testassert.NoError(t, os.WriteFile(p, []byte("mp3"), 0600))
	}
	var book db.Book
	testassert.NoError(t, e.d.Get(ctx, &book, `SELECT * FROM books WHERE id = ?`, sagaBook))
	book.AudioFiles.V = []db.AudioFile{
		{Index: 1, Ino: "1", Duration: db.Ptr(100.0), Metadata: db.FileMetadata{Path: trackPaths[0], Ext: ".mp3", Filename: "track1.mp3"}},
		{Index: 2, Ino: "2", Duration: db.Ptr(150.0), Metadata: db.FileMetadata{Path: trackPaths[1], Ext: ".mp3", Filename: "track2.mp3"}},
		{Index: 3, Ino: "3", Duration: db.Ptr(120.0), Metadata: db.FileMetadata{Path: trackPaths[2], Ext: ".mp3", Filename: "track3.mp3"}},
	}
	book.Duration = db.Ptr(370.0)
	testassert.NoError(t, e.d.Update(ctx, "books", &book, "audioFiles", "duration"))
	if _, err := e.d.Exec(ctx, `UPDATE mediaProgresses SET currentTime = 300, duration = 370 WHERE userId = ? AND mediaItemId = ?`, listenerID, sagaBook); err != nil {
		t.Fatal(err)
	}

	captureDir := t.TempDir()
	bin := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\n" +
		"run=$(($(ls '" + captureDir + "'/done-* 2>/dev/null | wc -l) + 1))\n" +
		"printf '%s\\n' \"$@\" > '" + captureDir + "/args-'\"$run\"\n" +
		"prev=\nfor arg in \"$@\"; do\n" +
		"  if [ \"$prev\" = -i ]; then cp \"$arg\" '" + captureDir + "/concat-'\"$run\"; fi\n" +
		"  prev=$arg\ndone\n" +
		": > '" + captureDir + "/done-'\"$run\"\n" +
		"exec sleep 30\n"
	testassert.NoError(t, os.WriteFile(bin, []byte(script), 0700))
	t.Setenv("FFMPEG_PATH", bin)

	id, _ := lifecycleStart(t, e)
	waitForFile(t, filepath.Join(captureDir, "done-1"))

	// Initial resume at 300s seeks back 30s -> 270s (20s into track 3, which starts at 250s).
	wantConcat := "file '" + trackPaths[2] + "'\nduration 120"
	rawConcat, err := os.ReadFile(filepath.Join(captureDir, "concat-1"))
	testassert.NoError(t, err)
	if string(rawConcat) != wantConcat {
		t.Fatalf("initial files.txt =\n%s\nwant:\n%s", rawConcat, wantConcat)
	}
	rawArgs, err := os.ReadFile(filepath.Join(captureDir, "args-1"))
	testassert.NoError(t, err)
	args1 := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	assertArgsContainPair(t, args1, "-seek_timestamp", "1")
	assertArgsContainPair(t, args1, "-ss", "20.0s")
	assertArgsContainPair(t, args1, "-start_number", "45")

	// Seeking backward to segment 20 (at = 120s, seek = 90s -> segment 15) rewrites files.txt from track 1.
	e.expect(t, 404, "", "GET", "/hls/"+id+"/output-20.ts", "")
	waitIdle(t, e.streamOf(id), 15)
	waitForFile(t, filepath.Join(captureDir, "done-2"))
	rawConcat2, err := os.ReadFile(filepath.Join(captureDir, "concat-2"))
	testassert.NoError(t, err)
	wantConcat2 := "file '" + trackPaths[0] + "'\nduration 100\n\nfile '" + trackPaths[1] + "'\nduration 150\n\nfile '" + trackPaths[2] + "'\nduration 120"
	if string(rawConcat2) != wantConcat2 {
		t.Fatalf("reset files.txt =\n%s\nwant:\n%s", rawConcat2, wantConcat2)
	}
	rawArgs2, err := os.ReadFile(filepath.Join(captureDir, "args-2"))
	testassert.NoError(t, err)
	args2 := strings.Split(strings.TrimSpace(string(rawArgs2)), "\n")
	assertArgsContainPair(t, args2, "-seek_timestamp", "1")
	assertArgsContainPair(t, args2, "-ss", "90.0s")
	assertArgsContainPair(t, args2, "-start_number", "15")
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func assertArgsContainPair(t *testing.T, args []string, flag, val string) {
	t.Helper()
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == val {
			return
		}
	}
	t.Fatalf("ffmpeg args %v missing %s %s", args, flag, val)
}

// Failure may detach the stream before the play HTTP response arrives. Observe
// the event and capability URL rather than requiring an internal stream pointer.
func lifecycleStart(t *testing.T, e *env) (string, string) {
	t.Helper()
	w := e.expect(t, 200, listenerID, "POST", "/api/items/"+sagaItem+"/play", `{"forceTranscode":true}`)
	var session struct {
		ID string `json:"id"`
	}
	testassert.NoError(t, json.Unmarshal(w.Body.Bytes(), &session))
	return session.ID, filepath.Join(e.streams, session.ID)
}

func waitLifecycleEvent(e *env, name string) {
	deadline := time.Now().Add(3 * time.Second)
	for e.events(name) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
}

func assertStreamError(t *testing.T, e *env, id string) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	raw, err := json.Marshal(e.payload["stream_error"])
	testassert.NoError(t, err)
	var payload struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}
	testassert.NoError(t, json.Unmarshal(raw, &payload))
	if payload.ID != id || payload.Error == "" {
		t.Errorf("error payload = %s", raw)
	}
	for _, event := range e.sent {
		if event.Event == "stream_error" && event.Audience != listenerID {
			t.Errorf("error audience = %q", event.Audience)
		}
	}
}

func TestStreamStopWaitsForCheckSegmentRestart(t *testing.T) {
	e := newEnv(t)
	id, dir := e.startTranscoded(t)
	st := e.streamOf(id)
	testassert.NoError(t, os.WriteFile(filepath.Join(dir, "output-1.ts"), []byte("segment"), 0600))
	e.expect(t, 404, "", "GET", "/hls/"+id+"/output-12.ts", "")
	// Immediately close handler while checkSegment restart goroutine is active;
	// stop must wait for all spawned goroutines before removing dir.
	e.Handler.Close()
	st.mu.Lock()
	closedState := st.state
	st.mu.Unlock()
	if closedState != streamClosed {
		t.Fatalf("state = %d, want streamClosed", closedState)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("stream directory survived Close after checkSegment: %v", err)
	}
}

func TestStreamFailsImmediatelyOnNoSpaceLeftOnDevice(t *testing.T) {
	e := newEnv(t)
	runsFile := filepath.Join(t.TempDir(), "runs.txt")
	bin := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\necho run >> '" + runsFile + "'\necho 'write error: No space left on device' >&2\nexit 1\n"
	testassert.NoError(t, os.WriteFile(bin, []byte(script), 0o700))
	t.Setenv("FFMPEG_PATH", bin)

	id, dir := lifecycleStart(t, e)
	waitLifecycleEvent(e, "stream_error")
	assertStreamError(t, e, id)

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("failed stream dir still exists: %v", err)
	}
	raw, err := os.ReadFile(runsFile)
	testassert.NoError(t, err)
	if runs := len(strings.Split(strings.TrimSpace(string(raw)), "\n")); runs != 1 {
		t.Fatalf("ffmpeg ran %d times on ENOSPC, want 1 (no AAC retry)", runs)
	}
}
