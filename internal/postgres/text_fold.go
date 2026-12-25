package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

// textFolds reports whether the server can run the ordinary-text fold, which
// needs a UTF-8 database, normalize, and ICU. Elsewhere, including CockroachDB,
// ordinary text ignores case only.
func textFolds(ctx context.Context, q hostedQuerier) (bool, error) {
	var capable bool
	if err := q.QueryRowContext(ctx, `SELECT current_setting('server_encoding') = 'UTF8'
		AND current_setting('server_version_num')::int >= 130000
		AND version() NOT LIKE 'CockroachDB%'
		AND EXISTS (SELECT 1 FROM pg_catalog.pg_collation WHERE collname = 'und-x-icu')`,
	).Scan(&capable); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("checking text folding support: %w", err)
	}
	return capable, nil
}

// textDialect is PostgreSQL's dialect with this server's ordinary-text rule.
func (s *Store) textDialect() db.QueryDialect {
	d := db.PostgresQueryDialect()
	if s.caseOnlyText {
		d = d.WithoutTextFold()
	}
	return d
}

// textMatch matches ordinary text in column against an escaped LIKE pattern
// body, which it binds.
func textMatch(d db.QueryDialect, column string, pb *paramBuilder, escaped string) string {
	return db.NewQueryBuilder(d, 0).TextMatchSQL(column, pb.add(escaped))
}

// searchWindow returns the part of a session search hit to show: the start of
// body, or the text around a match further in.
func searchWindow(body, term string) string {
	runes := []rune(body)
	pos := 0
	if start, _, ok := db.TextSpan(body, term); ok {
		pos = len([]rune(body[:start])) + 1
	}
	if pos > 100 {
		from := max(1, pos-50) - 1
		return "..." + string(runes[from:min(from+200, len(runes))]) + "..."
	}
	if len(runes) > 200 {
		return string(runes[:200]) + "..."
	}
	return body
}
