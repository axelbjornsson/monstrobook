package library

import (
	"slices"
	"testing"

	"monstrobook/internal/db"
)

func TestInsertTopNMatchesSortStable(t *testing.T) {
	items := []longestItem{
		{ID: "a", Duration: db.Ptr(10.0)},
		{ID: "b", Duration: nil},
		{ID: "c", Duration: db.Ptr(30.0)},
		{ID: "d", Duration: db.Ptr(20.0)},
		{ID: "e", Duration: db.Ptr(20.0)},
		{ID: "f", Duration: db.Ptr(10.0)},
		{ID: "g", Duration: nil},
		{ID: "h", Duration: db.Ptr(50.0)},
		{ID: "i", Duration: db.Ptr(20.0)},
		{ID: "j", Duration: db.Ptr(15.0)},
		{ID: "k", Duration: db.Ptr(15.0)},
		{ID: "l", Duration: db.Ptr(5.0)},
		{ID: "m", Duration: db.Ptr(30.0)},
	}
	want := slices.Clone(items)
	slices.SortStableFunc(want, cmpLongest)
	want = want[:10]

	got := make([]longestItem, 0, 10)
	for _, it := range items {
		got = insertTopN(got, 10, it, cmpLongest)
	}
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].ID != want[i].ID {
			t.Errorf("idx %d: got %s, want %s (full got=%v want=%v)", i, got[i].ID, want[i].ID, got, want)
		}
	}
}
