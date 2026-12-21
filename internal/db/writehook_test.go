package db

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestParseWriteQuery(t *testing.T) {
	cases := []struct {
		query    string
		mutating bool
		table    string
	}{
		{"SELECT * FROM books", false, ""},
		{"  -- comment\n  SELECT 1", false, ""},
		{"PRAGMA wal_checkpoint(TRUNCATE)", false, ""},
		{"INSERT INTO `mediaProgresses` (id) VALUES (?)", true, "mediaprogresses"},
		{"INSERT OR REPLACE INTO main.settings (key, value) VALUES (?, ?)", true, "settings"},
		{"UPDATE users SET lastSeen = ?, updatedAt = ? WHERE id = ?", true, "users"},
		{"UPDATE OR IGNORE `libraryItems` SET updatedAt = ?", true, "libraryitems"},
		{"DELETE FROM authors WHERE id = ? RETURNING id", true, "authors"},
		{"/* lead */ REPLACE INTO feeds (id) VALUES (?)", true, "feeds"},
		{"DROP TABLE temp_x", true, ""},
	}
	for _, tc := range cases {
		mut, tbl := parseWriteQuery(tc.query)
		if mut != tc.mutating || tbl != tc.table {
			t.Errorf("parseWriteQuery(%q) = (%v, %q), want (%v, %q)", tc.query, mut, tbl, tc.mutating, tc.table)
		}
	}
}

func TestOnWriteTransactionsAndDirectWrites(t *testing.T) {
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "hook.sqlite")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := Connect(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if _, err := d.Exec(ctx, `CREATE TABLE notes (id TEXT PRIMARY KEY, body TEXT)`); err != nil {
		t.Fatal(err)
	}

	var got, gotSecond []string
	d.AddWriteHook(func(_ context.Context, table, _ string) { got = append(got, table) })
	d.AddWriteHook(func(_ context.Context, table, _ string) { gotSecond = append(gotSecond, table) })

	// Pure reads and PRAGMAs do not notify.
	var count int
	if err := d.Get(ctx, &count, `SELECT COUNT(*) FROM notes`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `PRAGMA quick_check`); err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 || len(gotSecond) != 0 {
		t.Fatalf("reads/pragmas fired write hook: %v %v", got, gotSecond)
	}

	// Direct Exec notifies all hooks immediately.
	if _, err := d.Exec(ctx, `INSERT INTO notes (id, body) VALUES ('1', 'a')`); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "notes" || len(gotSecond) != 1 || gotSecond[0] != "notes" {
		t.Fatalf("after direct insert got %v / %v, want [notes]", got, gotSecond)
	}

	// Rolled-back Tx must not notify.
	got = nil
	wantErr := errors.New("abort")
	err = d.Tx(ctx, func(txCtx context.Context) error {
		if _, err := d.Exec(txCtx, `UPDATE notes SET body = 'b' WHERE id = '1'`); err != nil {
			return err
		}
		if len(got) != 0 {
			t.Fatalf("hook fired before commit: %v", got)
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("Tx err = %v, want %v", err, wantErr)
	}
	if len(got) != 0 {
		t.Fatalf("rolled-back Tx fired write hook: %v", got)
	}

	// Committed Tx delivers buffered writes after commit.
	err = d.Tx(ctx, func(txCtx context.Context) error {
		if _, err := d.Exec(txCtx, `UPDATE notes SET body = 'c' WHERE id = '1'`); err != nil {
			return err
		}
		if len(got) != 0 {
			t.Fatalf("hook fired mid-Tx: %v", got)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "notes" {
		t.Fatalf("after commit got %v, want [notes]", got)
	}

	// DELETE ... RETURNING via Select notifies too.
	got = nil
	var deleted []string
	if err := d.Select(ctx, &deleted, `DELETE FROM notes WHERE id = '1' RETURNING id`); err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 1 || len(got) != 1 || got[0] != "notes" {
		t.Fatalf("DELETE RETURNING deleted=%v got=%v", deleted, got)
	}
}
