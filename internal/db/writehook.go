package db

import (
	"context"
	"strings"
	"sync"
)

// WriteHook is notified after committed database writes with the caller's
// context, affected table name (lowercased, or "" if unrecognized), and SQL.
type WriteHook func(ctx context.Context, table, query string)

type writeEvent struct {
	ctx   context.Context
	table string
	query string
}

type txState struct {
	tx     any // *sqlx.Tx
	mu     sync.Mutex
	writes []writeEvent
}

// AddWriteHook appends a callback invoked after committed database writes.
// Writes inside Tx are buffered and delivered after Tx commits; rolled-back
// transactions deliver nothing. Safe for concurrent calls.
func (d *DB) AddWriteHook(fn WriteHook) {
	if fn == nil {
		return
	}
	d.hookMu.Lock()
	defer d.hookMu.Unlock()
	var prev []WriteHook
	if cur := d.writeHooks.Load(); cur != nil {
		prev = *cur
	}
	next := make([]WriteHook, len(prev)+1)
	copy(next, prev)
	next[len(prev)] = fn
	d.writeHooks.Store(&next)
}

func (d *DB) recordWrite(ctx context.Context, table, query string) {
	hooks := d.writeHooks.Load()
	if hooks == nil || len(*hooks) == 0 {
		return
	}
	if state := d.txState(ctx); state != nil {
		state.mu.Lock()
		state.writes = append(state.writes, writeEvent{ctx: ctx, table: table, query: query})
		state.mu.Unlock()
		return
	}
	for _, fn := range *hooks {
		fn(ctx, table, query)
	}
}

func (d *DB) flushTxWrites(state *txState) {
	hooks := d.writeHooks.Load()
	if hooks == nil || len(*hooks) == 0 || state == nil {
		return
	}
	state.mu.Lock()
	writes := state.writes
	state.writes = nil
	state.mu.Unlock()
	for _, ev := range writes {
		for _, fn := range *hooks {
			fn(ev.ctx, ev.table, ev.query)
		}
	}
}

// parseWriteQuery reports whether query is a mutating SQL statement (not a
// pure read or PRAGMA) and returns the lowercased target table name when it can
// be identified from INSERT/REPLACE/UPDATE/DELETE syntax, or "" otherwise.
func parseWriteQuery(query string) (mutating bool, table string) {
	tok, rest := nextSQLToken(query)
	switch strings.ToUpper(tok) {
	case "", "SELECT", "WITH", "VALUES", "EXPLAIN", "PRAGMA":
		return false, ""
	case "INSERT", "REPLACE":
		tok, rest = nextSQLToken(rest)
		if strings.EqualFold(tok, "OR") {
			_, rest = nextSQLToken(rest) // ABORT|FAIL|IGNORE|REPLACE|ROLLBACK
			tok, rest = nextSQLToken(rest)
		}
		if strings.EqualFold(tok, "INTO") {
			tok, _ = nextSQLToken(rest)
		}
		return true, normalizeTableIdent(tok)
	case "UPDATE":
		tok, rest = nextSQLToken(rest)
		if strings.EqualFold(tok, "OR") {
			_, rest = nextSQLToken(rest)
			tok, _ = nextSQLToken(rest)
		}
		return true, normalizeTableIdent(tok)
	case "DELETE":
		tok, rest = nextSQLToken(rest)
		if strings.EqualFold(tok, "FROM") {
			tok, _ = nextSQLToken(rest)
		}
		return true, normalizeTableIdent(tok)
	default:
		return true, ""
	}
}

func nextSQLToken(s string) (token, rest string) {
	i := 0
	for i < len(s) {
		switch {
		case s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' || s[i] == '\f':
			i++
		case strings.HasPrefix(s[i:], "--"):
			nl := strings.IndexByte(s[i:], '\n')
			if nl < 0 {
				return "", ""
			}
			i += nl + 1
		case strings.HasPrefix(s[i:], "/*"):
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return "", ""
			}
			i += 2 + end + 2
		default:
			start := i
			if s[i] == '`' || s[i] == '"' || s[i] == '[' {
				closeCh := s[i]
				if closeCh == '[' {
					closeCh = ']'
				}
				i++
				for i < len(s) && s[i] != closeCh {
					i++
				}
				if i < len(s) {
					i++
				}
				return s[start:i], s[i:]
			}
			for i < len(s) {
				c := s[i]
				if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.' {
					i++
					continue
				}
				break
			}
			if i == start {
				return s[start : start+1], s[start+1:]
			}
			return s[start:i], s[i:]
		}
	}
	return "", ""
}

func normalizeTableIdent(tok string) string {
	tok = strings.TrimSpace(tok)
	if dot := strings.LastIndexByte(tok, '.'); dot >= 0 {
		tok = tok[dot+1:]
	}
	tok = strings.Trim(tok, "`\"[]")
	return strings.ToLower(tok)
}
