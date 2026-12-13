package playback

import (
	"testing"

	"monstrobook/internal/db"
	"monstrobook/internal/db/dbtest"
)

func TestProgressReadOneDirectSQLAndMalformedExtraData(t *testing.T) {
	d := dbtest.New(t)
	ctx := t.Context()
	now := db.Now()
	u := db.User{ID: "u1", Username: db.Ptr("alice"), Type: db.Ptr("user"), IsActive: true, CreatedAt: now, UpdatedAt: now}
	if err := d.Insert(ctx, "users", &u); err != nil {
		t.Fatal(err)
	}
	// Insert a malformed extraData row alongside valid rows to prove json_valid guards it.
	if _, err := d.Exec(ctx, `INSERT INTO mediaProgresses (id, mediaItemId, mediaItemType, userId, duration, currentTime, isFinished, hideFromContinueListening, extraData, createdAt, updatedAt)
		VALUES ('p-bad', 'ep0', 'podcastEpisode', 'u1', 100, 10, 0, 0, '{not json', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		id, mediaID, itemID string
		cur                 float64
	}{
		{"p-ep2", "ep2", "pod-item", 20},
		{"p-ep1", "ep1", "pod-item", 10},
		{"p-book", "b1", "book-item", 55},
	} {
		extra := `{"libraryItemId":"` + row.itemID + `","progress":0.5}`
		if _, err := d.Exec(ctx, `INSERT INTO mediaProgresses (id, mediaItemId, mediaItemType, userId, duration, currentTime, isFinished, hideFromContinueListening, extraData, createdAt, updatedAt)
			VALUES (?, ?, 'podcastEpisode', 'u1', 100, ?, 0, 0, ?, ?, ?)`, row.id, row.mediaID, row.cur, extra, now, now); err != nil {
			t.Fatal(err)
		}
	}

	p := &Progress{db: d}
	if got, err := p.ReadOne(ctx, "u1", "", ""); err != nil || got != nil {
		t.Fatalf("empty itemID: got %+v, err %v; want nil, nil", got, err)
	}
	gotBook, err := p.ReadOne(ctx, "u1", "book-item", "")
	if err != nil || gotBook == nil || gotBook.ID != "p-book" {
		t.Fatalf("book-item: got %+v, err %v", gotBook, err)
	}
	// Without episodeID, ORDER BY mediaItemId picks ep1 before ep2.
	gotFirst, err := p.ReadOne(ctx, "u1", "pod-item", "")
	if err != nil || gotFirst == nil || gotFirst.ID != "p-ep1" {
		t.Fatalf("pod-item first: got %+v, err %v; want p-ep1", gotFirst, err)
	}
	gotEp2, err := p.ReadOne(ctx, "u1", "pod-item", "ep2")
	if err != nil || gotEp2 == nil || gotEp2.ID != "p-ep2" {
		t.Fatalf("pod-item ep2: got %+v, err %v; want p-ep2", gotEp2, err)
	}
	if gotMiss, err := p.ReadOne(ctx, "u1", "missing", ""); err != nil || gotMiss != nil {
		t.Fatalf("missing: got %+v, err %v; want nil, nil", gotMiss, err)
	}
}
