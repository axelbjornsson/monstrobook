package db

import (
	"context"
	"strings"
	"sync"
)

type writeHook struct {
	fn func(table, query string)
}

type writeEvent struct {
	table string
	query string
}

type txState struct {
	tx     any // *sqlx.Tx
	mu     sync.Mutex
	writes []writeEvent
}

// OnWrite registers a callback invoked after committed database writes with the
// affected table name (lowercased, or "" if unrecognized) and SQL query. Writes
// inside Tx are buffered and delivered after Tx commits; rolled-back
// transactions deliver nothing. Pass nil to clear the callback.
func (d *DB) OnWrite(fn func(table, query string)) {
	if fn == nil {
		d.onWrite.Store(nil)
		return
	}
	d.onWrite.Store(&writeHook{fn: fn})
}

func (d *DB) recordWrite(ctx context.Context, table, query string) {
	hook := d.onWrite.Load()
	if hook == nil || hook.fn == nil {
		return
	}
	if state := d.txState(ctx); state != nil {
		state.mu.Lock()
		state.writes = append(state.writes, writeEvent{table: table, query: query})
		state.mu.Unlock()
		return
	}
	hook.fn(table, query)
}

func (d *DB) flushTxWrites(state *txState) {
	hook := d.onWrite.Load()
	if hook == nil || hook.fn == nil || state == nil {
		return
	}
	state.mu.Lock()
	writes := state.writes
	state.writes = nil
	state.mu.Unlock()
	for _, ev := range writes {
		hook.fn(ev.table, ev.query)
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
