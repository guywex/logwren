package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

const maxCellRunes = 500

// Table is the result of a query as text. A nil cell is NULL.
type Table struct {
	Columns []string    `json:"columns"`
	Rows    [][]*string `json:"rows"`
	// Truncated reports that there were more rows.
	Truncated bool `json:"truncated"`
}

// QueryUntrusted runs a SELECT written by someone who is not trusted, such as a
// language model, and returns at most maxRows rows.
//
// Checking the statement type is not enough: DuckDB reports
// "WITH x AS (DELETE ...) SELECT ..." as a SELECT, and its driver runs every
// statement of a list. So there are independent guards. Only known tables and
// functions can be used, and the query has a limited size (see checkUntrusted).
// The query() function accepts a single SELECT and nothing else, the transaction
// is read-only, and the whole database is cut off from other files and the
// network (see Store.initialize).
//
// Only one of these queries runs at a time, as their memory is not limited as
// tightly as that of our own.
func (s *Store) QueryUntrusted(ctx context.Context, query string, maxRows int) (Table, error) {
	out := Table{Rows: [][]*string{}}
	if !utf8.ValidString(query) || strings.ContainsRune(query, 0) {
		return out, errors.New("the query is not valid text")
	}
	select {
	case s.untrusted <- struct{}{}:
		defer func() { <-s.untrusted }()
	case <-ctx.Done():
		return out, ctx.Err()
	}
	err := s.withReader(ctx, func(ctx context.Context) error {
		conn, err := s.db.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		defer func() { _ = rollback(ctx, conn) }()
		if _, err := conn.ExecContext(ctx, "BEGIN TRANSACTION READ ONLY"); err != nil {
			return err
		}
		if err := checkUntrusted(ctx, conn, query); err != nil {
			return err
		}
		rows, err := conn.QueryContext(ctx, fmt.Sprintf(
			`SELECT left(COLUMNS(*)::VARCHAR, %d) AS '\0' FROM query(%s) LIMIT %d`, maxCellRunes+1, quote(query), maxRows+1))
		if err != nil {
			return err
		}
		if out.Columns, err = rows.Columns(); err != nil {
			rows.Close()
			return err
		}
		return each(rows, func(rows *sql.Rows) error {
			if len(out.Rows) == maxRows {
				out.Truncated = true
				return nil
			}
			cells := make([]*string, len(out.Columns))
			targets := make([]any, len(cells))
			for i := range cells {
				targets[i] = &cells[i]
			}
			if err := rows.Scan(targets...); err != nil {
				return err
			}
			for i := range cells {
				cells[i] = clip(cells[i])
			}
			out.Rows = append(out.Rows, cells)
			return nil
		})
	})
	return out, err
}

func clip(s *string) *string {
	if s == nil || len(*s) <= maxCellRunes {
		return s
	}
	if r := []rune(*s); len(r) > maxCellRunes {
		short := string(r[:maxCellRunes]) + "…"
		return &short
	}
	return s
}
