package realtime

import (
	"testing"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/item"
)

func TestFilterItemsNoCopyWhenAllVisible(t *testing.T) {
	u := auth.NewPrincipal(db.User{
		ID:       "u1",
		Type:     db.Ptr("root"),
		IsActive: true,
		Permissions: db.JSON[db.Permissions]{V: db.Permissions{
			AccessAllLibraries:    true,
			AccessAllTags:         true,
			AccessExplicitContent: true,
		}},
	})
	views := []item.Minified{{ID: "i1", LibraryID: "l1"}, {ID: "i2", LibraryID: "l1"}}
	got, ok := filterItems(u, views)
	if !ok {
		t.Fatal("expected ok=true")
	}
	out := got.([]item.Minified)
	if len(out) != 2 || &out[0] != &views[0] {
		t.Fatalf("expected original slice without copy when all items pass")
	}

	restricted := auth.NewPrincipal(db.User{
		ID:       "u2",
		Type:     db.Ptr("user"),
		IsActive: true,
		Permissions: db.JSON[db.Permissions]{V: db.Permissions{
			LibrariesAccessible:   []string{"l1"},
			AccessAllTags:         true,
			AccessExplicitContent: true,
		}},
	})
	mixed := []item.Minified{{ID: "i1", LibraryID: "l1"}, {ID: "i2", LibraryID: "l2"}}
	got2, ok2 := filterItems(restricted, mixed)
	if !ok2 {
		t.Fatal("expected ok=true")
	}
	out2 := got2.([]item.Minified)
	if len(out2) != 1 || out2[0].ID != "i1" {
		t.Fatalf("filtered = %+v, want [i1]", out2)
	}
}
