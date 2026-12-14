package item

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"monstrobook/internal/db"
	"monstrobook/internal/db/dbtest"
	"monstrobook/internal/testassert"
)

// memoryLibrary models one M4B with 100 chapters per book. It exercises stored
// metadata and projections, without claiming to measure ffprobe or filesystem IO.
func memoryLibrary(t testing.TB) (*db.DB, []string) {
	t.Helper()
	d := dbtest.New(t)
	chapter := `{"id":1,"start":0,"end":600,"title":"Chapter title"}`
	chapters := "[" + strings.TrimSuffix(strings.Repeat(chapter+",", 100), ",") + "]"
	ids := make([]string, 4000)
	err := d.Tx(context.Background(), func(ctx context.Context) error {
		for i := range ids {
			ids[i] = fmt.Sprintf("memory-%d", i)
			if _, err := d.Exec(ctx, `INSERT INTO books(id,title,explicit,abridged,audioFiles,chapters,createdAt,updatedAt) VALUES(?,?,0,0,?, ?,?,?)`, ids[i], ids[i], `[{"ino":"m4b","metadata":{"filename":"book.m4b","ext":".m4b","size":500000000},"duration":60000}]`, chapters, stamp, stamp); err != nil {
				return err
			}
			if _, err := d.Exec(ctx, `INSERT INTO libraryItems(id,path,relPath,mediaId,mediaType,libraryFiles,createdAt,updatedAt) VALUES(?,?,?,?,'book',?, ?,?)`, ids[i], "/books/"+ids[i], ids[i], ids[i], `[{"ino":"m4b","metadata":{"ext":".m4b","filename":"book.m4b"}}]`, stamp, stamp); err != nil {
				return err
			}
		}
		return nil
	})
	testassert.NoError(t, err)
	return d, ids
}

func BenchmarkLibraryMemory(b *testing.B) {
	d, ids := memoryLibrary(b)
	for _, tc := range []struct {
		name     string
		count    int
		minified bool
	}{
		{"page", 50, true},
		{"sync", 4000, true},
		{"expanded", 4000, false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				items, err := Load(context.Background(), d, ids[:tc.count], Options{Minified: tc.minified})
				if err != nil || len(items) != tc.count {
					b.Fatalf("Load = %d items, %v", len(items), err)
				}
				runtime.KeepAlive(items)
			}
		})
	}
}

// TestLibraryMemoryBudget catches accidental expanded decoding in minified
// loads. Allocation budgets cover Go allocations, not RSS or SQLite mappings.
func TestLibraryMemoryBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("4,000-book resource fixture")
	}
	d, ids := memoryLibrary(t)
	for _, tc := range []struct {
		name   string
		count  int
		budget uint64
	}{
		{"page", 50, 2 << 20},
		{"sync", 4000, 70 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			items, err := Load(context.Background(), d, ids[:tc.count], Options{Minified: true})
			runtime.ReadMemStats(&after)
			if err != nil || len(items) != tc.count {
				t.Fatalf("Load = %d items, %v", len(items), err)
			}
			if used := after.TotalAlloc - before.TotalAlloc; used > tc.budget {
				t.Fatalf("allocated %d bytes, budget %d", used, tc.budget)
			}
			runtime.KeepAlive(items)
		})
	}
}
