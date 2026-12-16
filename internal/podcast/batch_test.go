package podcast

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"monstrobook/internal/db"
)

// episodeIDs is the fixture podcast's episodes, at least two.
func episodeIDs(t *testing.T, r *rig) []string {
	t.Helper()
	var ids []string
	if err := r.d.Select(context.Background(), &ids, `SELECT id FROM podcastEpisodes WHERE podcastId=? ORDER BY id`, testPod); err != nil {
		t.Fatal(err)
	}
	if len(ids) < 2 {
		t.Fatalf("fixture has %d episodes", len(ids))
	}
	return ids
}

func refsJSON(pairs ...string) string {
	var refs []episodeRef
	for i := 0; i+1 < len(pairs); i += 2 {
		refs = append(refs, episodeRef{pairs[i], pairs[i+1]})
	}
	data, _ := json.Marshal(map[string]any{"episodes": refs})
	return string(data)
}

func TestBatchGetEpisodes(t *testing.T) {
	r := newRig(t)
	ids := episodeIDs(t, r)
	body := refsJSON(testItem, ids[1], testItem, "missing", testItem, ids[0])
	w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/get", body)
	var got struct {
		Episodes []struct {
			ID            string         `json:"id"`
			LibraryItemID string         `json:"libraryItemId"`
			AudioTrack    map[string]any `json:"audioTrack"`
		} `json:"episodes"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != 200 || err != nil {
		t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	if len(got.Episodes) != 2 || got.Episodes[0].ID != ids[1] || got.Episodes[1].ID != ids[0] || got.Episodes[0].LibraryItemID != testItem || got.Episodes[0].AudioTrack == nil {
		t.Fatalf("episodes in request order, missing skipped: %s", w.Body)
	}
	for _, bad := range []string{`{}`, `{"episodes":[]}`, `{"episodes":[{"libraryItemId":"x"}]}`, refsJSON(testItem, ids[0], testItem, ids[0]), `[`} {
		if w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/get", bad); w.Code != 400 {
			t.Errorf("%s: %d, want 400", bad, w.Code)
		}
	}
	r.sql(t, `UPDATE users SET permissions = json_set(permissions, '$.accessAllLibraries', json('false'), '$.librariesAccessible', json('[]')) WHERE username='trial-listener'`)
	if w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/get", body); w.Code != 403 {
		t.Errorf("podcast in a library the user cannot access: %d, want 403", w.Code)
	}
}

func TestBatchUpdateEpisodes(t *testing.T) {
	r := newRig(t)
	ids := episodeIDs(t, r)
	update := `[{"libraryItemId":"` + testItem + `","episodeId":"` + ids[0] + `","payload":{"title":"One"}},` +
		`{"libraryItemId":"` + testItem + `","episodeId":"` + ids[1] + `","payload":{"title":"Two","chapters":[{"title":"c","start":0}]}}]`
	if w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/update", update); w.Code != 403 {
		t.Fatalf("listener: %d", w.Code)
	}
	w := r.serve(t, "trial-root", "POST", "/api/podcasts/episodes/batch/update", update)
	if w.Code != 200 || !jsonEqual(t, w.Body.Bytes(), `{"success":true,"updates":2}`) {
		t.Fatalf("update: %d %s", w.Code, w.Body)
	}
	var titles []string
	if err := r.d.Select(context.Background(), &titles, `SELECT title FROM podcastEpisodes WHERE id IN (?, ?) ORDER BY id`, ids[0], ids[1]); err != nil || !slices.Equal(titles, []string{"One", "Two"}) {
		t.Fatalf("titles %v %v", titles, err)
	}
	if got := len(r.events); got != 1 {
		t.Errorf("%d events, want one item_updated", got)
	}
	// The same payload again changes nothing.
	if w := r.serve(t, "trial-root", "POST", "/api/podcasts/episodes/batch/update", update); !jsonEqual(t, w.Body.Bytes(), `{"success":true,"updates":0}`) {
		t.Fatalf("unchanged: %s", w.Body)
	}
	for body, code := range map[string]int{
		`[{"libraryItemId":"` + testItem + `","episodeId":"` + ids[0] + `"}]`:                  400, // no payload
		`[{"libraryItemId":"` + testItem + `","episodeId":"` + ids[0] + `","payload":null}]`:   400,
		`[{"libraryItemId":"` + testItem + `","episodeId":"missing","payload":{"title":"x"}}]`: 404,
		`{"episodes":[]}`: 400,
	} {
		if w := r.serve(t, "trial-root", "POST", "/api/podcasts/episodes/batch/update", body); w.Code != code {
			t.Errorf("%s: %d, want %d", body, w.Code, code)
		}
	}
}

func TestBatchDeleteEpisodes(t *testing.T) {
	r := newRig(t)
	ids := episodeIDs(t, r)
	before := r.count(t, `SELECT COUNT(*) FROM podcastEpisodes WHERE podcastId='`+testPod+`'`)
	file := filepath.Join(r.root, "gone.mp3")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	setAudio(t, r, ids[0], file, "gone.mp3")
	body := refsJSON(testItem, ids[0], testItem, ids[1], testItem, "missing")
	if w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/delete", body); w.Code != 403 {
		t.Fatalf("listener: %d", w.Code)
	}
	w := r.serve(t, "trial-root", "POST", "/api/podcasts/episodes/batch/delete?hard=1", body)
	if w.Code != 200 || !jsonEqual(t, w.Body.Bytes(), `{"success":true,"removed":2}`) {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if after := r.count(t, `SELECT COUNT(*) FROM podcastEpisodes WHERE podcastId='`+testPod+`'`); after != before-2 {
		t.Errorf("episodes %d -> %d", before, after)
	}
	if n := r.count(t, `SELECT numEpisodes FROM podcasts WHERE id='`+testPod+`'`); n != before-2 {
		t.Errorf("numEpisodes = %d, want %d", n, before-2)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("hard delete left the file: %v", err)
	}
	if w := r.serve(t, "trial-root", "POST", "/api/podcasts/episodes/batch/delete", body); w.Code != 404 {
		t.Errorf("already deleted: %d, want 404", w.Code)
	}
}

func TestBatchDownloadEpisodes(t *testing.T) {
	r := newRig(t)
	ids := episodeIDs(t, r)
	for i, id := range ids[:2] {
		file := filepath.Join(r.root, "ep"+string(rune('a'+i))+".mp3")
		if err := os.WriteFile(file, []byte(id), 0o600); err != nil {
			t.Fatal(err)
		}
		setAudio(t, r, id, file, "same.mp3") // the same name twice gets " (2)"
	}
	w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/download", refsJSON(testItem, ids[0], testItem, ids[1]))
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("download: %d %v", w.Code, w.Header())
	}
	archive, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range archive.File {
		names = append(names, f.Name)
	}
	if !slices.Equal(names, []string{"same.mp3", "same (2).mp3"}) {
		t.Fatalf("entries %v", names)
	}
	setAudio(t, r, ids[0], filepath.Join(r.root, "absent.mp3"), "absent.mp3")
	if w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/download", refsJSON(testItem, ids[0])); w.Code != 404 || w.Body.String() != "File not found" {
		t.Errorf("missing file: %d %q, want 404 File not found", w.Code, w.Body)
	}
	r.sql(t, `UPDATE users SET permissions = json_set(permissions, '$.download', json('false')) WHERE username='trial-listener'`)
	if w := r.serve(t, "trial-listener", "POST", "/api/podcasts/episodes/batch/download", refsJSON(testItem, ids[1])); w.Code != 403 {
		t.Errorf("without download permission: %d, want 403", w.Code)
	}
}

func setAudio(t *testing.T, r *rig, episodeID, path, filename string) {
	t.Helper()
	var raw db.JSON[db.AudioFile]
	if err := r.d.Get(context.Background(), &raw, `SELECT audioFile FROM podcastEpisodes WHERE id=?`, episodeID); err != nil {
		t.Fatal(err)
	}
	raw.V.Metadata.Path, raw.V.Metadata.Filename = path, filename
	encoded, err := json.Marshal(raw.V)
	if err != nil {
		t.Fatal(err)
	}
	r.sql(t, `UPDATE podcastEpisodes SET audioFile=? WHERE id=?`, string(encoded), episodeID)
}

func jsonEqual(t *testing.T, got []byte, want string) bool {
	t.Helper()
	var a, b any
	if json.Unmarshal(got, &a) != nil || json.Unmarshal([]byte(want), &b) != nil {
		return false
	}
	ga, _ := json.Marshal(a)
	gb, _ := json.Marshal(b)
	return string(ga) == string(gb)
}
