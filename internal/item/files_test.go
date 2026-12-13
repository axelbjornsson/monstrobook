package item

import (
	"archive/zip"
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"monstrobook/internal/auth"
	"monstrobook/internal/settings"
)

var (
	uploaderUser = user("u1", "root", `{"accessAllLibraries":true,"accessAllTags":true,"update":true,"upload":true,"download":true}`)
	noRightsUser = user("u9", "user", `{"accessAllLibraries":true,"accessAllTags":true}`)
	otherLibUser = user("u8", "user", `{"librariesAccessible":["lp"],"accessAllTags":true,"update":true,"upload":true,"download":true}`)
)

// libraryFileJSON is a libraryFiles entry (with the audio fields books.audioFiles also reads).
func libraryFileJSON(ino, path string) string {
	return fmt.Sprintf(`{"ino":%q,"metadata":{"filename":%q,"ext":%q,"path":%q,"relPath":%q,"size":10},"addedAt":1,"updatedAt":2,"fileType":"audio","isSupplementary":null}`,
		ino, filepath.Base(path), filepath.Ext(path), path, filepath.Base(path))
}

// mount puts the files into the library folder of i1: the audio file audio-1
// (also its only audio track) and any extra libraryFiles entries.
func (r *rig) mount(extra ...string) (dir string) {
	r.t.Helper()
	dir = r.t.TempDir()
	book := filepath.Join(dir, "The Book")
	audio := filepath.Join(book, "01.mp3")
	mustWrite(r.t, audio, "0123456789")
	files := append([]string{libraryFileJSON("audio-1", audio)}, extra...)
	r.exec(`UPDATE libraryFolders SET path=? WHERE id='f1'`, dir)
	r.exec(`UPDATE libraryItems SET path=?, libraryFiles=? WHERE id='i1'`, book, "["+strings.Join(files, ",")+"]")
	r.exec(`UPDATE books SET audioFiles=? WHERE id='b1'`, "["+strings.Replace(libraryFileJSON("audio-1", audio), `"fileType":"audio",`, `"index":1,"duration":12.5,`, 1)+"]")
	r.takeEvents()
	return book
}

func (r *rig) request(u *auth.Principal, method, target, ctype, body string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	r.mux.ServeHTTP(rec, req.WithContext(auth.WithUser(req.Context(), u)))
	return rec
}

func TestServeFileHonoursRangeLibraryAndPermissions(t *testing.T) {
	r := newRig(t)
	book := r.mount()
	rec := r.request(readerUser, "GET", "/api/items/i1/file/audio-1", "", "", "Range", "bytes=2-4")
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "234" || rec.Header().Get("Content-Range") != "bytes 2-4/10" || rec.Header().Get("Content-Type") != "audio/mpeg" {
		t.Fatalf("range: %d %v %q", rec.Code, rec.Header(), rec.Body)
	}
	if tag := rec.Header().Get("ETag"); tag == "" || r.request(readerUser, "GET", "/api/items/i1/file/audio-1", "", "", "If-None-Match", tag).Code != http.StatusNotModified {
		t.Fatalf("a matching If-None-Match must answer 304, ETag %q", tag)
	}
	if rec := r.request(readerUser, "GET", "/api/items/i1/file/nope", "", ""); rec.Code != 404 {
		t.Fatalf("unknown inode: %d", rec.Code)
	}
	if rec := r.request(otherLibUser, "GET", "/api/items/i1/file/audio-1", "", ""); rec.Code != 403 {
		t.Fatalf("other library: %d", rec.Code)
	}
	// A file outside the library folders is never served.
	outside := filepath.Join(t.TempDir(), "secret.mp3")
	mustWrite(t, outside, "secret")
	r.exec(`UPDATE libraryItems SET libraryFiles=? WHERE id='i1'`, "["+libraryFileJSON("escape", outside)+"]")
	if rec := r.request(rootUser, "GET", "/api/items/i1/file/escape", "", ""); rec.Code != 404 {
		t.Fatalf("outside file: %d %q", rec.Code, rec.Body)
	}
	_ = book
}

func TestDownloadFileNeedsDownloadAfterFindingFile(t *testing.T) {
	r := newRig(t)
	r.mount()
	if rec := r.request(noRightsUser, "GET", "/api/items/i1/file/nope/download", "", ""); rec.Code != 404 {
		t.Fatalf("unknown file before permission: %d", rec.Code)
	}
	if rec := r.request(noRightsUser, "GET", "/api/items/i1/file/audio-1/download", "", ""); rec.Code != 403 {
		t.Fatalf("no download permission: %d", rec.Code)
	}
	rec := r.request(uploaderUser, "GET", "/api/items/i1/file/audio-1/download", "", "")
	if rec.Code != 200 || rec.Body.String() != "0123456789" || rec.Header().Get("Content-Disposition") != `attachment; filename=01.mp3` {
		t.Fatalf("download: %d %v %q", rec.Code, rec.Header(), rec.Body)
	}
}

func TestDownloadItemStreamsAZipOfTheFolder(t *testing.T) {
	r := newRig(t)
	book := r.mount()
	mustWrite(t, filepath.Join(book, "notes", "a.txt"), "hello")
	rec := r.request(uploaderUser, "GET", "/api/items/i1/download", "", "")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/zip" || rec.Header().Get("Content-Disposition") != `attachment; filename="The Book.zip"` {
		t.Fatalf("zip: %d %v", rec.Code, rec.Header())
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
		if f.Method != zip.Store {
			t.Errorf("%s is compressed", f.Name)
		}
	}
	if got := strings.Join(names, ","); got != "01.mp3,notes/a.txt" {
		t.Fatalf("entries %s", got)
	}
	if rec := r.request(noRightsUser, "GET", "/api/items/i1/download", "", ""); rec.Code != 403 {
		t.Fatalf("no download permission: %d", rec.Code)
	}
	if rec := r.request(otherLibUser, "GET", "/api/items/i1/download", "", ""); rec.Code != 403 {
		t.Fatalf("other library: %d", rec.Code)
	}
	if err := os.RemoveAll(book); err != nil {
		t.Fatal(err)
	}
	if rec := r.request(uploaderUser, "GET", "/api/items/i1/download", "", ""); rec.Code != 404 {
		t.Fatalf("missing folder: %d", rec.Code)
	}
}

func TestCoverRawIsPublicAndCached(t *testing.T) {
	r := newRig(t)
	dir := t.TempDir()
	cover := filepath.Join(dir, "cover.png")
	mustWrite(t, cover, "raw-cover-bytes")
	r.exec(`UPDATE libraryFolders SET path=? WHERE id='f1'`, dir)
	r.exec(`UPDATE books SET coverPath=? WHERE id='b1'`, cover)
	rec := r.do(nil, "GET", "/api/items/i1/cover?raw=1&ts=123", "")
	if rec.Code != 200 || rec.Body.String() != "raw-cover-bytes" || rec.Header().Get("Cache-Control") != "private, max-age=86400" || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("raw cover: %d %v %q", rec.Code, rec.Header(), rec.Body)
	}
	if rec := r.do(nil, "GET", "/api/items/i1/cover?raw=1", ""); rec.Header().Get("Cache-Control") != "public, max-age=0" {
		t.Fatalf("Cache-Control %q", rec.Header().Get("Cache-Control"))
	}
	if rec := r.do(nil, "GET", "/api/items/i1/cover?format=gif", ""); rec.Code != 400 {
		t.Fatalf("unsupported format: %d", rec.Code)
	}
	if rec := r.do(nil, "GET", "/api/items/i2/cover?raw=1", ""); rec.Code != 404 {
		t.Fatalf("item without cover: %d", rec.Code)
	}
	r.exec(`UPDATE books SET coverPath='/etc/hosts' WHERE id='b1'`)
	if rec := r.do(nil, "GET", "/api/items/i1/cover?raw=1", ""); rec.Code != 404 {
		t.Fatalf("cover outside library and metadata: %d", rec.Code)
	}
	if rec := r.do(nil, "GET", "/api/items/i1/cover", ""); rec.Code != 404 {
		t.Fatalf("resized cover outside library and metadata: %d", rec.Code)
	}
}

func coverForm(t *testing.T, filename, content string) (string, string) {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("cover", filename)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte(content))
	_ = form.Close()
	return form.FormDataContentType(), body.String()
}

// Uploading a cover replaces the item's earlier cover.* images but touches
// nothing else in the folder (CoverManager.removeOldCovers removes only an
// explicit list of image extensions).
func TestUploadCoverRemovesOnlyOlderCoverImages(t *testing.T) {
	r := newRig(t)
	r.mount()
	dir := filepath.Join(r.metaDir, "i1")
	for _, name := range []string{"cover.svg", "cover.foo", "cover.png", "cover.JIFF", "other.jpg", "COVER.webp", "cover.jpg"} {
		mustWrite(t, filepath.Join(dir, name), name)
	}
	mustWrite(t, filepath.Join(r.cacheDir, "i1_400.jpeg"), "cached")
	ctype, body := coverForm(t, "new.jpg", "\xff\xd8\xffnew-cover")
	rec := r.request(uploaderUser, "POST", "/api/items/i1/cover", ctype, body)
	want := filepath.Join(dir, "cover.jpg")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"cover":`+fmt.Sprintf("%q", want)) {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	if got, err := os.ReadFile(want); err != nil || string(got) != "\xff\xd8\xffnew-cover" {
		t.Errorf("cover.jpg = %q, %v", got, err)
	}
	for _, name := range []string{"cover.svg", "cover.foo", "other.jpg"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("the upload removed unrelated file %q: %v", name, err)
		}
	}
	for _, name := range []string{"cover.png", "cover.JIFF", "COVER.webp"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("the old image %q survived, stat error = %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(r.cacheDir, "i1_400.jpeg")); !os.IsNotExist(err) {
		t.Errorf("the cached resize survived: %v", err)
	}
	if got := r.values(`SELECT coverPath FROM books WHERE id='b1'`); got != want {
		t.Errorf("coverPath %q", got)
	}
	if got := r.takeEventNames(); got != "item_updated" {
		t.Errorf("events %q", got)
	}
}

func TestUploadCoverChecksPermissionsAndInput(t *testing.T) {
	r := newRig(t)
	r.mount()
	jpg, jpgBody := coverForm(t, "new.jpg", "\xff\xd8\xff")
	svg, svgBody := coverForm(t, "new.svg", "<svg/>")
	for name, c := range map[string]struct {
		user         *auth.Principal
		target, kind string
		body         string
		status       int
		message      string
	}{
		"no upload permission": {readerUser, "/api/items/i1/cover", jpg, jpgBody, 403, ""},
		"unknown item":         {uploaderUser, "/api/items/zz/cover", jpg, jpgBody, 404, ""},
		"other library":        {otherLibUser, "/api/items/i1/cover", jpg, jpgBody, 403, ""},
		"unsupported type":     {uploaderUser, "/api/items/i1/cover", svg, svgBody, 400, "Invalid image type .svg (Supported: png,jpg,jpeg,webp)"},
		"no file or url":       {uploaderUser, "/api/items/i1/cover", "application/json", `{}`, 400, "Invalid request no file or url"},
		"malformed body":       {uploaderUser, "/api/items/i1/cover", "application/json", `{`, 400, "Invalid request no file or url"},
		"private url":          {uploaderUser, "/api/items/i1/cover", "application/json", `{"url":"http://127.0.0.1:1/c.jpg"}`, 400, "Failed to download image from url"},
		"not a url":            {uploaderUser, "/api/items/i1/cover", "application/json", `{"url":"ftp://x/c.jpg"}`, 400, "Failed to download image from url"},
	} {
		rec := r.request(c.user, "POST", c.target, c.kind, c.body)
		if rec.Code != c.status || (c.message != "" && rec.Body.String() != c.message) {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Body)
		}
	}
}

func TestChooseCoverCopiesALibraryImage(t *testing.T) {
	r := newRig(t)
	book := r.mount()
	jpg, txt := filepath.Join(book, "front.jpg"), filepath.Join(book, "readme.txt")
	mustWrite(t, jpg, "\xff\xd8\xff\xe0 image")
	mustWrite(t, txt, "plain text")
	r.exec(`UPDATE libraryItems SET libraryFiles=? WHERE id='i1'`, "["+libraryFileJSON("img", jpg)+","+libraryFileJSON("txt", txt)+"]")
	patch := func(u *auth.Principal, cover string) *httptest.ResponseRecorder {
		return r.request(u, "PATCH", "/api/items/i1/cover", "application/json", fmt.Sprintf(`{"cover":%q}`, cover))
	}
	for name, c := range map[string]struct {
		user   *auth.Principal
		cover  string
		status int
		text   string
	}{
		"read only":     {readerUser, jpg, 403, ""},
		"not a path":    {rootUser, "", 400, "Invalid request no cover path"},
		"not our file":  {rootUser, "/etc/hosts", 500, "Invalid cover path"},
		"a url":         {rootUser, "https://example.test/c.jpg", 500, "Invalid cover path"},
		"not an image":  {rootUser, txt, 500, "Invalid image"},
		"missing":       {rootUser, filepath.Join(book, "gone.jpg"), 500, "Invalid cover path"},
		"other library": {podUser, jpg, 403, ""},
	} {
		if rec := patch(c.user, c.cover); rec.Code != c.status || (c.text != "" && rec.Body.String() != c.text) {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Body)
		}
	}
	rec := patch(rootUser, jpg)
	stored := filepath.Join(r.metaDir, "i1", "cover.jpg")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), stored) {
		t.Fatalf("choose: %d %s", rec.Code, rec.Body)
	}
	if got := r.values(`SELECT coverPath FROM books WHERE id='b1'`); got != stored {
		t.Errorf("coverPath %q", got)
	}
	r.takeEvents()
	if rec := patch(rootUser, stored); rec.Code != 500 { // not one of the item's library files
		t.Errorf("a stored copy is not a library file: %d", rec.Code)
	}
	// Removing the cover keeps the file and announces once.
	if rec := r.request(rootUser, "DELETE", "/api/items/i1/cover", "", ""); rec.Code != 200 {
		t.Fatalf("remove: %d", rec.Code)
	}
	if rec := r.request(rootUser, "DELETE", "/api/items/i1/cover", "", ""); rec.Code != 200 {
		t.Fatalf("remove again: %d", rec.Code)
	}
	if _, err := os.Stat(stored); err != nil {
		t.Errorf("remove deleted the file: %v", err)
	}
	if got, names := r.values(`SELECT COALESCE(coverPath,'') FROM books WHERE id='b1'`), r.takeEventNames(); got != "" || names != "item_updated" {
		t.Errorf("coverPath %q events %q", got, names)
	}
	if rec := r.request(readerUser, "DELETE", "/api/items/i1/cover", "", ""); rec.Code != 403 {
		t.Errorf("read only remove: %d", rec.Code)
	}
}

func TestChapters(t *testing.T) {
	r := newRig(t)
	r.mount()
	post := func(u *auth.Principal, id, body string) *httptest.ResponseRecorder {
		return r.request(u, "POST", "/api/items/"+id+"/chapters", "application/json", body)
	}
	body := `{"chapters":[{"title":"Opening","start":0,"end":12.5}]}`
	if rec := post(rootUser, "i1", body); rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"success":true,"updated":true}` {
		t.Fatalf("chapters: %d %s", rec.Code, rec.Body)
	}
	if got := r.values(`SELECT chapters FROM books WHERE id='b1'`); got != `[{"id":0,"start":0,"end":12.5,"title":"Opening"}]` {
		t.Fatalf("stored chapters %s", got)
	}
	if got := r.takeEventNames(); got != "item_updated" || len(r.touched) != 1 {
		t.Errorf("events %q, metadata writes %v", got, r.touched)
	}
	if rec := post(rootUser, "i1", body); !strings.Contains(rec.Body.String(), `"updated":false`) {
		t.Errorf("same chapters: %s", rec.Body)
	}
	for name, c := range map[string]struct {
		user   *auth.Principal
		id     string
		body   string
		status int
	}{
		"read only":     {readerUser, "i1", body, 403},
		"unknown item":  {rootUser, "zz", body, 404},
		"podcast":       {rootUser, "ip", body, 500},
		"no audio":      {rootUser, "i2", body, 500},
		"null":          {rootUser, "i1", `{"chapters":null}`, 400},
		"absent":        {rootUser, "i1", `{}`, 400},
		"not a list":    {rootUser, "i1", `{"chapters":{}}`, 400},
		"untitled":      {rootUser, "i1", `{"chapters":[{"title":"","start":0,"end":1}]}`, 400},
		"malformed":     {rootUser, "i1", `{`, 400},
		"empty list ok": {rootUser, "i1", `{"chapters":[]}`, 200},
	} {
		if rec := post(c.user, c.id, c.body); rec.Code != c.status {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Body)
		}
	}
	if got := r.values(`SELECT chapters FROM books WHERE id='b1'`); got != `[]` {
		t.Errorf("an empty list clears the chapters, stored %s", got)
	}
}

func TestTracksReplaceAndOrderTheAudioFiles(t *testing.T) {
	r := newRig(t)
	r.mount()
	patch := func(u *auth.Principal, id, body string) *httptest.ResponseRecorder {
		return r.request(u, "PATCH", "/api/items/"+id+"/tracks", "application/json", body)
	}
	for name, c := range map[string]struct {
		user   *auth.Principal
		id     string
		body   string
		status int
	}{
		"read only":   {readerUser, "i1", `{"orderedFileData":[{"ino":"audio-1"}]}`, 403},
		"podcast":     {rootUser, "ip", `{"orderedFileData":[{"ino":"audio-1"}]}`, 400},
		"empty":       {rootUser, "i1", `{"orderedFileData":[]}`, 400},
		"unknown ino": {rootUser, "i1", `{"orderedFileData":[{"ino":"nope"}]}`, 400},
		"malformed":   {rootUser, "i1", `[`, 400},
	} {
		if rec := patch(c.user, c.id, c.body); rec.Code != c.status {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Body)
		}
	}
	rec := patch(rootUser, "i1", `{"orderedFileData":[{"ino":"audio-1","exclude":true}]}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"libraryFiles"`) {
		t.Fatalf("tracks: %d %s", rec.Code, rec.Body)
	}
	// HTTP response is non-expanded (toOldJSON); item_updated socket event is expanded.
	resp := decode[map[string]any](t, rec)
	if _, hasNumFiles := resp["numFiles"]; hasNumFiles {
		t.Errorf("tracks HTTP response must not be expanded: %s", rec.Body)
	}
	if media, ok := resp["media"].(map[string]any); ok {
		if _, hasTracks := media["tracks"]; hasTracks {
			t.Errorf("tracks HTTP media must not carry expanded tracks: %s", rec.Body)
		}
	}
	if got := r.values(`SELECT json_extract(audioFiles,'$[0].exclude')||'/'||json_extract(audioFiles,'$[0].index')||'/'||json_extract(audioFiles,'$[0].manuallyVerified') FROM books WHERE id='b1'`); got != "1/-1/1" {
		t.Errorf("stored track %s", got)
	}
	events := r.takeEvents()
	if len(events) != 1 || events[0].name != "item_updated" || len(r.touched) != 0 {
		t.Errorf("events %+v, metadata writes %v", events, r.touched)
	}
	if exp, ok := events[0].payload.(Expanded); !ok || exp.NumFiles != 1 {
		t.Errorf("item_updated payload must be expanded: %T %+v", events[0].payload, events[0].payload)
	}
}

func TestEbookStatusTogglesThePrimaryEbook(t *testing.T) {
	r := newRig(t)
	book := r.mount()
	epub := strings.Replace(libraryFileJSON("ebook-1", filepath.Join(book, "story.EPUB")), `"fileType":"audio","isSupplementary":null`, `"fileType":"ebook","isSupplementary":true`, 1)
	mustWrite(t, filepath.Join(book, "story.EPUB"), "epub")
	r.exec(`UPDATE libraryItems SET libraryFiles=json_insert(libraryFiles,'$[#]',json(?)) WHERE id='i1'`, epub)
	patch := func(u *auth.Principal, target string) *httptest.ResponseRecorder {
		return r.request(u, "PATCH", target, "", "")
	}
	if rec := patch(rootUser, "/api/items/i1/ebook/ebook-1/status"); rec.Code != 200 {
		t.Fatalf("status: %d %s", rec.Code, rec.Body)
	}
	if got := r.values(`SELECT json_extract(ebookFile,'$.ino')||'/'||json_extract(ebookFile,'$.ebookFormat')||'/'||COALESCE(json_extract(ebookFile,'$.isSupplementary'),'none') FROM books WHERE id='b1'`); got != "ebook-1/epub/none" {
		t.Errorf("ebookFile %s", got)
	}
	if got := r.values(`SELECT json_extract(j.value,'$.isSupplementary') FROM libraryItems, json_each(libraryFiles) j WHERE libraryItems.id='i1' AND json_extract(j.value,'$.ino')='ebook-1'`); got != "0" {
		t.Errorf("the primary ebook is not supplementary: %s", got)
	}
	if got := r.takeEventNames(); got != "item_updated" {
		t.Errorf("events %q", got)
	}
	if rec := patch(rootUser, "/api/items/i1/ebook/ebook-1/status"); rec.Code != 200 { // toggles back
		t.Fatalf("toggle: %d", rec.Code)
	}
	if got := r.values(`SELECT COALESCE(ebookFile,'none') FROM books WHERE id='b1'`); got != "none" {
		t.Errorf("ebookFile after demotion %s", got)
	}
	for name, c := range map[string]struct {
		user   *auth.Principal
		target string
		status int
	}{
		"read only":     {readerUser, "/api/items/i1/ebook/ebook-1/status", 403},
		"not an ebook":  {rootUser, "/api/items/i1/ebook/audio-1/status", 400},
		"unknown inode": {rootUser, "/api/items/i1/ebook/nope/status", 400},
		"podcast":       {rootUser, "/api/items/ip/ebook/ebook-1/status", 400},
		"unknown item":  {rootUser, "/api/items/zz/ebook/ebook-1/status", 404},
	} {
		if rec := patch(c.user, c.target); rec.Code != c.status {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Body)
		}
	}
	// The ebook routes serve the files.
	if rec := r.request(readerUser, "GET", "/api/items/i1/ebook/ebook-1", "", ""); rec.Code != 200 || rec.Body.String() != "epub" {
		t.Errorf("ebook by id: %d %q", rec.Code, rec.Body)
	}
	if rec := r.request(readerUser, "GET", "/api/items/i1/ebook/audio-1", "", ""); rec.Code != 400 {
		t.Errorf("an audio inode is not an ebook: %d", rec.Code)
	}
	if rec := r.request(readerUser, "GET", "/api/items/i1/ebook", "", ""); rec.Code != 404 {
		t.Errorf("no primary ebook: %d", rec.Code)
	}
}

func TestMetadataObjectIsAdminOnlyAndBuildsAudioTags(t *testing.T) {
	r := newRig(t)
	rec := r.request(adminUser, "GET", "/api/items/i1/metadata-object", "", "")
	if rec.Code != 200 {
		t.Fatalf("metadata object: %d %s", rec.Code, rec.Body)
	}
	got := decode[map[string]string](t, rec)
	want := map[string]string{"title": "The Book", "artist": "Ada Author", "album_artist": "Ada Author", "album": "The Book", "date": "2024", "genre": "fiction",
		"composer": "Reader", "comment": "<p>A story</p>", "description": "<p>A story</p>", "grouping": "First Series #1", "TRACKTOTAL": "1"}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %q, want %q", key, got[key], value)
		}
	}
	if _, ok := got["publisher"]; ok || len(got) != len(want) {
		t.Errorf("empty tags must be left out: %v", got)
	}
	for name, c := range map[string]struct {
		user   *auth.Principal
		id     string
		status int
	}{"reader": {readerUser, "i1", 403}, "unknown": {adminUser, "zz", 404}, "no audio": {adminUser, "i2", 400}, "podcast": {adminUser, "ip", 400}} {
		if rec := r.request(c.user, "GET", "/api/items/"+c.id+"/metadata-object", "", ""); rec.Code != c.status {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	book := r.mount()
	coverPath := filepath.Join(book, "cover.jpg")
	mustWrite(t, coverPath, "img")
	coverFile := strings.Replace(libraryFileJSON("cover-1", coverPath), `"fileType":"audio"`, `"fileType":"image"`, 1)
	r.exec(`UPDATE libraryItems SET libraryFiles=json_insert(libraryFiles,'$[#]',json(?)) WHERE id='i1'`, coverFile)
	for name, c := range map[string]struct {
		user   *auth.Principal
		id     string
		ino    string
		status int
	}{
		"unknown item as listener": {readerUser, "zz", "1", 404},
		"unknown file as listener": {readerUser, "i1", "nope", 404},
		"other library":            {otherLibUser, "i1", "audio-1", 403},
		"existing file listener":   {readerUser, "i1", "audio-1", 403},
		"non-audio file as admin":  {adminUser, "i1", "cover-1", 404},
	} {
		if rec := r.request(c.user, "GET", "/api/items/"+c.id+"/ffprobe/"+c.ino, "", ""); rec.Code != c.status {
			t.Errorf("ffprobe %s: %d, want %d", name, rec.Code, c.status)
		}
	}
}

func TestDeleteFileRemovesItFromTheItemAndMarksAnEmptyBookMissing(t *testing.T) {
	r := newRig(t)
	book := r.mount()
	audio := filepath.Join(book, "01.mp3")
	del := func(u *auth.Principal, id, ino string) *httptest.ResponseRecorder {
		return r.request(u, "DELETE", "/api/items/"+id+"/file/"+ino, "", "")
	}
	for name, c := range map[string]struct {
		user    *auth.Principal
		id, ino string
		status  int
	}{"read only": {readerUser, "i1", "audio-1", 403}, "unknown item": {rootUser, "zz", "audio-1", 404}, "unknown file": {rootUser, "i1", "nope", 404}, "other library": {otherLibUser, "i1", "audio-1", 403}} {
		if rec := del(c.user, c.id, c.ino); rec.Code != c.status {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	if _, err := os.Stat(audio); err != nil {
		t.Fatalf("a refused delete removed the file: %v", err)
	}
	if rec := del(rootUser, "i1", "audio-1"); rec.Code != 200 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(audio); !os.IsNotExist(err) {
		t.Errorf("file still exists: %v", err)
	}
	if got := r.values(`SELECT isMissing||'/'||libraryFiles||'/'||(SELECT audioFiles FROM books WHERE id='b1') FROM libraryItems WHERE id='i1'`); got != "1/[]/[]" {
		t.Errorf("rows %s", got)
	}
	if got := r.takeEventNames(); got != "item_updated" {
		t.Errorf("events %q", got)
	}
}

func TestDeleteFileOfAnEpisodeRemovesTheEpisode(t *testing.T) {
	r := newRig(t)
	dir := t.TempDir()
	audio := filepath.Join(dir, "episode.mp3")
	mustWrite(t, audio, "episode")
	r.exec(`INSERT INTO libraryFolders(id,path,libraryId,createdAt,updatedAt) VALUES('fp',?,'lp',?,?)`, dir, ts, ts)
	r.exec(`UPDATE libraryItems SET libraryFiles=? WHERE id='ip'`, "["+libraryFileJSON("ep-audio", audio)+"]")
	r.exec(`UPDATE podcastEpisodes SET audioFile=replace(audioFile,'/nonexistent/podcasts/episode.mp3',?) WHERE id='e1'`, audio)
	if rec := r.request(podUser, "DELETE", "/api/items/ip/file/ep-audio", "", ""); rec.Code != 200 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if got := r.values(`SELECT count(*) FROM podcastEpisodes WHERE podcastId='p1'`); got != "0" {
		t.Errorf("episodes left: %s", got)
	}
	if _, err := os.Stat(audio); !os.IsNotExist(err) {
		t.Errorf("file still exists: %v", err)
	}
}

func TestContentPermissionsAndSingleFileDownloadBoundary(t *testing.T) {
	r := newRig(t)
	dir := t.TempDir()
	single := filepath.Join(dir, "single.mp3")
	mustWrite(t, single, "audio-bytes")
	r.exec(`UPDATE libraryFolders SET path=? WHERE id='f1'`, dir)
	r.exec(`UPDATE libraryItems SET isFile=1, path=?, relPath='single.mp3', libraryFiles=? WHERE id='i1'`,
		single, "["+libraryFileJSON("audio-1", single)+"]")

	// Single-file download succeeds when inside the library folder.
	if rec := r.request(uploaderUser, "GET", "/api/items/i1/download", "", ""); rec.Code != 200 || rec.Body.String() != "audio-bytes" {
		t.Fatalf("single file download inside library: %d %q", rec.Code, rec.Body)
	}

	// Explicit and tag restrictions are enforced on readable, writable, downloadItem, and delete.
	r.exec(`UPDATE books SET explicit=1, tags='["mature"]' WHERE id='b1'`)
	noExplicit := user("u4", "user", `{"accessAllLibraries":true,"accessAllTags":true,"accessExplicitContent":false,"download":true,"update":true,"delete":true}`)
	wrongTag := user("u5", "user", `{"accessAllLibraries":true,"accessAllTags":false,"itemTagsSelected":["other"],"accessExplicitContent":true,"download":true,"update":true,"delete":true}`)
	allowed := user("u6", "user", `{"accessAllLibraries":true,"accessAllTags":false,"itemTagsSelected":["mature"],"accessExplicitContent":true,"download":true,"update":true,"delete":true}`)

	for _, u := range []*auth.Principal{noExplicit, wrongTag} {
		for _, req := range []struct{ method, path, body string }{
			{"GET", "/api/items/i1/file/audio-1", ""},
			{"GET", "/api/items/i1/download", ""},
			{"PATCH", "/api/items/i1/media", `{"metadata":{"title":"Blocked"}}`},
			{"DELETE", "/api/items/i1", ""},
		} {
			if rec := r.request(u, req.method, req.path, "application/json", req.body); rec.Code != 403 {
				t.Errorf("%s %s as %s: %d, want 403", req.method, req.path, u.ID, rec.Code)
			}
		}
	}
	if rec := r.request(allowed, "GET", "/api/items/i1/download", "", ""); rec.Code != 200 {
		t.Fatalf("allowed download: %d", rec.Code)
	}

	// Single-file download outside library folder must fail with 404.
	outside := filepath.Join(t.TempDir(), "secret.mp3")
	mustWrite(t, outside, "secret")
	r.exec(`UPDATE libraryItems SET path=?, relPath='secret.mp3' WHERE id='i1'`, outside)
	if rec := r.request(allowed, "GET", "/api/items/i1/download", "", ""); rec.Code != 404 {
		t.Fatalf("single file download outside library: %d %q", rec.Code, rec.Body)
	}

	// Directory download outside library folder must fail with 404.
	outsideDir := t.TempDir()
	mustWrite(t, filepath.Join(outsideDir, "secret.txt"), "secret")
	r.exec(`UPDATE libraryItems SET isFile=0, path=?, relPath='outside' WHERE id='i1'`, outsideDir)
	if rec := r.request(allowed, "GET", "/api/items/i1/download", "", ""); rec.Code != 404 {
		t.Fatalf("directory download outside library: %d %q", rec.Code, rec.Body)
	}

	// Directory download inside library folder must skip symlinks.
	inLibDir := filepath.Join(dir, "book-dir")
	mustWrite(t, filepath.Join(inLibDir, "track.mp3"), "audio")
	if err := os.Symlink(outside, filepath.Join(inLibDir, "leak.mp3")); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE libraryItems SET isFile=0, path=?, relPath='book-dir' WHERE id='i1'`, inLibDir)
	rec := r.request(allowed, "GET", "/api/items/i1/download", "", "")
	if rec.Code != 200 {
		t.Fatalf("directory download inside library: %d", rec.Code)
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatalf("zip decode: %v", err)
	}
	if len(zr.File) != 1 || zr.File[0].Name != "track.mp3" {
		t.Fatalf("zip entries = %v, want only [track.mp3]", zr.File)
	}
}

func TestCoverWriteAtomicityAndBoundaryFixes(t *testing.T) {
	t.Run("uploadCover rejects unsupported mediaType before disk work", func(t *testing.T) {
		r := newRig(t)
		r.exec(`INSERT INTO libraryItems(id,ino,path,relPath,mediaId,mediaType,isFile,isMissing,isInvalid,size,libraryFiles,extraData,title,titleIgnorePrefix,libraryId,createdAt,updatedAt) VALUES('ibad','9','/nonexistent/bad','bad','m1','other',0,0,0,1,'[]','{}','Bad','Bad','l1',?,?)`, ts, ts)
		ctype, body := coverForm(t, "new.jpg", "\xff\xd8\xffnew-cover")
		rec := r.request(uploaderUser, "POST", "/api/items/ibad/cover", ctype, body)
		if rec.Code != 400 {
			t.Fatalf("status = %d %s, want 400", rec.Code, rec.Body)
		}
		if _, err := os.Stat(filepath.Join(r.metaDir, "ibad")); !os.IsNotExist(err) {
			t.Fatalf("created cover dir for unsupported mediaType: %v", err)
		}
	})

	t.Run("uploadCover commits DB before removing old cover or purging cache", func(t *testing.T) {
		r := newRig(t)
		r.mount()
		dir := filepath.Join(r.metaDir, "i1")
		oldCover := filepath.Join(dir, "cover.png")
		cached := filepath.Join(r.cacheDir, "i1_400.jpeg")
		mustWrite(t, oldCover, "old-png")
		mustWrite(t, cached, "cached")
		r.exec(`CREATE TRIGGER fail_book_cover BEFORE UPDATE OF coverPath ON books BEGIN SELECT RAISE(ABORT,'cover fail'); END`)

		ctype, body := coverForm(t, "new.jpg", "\xff\xd8\xffnew-cover")
		rec := r.request(uploaderUser, "POST", "/api/items/i1/cover", ctype, body)
		if rec.Code != 500 {
			t.Fatalf("status = %d %s, want 500", rec.Code, rec.Body)
		}
		if _, err := os.Stat(oldCover); err != nil {
			t.Errorf("old cover deleted despite DB failure: %v", err)
		}
		if _, err := os.Stat(cached); err != nil {
			t.Errorf("cover cache purged despite DB failure: %v", err)
		}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".tmp") {
				t.Errorf("leftover temp file %s", e.Name())
			}
		}
	})

	t.Run("chooseCover enforces path boundary on prefix sibling dir", func(t *testing.T) {
		r := newRig(t)
		root := t.TempDir()
		bookDir := filepath.Join(root, "book")
		siblingDir := filepath.Join(root, "book-extra")
		siblingCover := filepath.Join(siblingDir, "front.jpg")
		mustWrite(t, filepath.Join(bookDir, "01.mp3"), "audio")
		mustWrite(t, siblingCover, "\xff\xd8\xff\xe0sibling")
		r.exec(`UPDATE libraryFolders SET path=? WHERE id='f1'`, root)
		r.exec(`UPDATE libraryItems SET path=?, libraryFiles=? WHERE id='i1'`, bookDir, "["+libraryFileJSON("img", siblingCover)+"]")
		if _, err := r.h.settings.UpdateServer(t.Context(), func(s *settings.Server) error { s.StoreCoverWithItem = true; return nil }); err != nil {
			t.Fatal(err)
		}
		rec := r.request(rootUser, "PATCH", "/api/items/i1/cover", "application/json", fmt.Sprintf(`{"cover":%q}`, siblingCover))
		want := filepath.Join(bookDir, "cover.jpg")
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), fmt.Sprintf(`"cover":%q`, want)) {
			t.Fatalf("chooseCover sibling: %d %s (want copy at %s)", rec.Code, rec.Body, want)
		}
		if got := r.values(`SELECT coverPath FROM books WHERE id='b1'`); got != want {
			t.Fatalf("coverPath = %q, want %q", got, want)
		}
	})
}

func TestDeleteFileClearsCoverAndInvalidatesFilters(t *testing.T) {
	r := newRig(t)
	bookDir := r.mount()
	bookCover := filepath.Join(bookDir, "cover.jpg")
	mustWrite(t, bookCover, "\xff\xd8\xff\xe0cover")
	mustWrite(t, filepath.Join(r.cacheDir, "i1_400.jpeg"), "cached")
	r.exec(`UPDATE books SET coverPath=? WHERE id='b1'`, bookCover)
	r.exec(`UPDATE libraryItems SET libraryFiles=? WHERE id='i1'`, "["+libraryFileJSON("audio-1", filepath.Join(bookDir, "01.mp3"))+","+libraryFileJSON("cov-1", bookCover)+"]")

	if _, err := r.filters.Get(t.Context(), r.d, "l1", "book"); err != nil {
		t.Fatal(err)
	}
	if rec := r.request(rootUser, "DELETE", "/api/items/i1/file/cov-1", "", ""); rec.Code != 200 {
		t.Fatalf("delete book cover file: %d %s", rec.Code, rec.Body)
	}
	if got := r.values(`SELECT COALESCE(coverPath,'') FROM books WHERE id='b1'`); got != "" {
		t.Errorf("book coverPath = %q, want empty", got)
	}
	if _, err := os.Stat(filepath.Join(r.cacheDir, "i1_400.jpeg")); !os.IsNotExist(err) {
		t.Errorf("book cover cache survived: %v", err)
	}
	// Deleting the remaining audio file makes the book missing; filter cache must be invalidated.
	if rec := r.request(rootUser, "DELETE", "/api/items/i1/file/audio-1", "", ""); rec.Code != 200 {
		t.Fatalf("delete audio file: %d %s", rec.Code, rec.Body)
	}
	fd, err := r.filters.Get(t.Context(), r.d, "l1", "book")
	if err != nil {
		t.Fatal(err)
	}
	if fd.NumIssues != 1 {
		t.Errorf("NumIssues after deleteFile = %d, want 1", fd.NumIssues)
	}

	// Podcast cover file removal clears podcasts.coverPath and purges cache without failing as missing episode.
	podDir := t.TempDir()
	podCover := filepath.Join(podDir, "cover.jpg")
	mustWrite(t, podCover, "\xff\xd8\xff\xe0pod")
	mustWrite(t, filepath.Join(r.cacheDir, "ip_400.jpeg"), "cached")
	r.exec(`INSERT INTO libraryFolders(id,path,libraryId,createdAt,updatedAt) VALUES('fp',?,'lp',?,?)`, podDir, ts, ts)
	r.exec(`UPDATE podcasts SET coverPath=? WHERE id='p1'`, podCover)
	r.exec(`UPDATE libraryItems SET libraryFiles=? WHERE id='ip'`, "["+libraryFileJSON("pod-cov", podCover)+"]")
	if rec := r.request(podUser, "DELETE", "/api/items/ip/file/pod-cov", "", ""); rec.Code != 200 {
		t.Fatalf("delete podcast cover file: %d %s", rec.Code, rec.Body)
	}
	if got := r.values(`SELECT COALESCE(coverPath,'') FROM podcasts WHERE id='p1'`); got != "" {
		t.Errorf("podcast coverPath = %q, want empty", got)
	}
	if _, err := os.Stat(filepath.Join(r.cacheDir, "ip_400.jpeg")); !os.IsNotExist(err) {
		t.Errorf("podcast cover cache survived: %v", err)
	}
}

func TestUpdateEbookStatusInvalidatesFilters(t *testing.T) {
	r := newRig(t)
	r.mount()
	epub := filepath.Join(r.metaDir, "book.epub")
	r.exec(`UPDATE books SET audioFiles='[]', ebookFile=NULL WHERE id='b1'`)
	r.exec(`UPDATE libraryItems SET isMissing=1, libraryFiles=? WHERE id='i1'`, fmt.Sprintf(`[{"ino":"eb1","isSupplementary":true,"metadata":{"filename":"book.epub","ext":".epub","path":%q,"relPath":"book.epub","size":1}}]`, epub))
	fdBefore, err := r.filters.Get(t.Context(), r.d, "l1", "book")
	if err != nil {
		t.Fatal(err)
	}
	if fdBefore.NumIssues != 1 {
		t.Fatalf("NumIssues before = %d, want 1", fdBefore.NumIssues)
	}
	if rec := r.request(rootUser, "PATCH", "/api/items/i1/ebook/eb1/status", "", ""); rec.Code != 200 {
		t.Fatalf("updateEbookStatus: %d %s", rec.Code, rec.Body)
	}
	fdAfter, err := r.filters.Get(t.Context(), r.d, "l1", "book")
	if err != nil {
		t.Fatal(err)
	}
	if fdAfter.NumIssues != 0 {
		t.Fatalf("NumIssues after = %d, want 0 (cache must be invalidated)", fdAfter.NumIssues)
	}
}

func TestDeleteFileRecalculatesSizeDurationNumEpisodesAndAllowsNonEpisodePodcastFiles(t *testing.T) {
	t.Run("book audio file deletion recalculates books.duration and libraryItems.size", func(t *testing.T) {
		r := newRig(t)
		dir := t.TempDir()
		bookDir := filepath.Join(dir, "TwoTracks")
		a1 := filepath.Join(bookDir, "01.mp3")
		a2 := filepath.Join(bookDir, "02.mp3")
		mustWrite(t, a1, "0123456789")       // size 10
		mustWrite(t, a2, "0123456789012345") // size 16
		r.exec(`UPDATE libraryFolders SET path=? WHERE id='f1'`, dir)
		lf1 := fmt.Sprintf(`{"ino":"a1","metadata":{"filename":"01.mp3","ext":".mp3","path":%q,"relPath":"01.mp3","size":10},"addedAt":1,"updatedAt":2,"fileType":"audio","isSupplementary":null}`, a1)
		lf2 := fmt.Sprintf(`{"ino":"a2","metadata":{"filename":"02.mp3","ext":".mp3","path":%q,"relPath":"02.mp3","size":16},"addedAt":1,"updatedAt":2,"fileType":"audio","isSupplementary":null}`, a2)
		af1 := fmt.Sprintf(`{"ino":"a1","index":1,"duration":12.5,"metadata":{"filename":"01.mp3","ext":".mp3","path":%q,"relPath":"01.mp3","size":10}}`, a1)
		af2 := fmt.Sprintf(`{"ino":"a2","index":2,"duration":7.25,"metadata":{"filename":"02.mp3","ext":".mp3","path":%q,"relPath":"02.mp3","size":16}}`, a2)
		r.exec(`UPDATE libraryItems SET path=?, size=26, libraryFiles=? WHERE id='i1'`, bookDir, "["+lf1+","+lf2+"]")
		r.exec(`UPDATE books SET duration=19.75, audioFiles=? WHERE id='b1'`, "["+af1+","+af2+"]")

		if rec := r.request(rootUser, "DELETE", "/api/items/i1/file/a1", "", ""); rec.Code != 200 {
			t.Fatalf("delete book audio: %d %s", rec.Code, rec.Body)
		}
		if got := r.values(`SELECT size FROM libraryItems WHERE id='i1'`); got != "16" {
			t.Errorf("libraryItems.size = %s, want 16", got)
		}
		if got := r.values(`SELECT duration FROM books WHERE id='b1'`); got != "7.25" {
			t.Errorf("books.duration = %s, want 7.25", got)
		}
	})

	t.Run("podcast non-episode files delete cleanly and episode delete updates numEpisodes and size", func(t *testing.T) {
		r := newRig(t)
		podDir := t.TempDir()
		ep1 := filepath.Join(podDir, "ep1.mp3")
		ep2 := filepath.Join(podDir, "ep2.mp3")
		notes := filepath.Join(podDir, "notes.txt")
		meta := filepath.Join(podDir, "metadata.json")
		mustWrite(t, ep1, "12345")    // size 5
		mustWrite(t, ep2, "1234567")  // size 7
		mustWrite(t, notes, "note")   // size 4
		mustWrite(t, meta, `{"x":1}`) // size 7
		r.exec(`INSERT INTO libraryFolders(id,path,libraryId,createdAt,updatedAt) VALUES('fp',?,'lp',?,?)`, podDir, ts, ts)
		r.exec(`INSERT INTO podcastEpisodes(id,"index",title,audioFile,chapters,extraData,podcastId,createdAt,updatedAt) VALUES('e2',2,'Two',?,'[]','{}','p1',?,?)`,
			fmt.Sprintf(`{"index":2,"ino":"ep-2","metadata":{"filename":"ep2.mp3","ext":".mp3","path":%q,"relPath":"ep2.mp3","size":7},"duration":10}`, ep2), ts, ts)
		r.exec(`UPDATE podcasts SET numEpisodes=2 WHERE id='p1'`)
		r.exec(`UPDATE podcastEpisodes SET audioFile=replace(audioFile,'/nonexistent/podcasts/episode.mp3',?) WHERE id='e1'`, ep1)
		files := fmt.Sprintf(`[
			{"ino":"ep-audio","metadata":{"filename":"ep1.mp3","ext":".mp3","path":%q,"relPath":"ep1.mp3","size":5},"fileType":"audio"},
			{"ino":"ep-2","metadata":{"filename":"ep2.mp3","ext":".mp3","path":%q,"relPath":"ep2.mp3","size":7},"fileType":"audio"},
			{"ino":"txt-1","metadata":{"filename":"notes.txt","ext":".txt","path":%q,"relPath":"notes.txt","size":4},"fileType":"text"},
			{"ino":"meta-1","metadata":{"filename":"metadata.json","ext":".json","path":%q,"relPath":"metadata.json","size":7},"fileType":"metadata"}
		]`, ep1, ep2, notes, meta)
		r.exec(`UPDATE libraryItems SET path=?, size=23, libraryFiles=? WHERE id='ip'`, podDir, files)

		if rec := r.request(podUser, "DELETE", "/api/items/ip/file/txt-1", "", ""); rec.Code != 200 {
			t.Fatalf("delete notes.txt: %d %s", rec.Code, rec.Body)
		}
		if rec := r.request(podUser, "DELETE", "/api/items/ip/file/meta-1", "", ""); rec.Code != 200 {
			t.Fatalf("delete metadata.json: %d %s", rec.Code, rec.Body)
		}
		if _, err := os.Stat(notes); !os.IsNotExist(err) {
			t.Errorf("notes.txt still exists: %v", err)
		}
		if _, err := os.Stat(meta); !os.IsNotExist(err) {
			t.Errorf("metadata.json still exists: %v", err)
		}
		if got := r.values(`SELECT size FROM libraryItems WHERE id='ip'`); got != "12" {
			t.Errorf("libraryItems.size after non-episode deletes = %s, want 12", got)
		}
		if got := r.values(`SELECT numEpisodes FROM podcasts WHERE id='p1'`); got != "2" {
			t.Errorf("podcasts.numEpisodes after non-episode deletes = %s, want 2", got)
		}

		if rec := r.request(podUser, "DELETE", "/api/items/ip/file/ep-audio", "", ""); rec.Code != 200 {
			t.Fatalf("delete ep1: %d %s", rec.Code, rec.Body)
		}
		if got := r.values(`SELECT size FROM libraryItems WHERE id='ip'`); got != "7" {
			t.Errorf("libraryItems.size after episode delete = %s, want 7", got)
		}
		if got := r.values(`SELECT numEpisodes FROM podcasts WHERE id='p1'`); got != "1" {
			t.Errorf("podcasts.numEpisodes after episode delete = %s, want 1", got)
		}
	})
}
