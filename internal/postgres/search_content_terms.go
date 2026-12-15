package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"go.kenn.io/agentsview/internal/db"
)

var tracer = otel.Tracer("go.kenn.io/agentsview/internal/postgres")

// searchContentTermsPG runs terms mode against PostgreSQL. A probe counts
// each term's messages and the messages in scope to plan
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
	ctx, span := tracer.Start(ctx, "postgres.search_content_terms", trace.WithAttributes(
		attribute.Int("search.terms", len(terms)),
		attribute.Int("search.limit", f.Limit),
		attribute.Int("search.cursor", f.Cursor),
		attribute.String("search.scope", f.Scope),
		attribute.Bool("db.cockroach", s.cockroach),
	))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.SetAttributes(attribute.Int("search.matches", len(page.Matches)))
		span.End()
	}()
	if s.readTx == nil {
		tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return db.ContentSearchPage{}, err
		}
		defer func() { _ = tx.Rollback() }()
		if !s.cockroach {
			// The planner's cost estimates for this query rest on ILIKE
			// row counts pg_trgm cannot estimate, and its message
			// eligibility expressions are large, so JIT compilation
			// can cost more than the query itself.
			if _, err := tx.ExecContext(ctx, "SET LOCAL jit = off"); err != nil {
				return db.ContentSearchPage{}, fmt.Errorf("pg terms search: %w", err)
			}
		}
		s = s.readView(tx)
	}
	// CockroachDB has no trigram indexes, so the probe would scan messages
	// once per term.
	var hits []int64
	if !s.cockroach {
		hits, err = s.termsProbeHits(ctx, f, terms)
		if err != nil {
			return db.ContentSearchPage{}, err
		}
		if slices.Contains(hits[:len(terms)], 0) {
			return f.Page([]db.ContentMatch{}), nil
		}
	}
	plan := db.PlanTermsPG(terms, hits)
	span.SetAttributes(
		attribute.Int("search.anchor_term", plan.Anchor),
		attribute.Bool("search.scan_scope", plan.ScanScope),
	)
	query, args := db.BuildTermsSearchSQLPG(f, terms, plan, s.sessionDialect())
	ctx, querySpan := tracer.Start(ctx, "postgres.search_content_terms.query")
	defer querySpan.End()
	rows, err := s.pg.QueryContext(ctx, s.latin1SearchSQL(query), args...)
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

// termsProbeHits returns db.BuildTermsProbeSQLPG's capped hit count per
// term followed by the scope's message count.
func (s *Store) termsProbeHits(
	ctx context.Context, f db.ContentSearchFilter, terms []string,
) ([]int64, error) {
	ctx, span := tracer.Start(ctx, "postgres.search_content_terms.probe")
	defer span.End()
	query, args := db.BuildTermsProbeSQLPG(f, terms, s.sessionDialect())
	hits := make([]int64, len(terms)+1)
	dest := make([]any, len(hits))
	for i := range hits {
		dest[i] = &hits[i]
	}
	if err := s.pg.QueryRowContext(ctx, s.latin1SearchSQL(query), args...).Scan(dest...); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("pg terms probe: %w", err)
	}
	span.SetAttributes(
		attribute.Int64Slice("search.term_hits", hits[:len(terms)]),
		attribute.Int64("search.scope_messages", hits[len(terms)]),
	)
	return hits, nil
}
