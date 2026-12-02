package database

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"sync"
)

// rebinding runs the sqlc queries, written for SQLite's ?NNN placeholders, on PostgreSQL by turning
// each placeholder into $NNN (a bare ? into the next number). Quoted text is left alone.
type rebinding struct{ inner Executor }

var rebound sync.Map // query text -> its PostgreSQL text; sqlc's queries are constants

func (r rebinding) ExecContext(ctx context.Context, query string, arguments ...any) (sql.Result, error) {
	return r.inner.ExecContext(ctx, rebind(query), arguments...)
}

func (r rebinding) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return r.inner.PrepareContext(ctx, rebind(query))
}

func (r rebinding) QueryContext(ctx context.Context, query string, arguments ...any) (*sql.Rows, error) {
	return r.inner.QueryContext(ctx, rebind(query), arguments...)
}

func (r rebinding) QueryRowContext(ctx context.Context, query string, arguments ...any) *sql.Row {
	return r.inner.QueryRowContext(ctx, rebind(query), arguments...)
}

func rebind(query string) string {
	if cached, ok := rebound.Load(query); ok {
		return cached.(string)
	}
	var out strings.Builder
	out.Grow(len(query) + 8)
	next, quote := 1, byte(0)
	for i := 0; i < len(query); i++ {
		character := query[i]
		switch {
		case quote != 0:
			if character == quote {
				quote = 0
			}
			out.WriteByte(character)
		case character == '\'' || character == '"':
			quote = character
			out.WriteByte(character)
		case character == '?':
			digits := i + 1
			for digits < len(query) && query[digits] >= '0' && query[digits] <= '9' {
				digits++
			}
			out.WriteByte('$')
			if digits == i+1 {
				out.WriteString(strconv.Itoa(next))
				next++
			} else {
				out.WriteString(query[i+1 : digits])
				i = digits - 1
			}
		default:
			out.WriteByte(character)
		}
	}
	rebound.Store(query, out.String())
	return out.String()
}
