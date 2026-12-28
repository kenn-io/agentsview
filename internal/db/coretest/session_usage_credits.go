package coretest

import (
	"context"
	"database/sql"

	"go.kenn.io/agentsview/internal/db"
)

type CapturedSessionExportQuery struct {
	Query string
	Args  []any
}

type SessionExportQueryCapture struct {
	Inner   db.SessionExportQuerier
	Queries []CapturedSessionExportQuery
}

func (c *SessionExportQueryCapture) QueryContext(
	ctx context.Context, query string, args ...any,
) (*sql.Rows, error) {
	c.Queries = append(c.Queries, CapturedSessionExportQuery{
		Query: query,
		Args:  append([]any(nil), args...),
	})
	return c.Inner.QueryContext(ctx, query, args...)
}

func (c *SessionExportQueryCapture) QueryRowContext(
	ctx context.Context, query string, args ...any,
) *sql.Row {
	return c.Inner.QueryRowContext(ctx, query, args...)
}
