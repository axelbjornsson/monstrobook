package admin

import (
	"bytes"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"monstrobook/internal/testassert"
)

func TestUploadRejectsEmptySanitizedTitleAndWritesAtomically(t *testing.T) {
	e := newEnv(t)
	root := t.TempDir()
	e.exec("UPDATE libraryFolders SET path = ? WHERE id = ?", root, abFolder)

	for _, badTitle := range []string{"..", ".", "CON", "???"} {
		fields := map[string]string{"title": badTitle, "library": audiobooks, "folder": abFolder}
		if w := e.do(listenerID, true, upload(t, fields, "track.mp3")); w.Code != 400 {
			t.Errorf("title %q: status %d %s, want 400", badTitle, w.Code, w.Body)
		}
	}

	fields := map[string]string{"title": "Atomic Book", "library": audiobooks, "folder": abFolder}
	if w := e.do(listenerID, true, upload(t, fields, "track.mp3")); w.Code != 200 {
		t.Fatalf("valid upload: %d %s", w.Code, w.Body)
	}
	bookDir := filepath.Join(root, "Atomic Book")
	entries, err := os.ReadDir(bookDir)
	testassert.NoError(t, err)
	if len(entries) != 1 || entries[0].Name() != "track.mp3" {
		t.Fatalf("entries = %v, want only [track.mp3]", entries)
	}

	// storeUpload propagates errors and leaves no temp file or partial target.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", "bad.mp3")
	testassert.NoError(t, err)
	_, _ = part.Write([]byte("data"))
	_ = mw.Close()
	req := httptest.NewRequest("POST", "/api/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	testassert.NoError(t, req.ParseMultipartForm(1<<20))
	defer func() { _ = req.MultipartForm.RemoveAll() }()
	hdr := req.MultipartForm.File["file"][0]

	missingDir := filepath.Join(root, "does-not-exist", "bad.mp3")
	if err := storeUpload(hdr, missingDir); err == nil {
		t.Fatal("expected error writing to nonexistent directory")
	}
	if _, err := os.Stat(missingDir); !os.IsNotExist(err) {
		t.Fatalf("unexpected target file: %v", err)
	}
	rootEntries, _ := os.ReadDir(root)
	for _, entry := range rootEntries {
		if strings.HasPrefix(entry.Name(), "upload-") {
			t.Errorf("leftover temp file %s", entry.Name())
		}
	}
}
