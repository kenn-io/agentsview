package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/searchdb"
)

// jitResetTimeout bounds restoring a borrowed transaction's JIT setting.
const jitResetTimeout = 5 * time.Second

func (s *Store) searchContentTermsPG(
	ctx context.Context, f db.ContentSearchFilter,
) (db.ContentSearchPage, error) {
	if err := searchdb.ValidateTermsFilter(f); err != nil {
		return db.ContentSearchPage{}, err
	}
	terms := searchdb.ParseContentSearchTerms(f.Pattern)
	if len(terms) == 0 {
		return db.ContentSearchPage{}, nil
	}
	borrowed := s.readTx != nil
	if !borrowed {
		tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return db.ContentSearchPage{}, err
		}
		defer func() { _ = tx.Rollback() }()
		s = s.readView(tx)
	}
	if !s.cockroach {
		restore, err := s.disableJIT(ctx)
		if err != nil {
			return db.ContentSearchPage{}, err
		}
		if borrowed {
			defer restore(ctx)
		}
	}
	query, args := searchdb.BuildTermsSearchSQLPG(f, terms, s.sessionDialect())
	rows, err := s.pg.QueryContext(ctx, s.latin1SearchSQL(query), args...)
	if err != nil {
		return db.ContentSearchPage{}, fmt.Errorf("pg terms search: %w", err)
	}
	defer rows.Close()
	var timestamp *time.Time
	return searchdb.ScanTermsMatches(rows, f, terms, &timestamp, func() string {
		if timestamp == nil {
			return ""
		}
		return FormatISO8601(*timestamp)
	})
}

// disableJIT turns off JIT compilation for the rest of the read transaction
// and returns a function that restores the previous setting, for a borrowed
// transaction the caller shares with other reads. The message eligibility
// expressions are large enough that JIT compilation can cost more than
// reading the first page.
func (s *Store) disableJIT(ctx context.Context) (func(context.Context), error) {
	var previous string
	if err := s.pg.QueryRowContext(ctx,
		// The CTE reads the setting before the select list changes it.
		"WITH previous AS MATERIALIZED (SELECT current_setting('jit') AS jit) "+
			"SELECT previous.jit, set_config('jit', 'off', true) FROM previous",
	).Scan(&previous, new(string)); err != nil {
		return nil, fmt.Errorf("pg terms search: disable jit: %w", err)
	}
	if previous == "off" {
		return func(context.Context) {}, nil
	}
	return func(ctx context.Context) {
		// The reset belongs to the shared transaction, which outlives this
		// search, so it runs even when the search's context has ended. The
		// timeout keeps a stalled connection from holding the caller.
		resetCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), jitResetTimeout)
		defer cancel()
		_, _ = s.pg.ExecContext(resetCtx, "SELECT set_config('jit', $1, true)", previous)
	}, nil
}

// recordSpanError marks span failed. It records the type of the error's
// innermost cause and any PostgreSQL error code but not the message, which
// can quote search text.
func recordSpanError(span trace.Span, err error) {
	span.SetStatus(codes.Error, "")
	cause := err
	for inner := errors.Unwrap(cause); inner != nil; inner = errors.Unwrap(cause) {
		cause = inner
	}
	attrs := []attribute.KeyValue{attribute.String("error.type", fmt.Sprintf("%T", cause))}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		attrs = append(attrs, attribute.String("db.response.status_code", pgErr.Code))
	}
	span.SetAttributes(attrs...)
}
