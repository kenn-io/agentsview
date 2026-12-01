package db

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	MaxFrictionLookupText      = 64 << 10
	DefaultFrictionLookupLimit = 20
	MaxFrictionLookupLimit     = 100
)

var ErrInvalidFrictionLookup = errors.New("invalid friction lookup")

// FrictionLookupQuery searches the stored text of individual tool failures.
type FrictionLookupQuery struct {
	Text  string `json:"text" minLength:"1" maxLength:"65536" doc:"Case-sensitive literal substring of the stored error text"`
	Tool  string `json:"tool,omitempty" maxLength:"256" doc:"Exact tool name; omit to search across tools"`
	Limit int    `json:"limit,omitempty" minimum:"0" maximum:"100" doc:"Maximum matching failures (default 20)"`
}

func (q FrictionLookupQuery) Validate() error {
	if len(q.Text) > MaxFrictionLookupText || strings.TrimSpace(q.Text) == "" || strings.ContainsRune(q.Text, 0) {
		return fmt.Errorf("%w: text must be nonblank, at most %d bytes, and contain no NUL", ErrInvalidFrictionLookup, MaxFrictionLookupText)
	}
	if len(q.Tool) > 256 || strings.ContainsRune(q.Tool, 0) {
		return fmt.Errorf("%w: tool must be at most 256 bytes and contain no NUL", ErrInvalidFrictionLookup)
	}
	if q.Limit < 0 || q.Limit > MaxFrictionLookupLimit {
		return fmt.Errorf("%w: limit must be between 0 and %d", ErrInvalidFrictionLookup, MaxFrictionLookupLimit)
	}
	return nil
}

// FrictionLookupResult contains up to the requested number of individual failures.
type FrictionLookupResult struct {
	Occurrences []FrictionErrorOccurrence `json:"occurrences"`
}

type FrictionErrorOccurrence struct {
	SessionID      string     `json:"session_id"`
	FailingOrdinal int        `json:"failing_ordinal" doc:"Ordinal of the message containing the failed tool call"`
	CallIndex      int        `json:"call_index" doc:"Zero-based tool call index within that message"`
	ToolName       string     `json:"tool_name"`
	Text           string     `json:"text" doc:"Stored error text, which may be truncated by the detector"`
	OccurredAt     *time.Time `json:"occurred_at"`
	WebURL         string     `json:"web_url,omitempty"`
}

func (d *DB) LookupFrictionErrors(ctx context.Context, q FrictionLookupQuery) (*FrictionLookupResult, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	release, err := d.acquireBulkRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return QueryFrictionErrors(ctx, d.getReader().QueryContext, SQLiteQueryDialect(), q)
}

// QueryFrictionErrors is the read shared by the SQLite archive and PostgreSQL
// mirror. Stale findings can still serve existing digests, but cannot identify
// a tool call after the session's transcript invalidates its review marker.
func QueryFrictionErrors(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), dialect QueryDialect, q FrictionLookupQuery) (*FrictionLookupResult, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	b := NewQueryBuilder(dialect, 0)
	match := dialect.Position("ff.text", b.Add(q.Text)) + " > 0"
	if q.Tool != "" {
		match += " AND ff.tool_name = " + b.Add(q.Tool)
	}
	sortAt := "ff.occurred_at"
	if dialect.name == "sqlite" {
		// SQLite stores RFC3339Nano text; strip Z so exact seconds sort before their fractions.
		sortAt = "NULLIF(rtrim(ff.occurred_at, 'Z'), '')"
	}
	limit := b.Add(cmp.Or(q.Limit, DefaultFrictionLookupLimit))
	rows, err := query(ctx, `
		SELECT ff.session_id, ff.message_ordinal, ff.call_index, ff.tool_name, ff.text, ff.occurred_at
		FROM friction_findings ff JOIN sessions s ON s.id = ff.session_id
		WHERE s.deleted_at IS NULL AND ff.kind = 'error'
		  AND s.friction_rules_version = ff.rules_version
		  AND ff.message_ordinal IS NOT NULL AND ff.call_index IS NOT NULL
		  AND `+match+`
		ORDER BY `+sortAt+` DESC NULLS LAST, ff.session_id, ff.seq DESC, ff.id DESC
		LIMIT `+limit, b.Args()...)
	if err != nil {
		return nil, fmt.Errorf("looking up friction errors: %w", err)
	}
	defer rows.Close()

	out := &FrictionLookupResult{Occurrences: []FrictionErrorOccurrence{}}
	for rows.Next() {
		var o FrictionErrorOccurrence
		var occurred sql.NullString
		if err := rows.Scan(&o.SessionID, &o.FailingOrdinal, &o.CallIndex, &o.ToolName, &o.Text, &occurred); err != nil {
			return nil, fmt.Errorf("scanning friction lookup: %w", err)
		}
		if occurred.String != "" {
			at, err := parseFrictionTime(occurred.String)
			if err != nil {
				return nil, err
			}
			o.OccurredAt = new(at.UTC())
		}
		out.Occurrences = append(out.Occurrences, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading friction lookup: %w", err)
	}
	return out, nil
}
