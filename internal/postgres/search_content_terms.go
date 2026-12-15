package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"go.kenn.io/agentsview/internal/db"
)

// tracer returns the tracer of the current global provider, which
// OpenTelemetry setup may replace after this package loads.
func tracer() trace.Tracer {
	return otel.Tracer("go.kenn.io/agentsview/internal/postgres")
}

// jitResetTimeout bounds restoring a borrowed transaction's JIT setting.
const jitResetTimeout = 5 * time.Second

// searchContentTermsPG runs terms mode against PostgreSQL. A probe counts
// the messages in scope and, for a large scope, each term's messages to plan
// db.BuildTermsSearchSQLPG, and ends the search early when a term occurs
// nowhere.
func (s *Store) searchContentTermsPG(
	ctx context.Context, f db.ContentSearchFilter,
) (page db.ContentSearchPage, err error) {
	if err := db.ValidateTermsFilter(f); err != nil {
		return db.ContentSearchPage{}, err
	}
	terms := db.ParseContentSearchTerms(f.Pattern)
	if len(terms) == 0 {
		return db.ContentSearchPage{}, nil
	}
	ctx, span := tracer().Start(ctx, "postgres.search_content_terms", trace.WithAttributes(
		attribute.Int("search.terms", len(terms)),
		attribute.Int("search.limit", f.Limit),
		attribute.Int("search.cursor", f.Cursor),
		attribute.String("search.scope", f.Scope),
		attribute.Bool("db.cockroach", s.cockroach),
	))
	defer func() {
		if err != nil {
			recordSpanError(span, err)
		}
		span.SetAttributes(attribute.Int("search.matches", len(page.Matches)))
		span.End()
	}()
	borrowed := s.readTx != nil
	if !borrowed {
		// One snapshot keeps the probe's counts true for the query.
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
	// CockroachDB has no trigram indexes, so the probe would scan messages
	// once per term.
	var counts []db.TermsCountPG
	var scopeMessages, archiveMessages int64
	if !s.cockroach {
		counts, scopeMessages, archiveMessages, err = s.termsProbe(ctx, f, terms)
		if err != nil {
			return db.ContentSearchPage{}, err
		}
		if slices.ContainsFunc(counts, func(c db.TermsCountPG) bool { return c.Hits == 0 }) {
			return f.Page([]db.ContentMatch{}), nil
		}
	}
	plan := db.PlanTermsPG(terms, counts, scopeMessages, archiveMessages)
	span.SetAttributes(
		attribute.Int("search.anchor_term", plan.Anchor),
		attribute.Bool("search.scan_scope", plan.ScanScope),
	)
	query, args := db.BuildTermsSearchSQLPG(f, terms, plan, s.sessionDialect())
	ctx, querySpan := tracer().Start(ctx, "postgres.search_content_terms.query")
	defer func() {
		if err != nil {
			recordSpanError(querySpan, err)
		}
		querySpan.End()
	}()
	rows, err := s.pg.QueryContext(ctx, s.latin1SearchSQL(query), oneShotPlan(args)...)
	if err != nil {
		return db.ContentSearchPage{}, fmt.Errorf("pg terms search: %w", err)
	}
	defer rows.Close()
	var timestamp *time.Time
	return db.ScanTermsMatches(rows, f, terms, &timestamp, func() string {
		if timestamp == nil {
			return ""
		}
		return FormatISO8601(*timestamp)
	})
}

// termsProbe returns how many messages the scope holds and, when the scope
// holds more than db.TermsRareHitsPG, each indexable term's capped hit count
// (-1 for a term the trigram index cannot serve). It skips the archive-wide
// counts for a small scope, which is cheaper to read than to probe, and when
// the trigram index is missing, since each count would then read the
// archive.
func (s *Store) termsProbe(
	ctx context.Context, f db.ContentSearchFilter, terms []string,
) (counts []db.TermsCountPG, scopeMessages, archiveMessages int64, err error) {
	ctx, span := tracer().Start(ctx, "postgres.search_content_terms.probe")
	defer func() {
		if err != nil {
			recordSpanError(span, err)
		}
		span.End()
	}()
	query, args := db.BuildTermsScopeSizeSQLPG(f, s.sessionDialect())
	var indexed bool
	if err := s.pg.QueryRowContext(ctx, query, oneShotPlan(args)...).Scan(&scopeMessages, &archiveMessages, &indexed); err != nil {
		return nil, 0, 0, fmt.Errorf("pg terms scope size: %w", err)
	}
	span.SetAttributes(
		attribute.Int64("search.scope_messages", scopeMessages),
		attribute.Int64("search.archive_messages", archiveMessages),
		attribute.Bool("search.trigram_index", indexed),
	)
	if scopeMessages <= db.TermsRareHitsPG || !indexed {
		return nil, scopeMessages, archiveMessages, nil
	}
	counts = make([]db.TermsCountPG, len(terms))
	var probed []string
	var dest []any
	for i, term := range terms {
		counts[i].Hits = -1
		if db.TermsIndexablePG(term) {
			probed = append(probed, term)
			dest = append(dest, &counts[i].Hits)
		}
	}
	if err := s.countTerms(ctx, probed, dest, db.TermsRareHitsPG); err != nil {
		return nil, 0, 0, err
	}
	// Terms tied at the cap may differ by orders of magnitude, and the
	// scope is too large to read directly, so count them again further.
	// A term counted below the cap already anchors.
	var capped []string
	var cappedDest []any
	settled := false
	for i, term := range terms {
		switch {
		case counts[i].Hits > db.TermsRareHitsPG:
			counts[i].Capped = true
			capped = append(capped, term)
			cappedDest = append(cappedDest, &counts[i].Hits)
		case counts[i].Hits >= 0:
			settled = true
		}
	}
	if !settled && len(capped) > 1 && scopeMessages > db.TermsRecountCapPG {
		if err := s.countTerms(ctx, capped, cappedDest, db.TermsRecountCapPG); err != nil {
			return nil, 0, 0, err
		}
		for i := range counts {
			if counts[i].Capped {
				counts[i].Capped = counts[i].Hits > db.TermsRecountCapPG
			}
		}
	}
	hits := make([]int64, len(counts))
	for i, count := range counts {
		hits[i] = count.Hits
	}
	span.SetAttributes(attribute.Int64Slice("search.term_hits", hits))
	return counts, scopeMessages, archiveMessages, nil
}

// countTerms scans db.BuildTermsProbeSQLPG's counts for terms into dest.
func (s *Store) countTerms(ctx context.Context, terms []string, dest []any, limit int) error {
	if len(terms) == 0 {
		return nil
	}
	query, args := db.BuildTermsProbeSQLPG(terms, limit)
	if err := s.pg.QueryRowContext(ctx, s.latin1SearchSQL(query), oneShotPlan(args)...).Scan(dest...); err != nil {
		return fmt.Errorf("pg terms probe: %w", err)
	}
	return nil
}

// disableJIT turns off JIT compilation for the rest of the read transaction
// and returns a function that restores the previous setting, for a borrowed
// transaction the caller shares with other reads. The terms query's cost
// estimates rest on ILIKE row counts pg_trgm cannot estimate, and its message
// eligibility expressions are large, so JIT compilation can cost more than
// the query itself.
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

// oneShotPlan makes pgx plan a terms search query for its actual arguments.
// pgx otherwise caches prepared statements, and after five runs PostgreSQL
// may switch to a generic plan, which cannot see whether a search term has
// trigrams or how many messages a scope holds.
func oneShotPlan(args []any) []any {
	return append([]any{pgx.QueryExecModeDescribeExec}, args...)
}
