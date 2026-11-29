package db

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/friction"
)

const (
	MaxFrictionLookupText      = 64 << 10
	DefaultFrictionLookupLimit = 20
	MaxFrictionLookupLimit     = 100
)

const frictionErrorKeyPrefixSQL = `substr(error_key, 1, 68)` // "ek1:" plus a SHA-256 hex digest

const FrictionErrorLookupIndexSQL = `CREATE INDEX IF NOT EXISTS idx_friction_error_lookup
	ON friction_findings (` + frictionErrorKeyPrefixSQL + `, tool_name) WHERE kind = 'error'`

var ErrInvalidFrictionLookup = errors.New("invalid friction lookup")

// FrictionLookupQuery matches archived tool errors by result text or fingerprint.
type FrictionLookupQuery struct {
	Text  string `json:"text" minLength:"1" maxLength:"65536" doc:"Error text or exact fl1 fingerprint"`
	Tool  string `json:"tool,omitempty" doc:"Exact tool name; omit to match across tools"`
	Limit int    `json:"limit,omitempty" minimum:"0" maximum:"100" doc:"Maximum patterns and maximum repairs, separately (default 20)"`
}

func (q FrictionLookupQuery) Validate() error {
	if len(q.Text) > MaxFrictionLookupText || friction.CleanErrorText(q.Text) == "" || strings.ContainsRune(q.Text, 0) {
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

// FrictionLookupResult contains matching error groups and the most recent
// repair windows across those groups. Both lists have their own limit.
type FrictionLookupResult struct {
	Patterns []FrictionErrorPattern `json:"patterns"`
	Repairs  []FrictionErrorRepair  `json:"repairs"`
}

type FrictionErrorPattern struct {
	Fingerprint     string `json:"fingerprint" doc:"Filing fingerprint of the most recent matching finding"`
	ErrorKey        string `json:"error_key,omitempty"`
	ToolName        string `json:"tool_name"`
	Title           string `json:"title"`
	OccurrenceCount int    `json:"occurrence_count"`
	SessionCount    int    `json:"session_count"`
	LastSeenDate    string `json:"last_seen_date,omitempty"`
	RepairedCount   int    `json:"repaired_count"`
}

type FrictionErrorRepair struct {
	Fingerprint    string     `json:"fingerprint" doc:"Representative fingerprint of the matched pattern"`
	ErrorKey       string     `json:"error_key,omitempty"`
	SessionID      string     `json:"session_id"`
	FailingOrdinal int        `json:"failing_ordinal"`
	RepairOrdinal  int        `json:"repair_ordinal"`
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
	reader := d.getReader()
	current := true
	if d.ReadOnly() {
		// A cold CLI open may precede the writable schema upgrade.
		if err := reader.QueryRowContext(ctx, `SELECT count(*) = 2 FROM pragma_table_info('friction_findings')
			WHERE name IN ('error_key', 'repair_ordinal')`).Scan(&current); err != nil {
			return nil, fmt.Errorf("checking friction lookup schema: %w", err)
		}
	}
	return QueryFrictionErrors(ctx, reader.QueryContext, SQLiteQueryDialect(), q, current)
}

// QueryFrictionErrors shares the bounded lookup between the archive and its
// PostgreSQL mirror. On old read-only schemas, only legacy matching is possible.
func QueryFrictionErrors(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), dialect QueryDialect, q FrictionLookupQuery, current bool) (*FrictionLookupResult, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	q.Text = strings.TrimSpace(q.Text)
	if q.Limit == 0 {
		q.Limit = DefaultFrictionLookupLimit
	}
	if digest, ok := strings.CutPrefix(q.Text, "fl1:"); ok && len(digest) == 64 {
		if _, err := hex.DecodeString(digest); err == nil {
			return queryFrictionErrors(ctx, query, dialect, q, current, lookupFingerprint)
		}
	}
	if current {
		out, err := queryFrictionErrors(ctx, query, dialect, q, true, lookupErrorKey)
		if err != nil || len(out.Patterns) != 0 {
			return out, err
		}
	}
	return queryFrictionErrors(ctx, query, dialect, q, current, lookupText)
}

type frictionLookupMode int

const (
	lookupFingerprint frictionLookupMode = iota
	lookupErrorKey
	lookupText
)

func queryFrictionErrors(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), dialect QueryDialect, q FrictionLookupQuery, current bool, mode frictionLookupMode) (*FrictionLookupResult, error) {
	b := NewQueryBuilder(dialect, 0)
	var match string
	switch mode {
	case lookupFingerprint:
		match = "ff.fingerprint = " + b.Add(strings.ToLower(q.Text))
	case lookupErrorKey:
		prefix := friction.ErrorKeyPrefix(q.Text)
		if prefix == "" {
			return nil, fmt.Errorf("%w: empty error signature", ErrInvalidFrictionLookup)
		}
		match = frictionErrorKeyPrefixSQL + " = " + b.Add(prefix)
	case lookupText:
		match = dialect.Position("ff.text", b.Add(q.Text)) + " > 0"
	}
	if q.Tool != "" {
		match += " AND ff.tool_name = " + b.Add(q.Tool)
	}
	// Transcript writes clear the rules marker before asynchronous review.
	// Keep the old error searchable but withhold its stale coordinates.
	errorKey := "ff.error_key"
	repair := "CASE WHEN s.friction_rules_version = ff.rules_version THEN ff.repair_ordinal END"
	if !current {
		errorKey, repair = "CAST('' AS TEXT)", "CAST(NULL AS INTEGER)"
	}
	sortAt := "ff.occurred_at"
	if dialect.emptyStringIsNull {
		// RFC3339Nano omits the fractional suffix for exact seconds. Without
		// the trailing Z, a whole second sorts before its fractions.
		sortAt = "NULLIF(rtrim(ff.occurred_at, 'Z'), '')"
	}
	patternLimit, repairLimit := b.Add(q.Limit), b.Add(q.Limit)
	rows, err := query(ctx, `
		WITH matches AS (
			SELECT ff.id, ff.session_id, ff.message_ordinal, ff.tool_name,
			       ff.title, ff.fingerprint, ff.occurred_at, `+sortAt+` AS sort_at,
			       `+errorKey+` AS error_key, `+repair+` AS repair_ordinal,
			       CASE WHEN `+errorKey+` = '' THEN ff.fingerprint ELSE '' END AS legacy_key
			FROM friction_findings ff JOIN sessions s ON s.id = ff.session_id
			WHERE s.deleted_at IS NULL AND ff.kind = 'error' AND `+match+`
		), ranked AS (
			SELECT *, ROW_NUMBER() OVER (PARTITION BY tool_name, error_key, legacy_key
				ORDER BY sort_at DESC NULLS LAST, session_id, id DESC) AS rank
			FROM matches
		), grouped AS (
			SELECT tool_name, error_key, legacy_key,
			       MAX(CASE WHEN rank = 1 THEN fingerprint END) AS fingerprint,
			       MAX(CASE WHEN rank = 1 THEN title END) AS title,
			       MAX(CASE WHEN rank = 1 THEN occurred_at END) AS last_seen,
			       MAX(sort_at) AS latest, COUNT(*) AS occurrences,
			       COUNT(DISTINCT session_id) AS sessions, COUNT(repair_ordinal) AS repaired
			FROM ranked GROUP BY tool_name, error_key, legacy_key
		), patterns AS (
			SELECT * FROM grouped
			ORDER BY latest DESC NULLS LAST, tool_name, error_key, legacy_key
			LIMIT `+patternLimit+`
		), repairs AS (
			SELECT m.session_id, m.message_ordinal, m.repair_ordinal, m.occurred_at, p.error_key, p.fingerprint,
			       ROW_NUMBER() OVER (ORDER BY m.sort_at DESC NULLS LAST, m.session_id, m.id DESC) AS position
			FROM matches m JOIN grouped p USING (tool_name, error_key, legacy_key)
			WHERE m.repair_ordinal IS NOT NULL AND m.message_ordinal IS NOT NULL
			ORDER BY position LIMIT `+repairLimit+`
		), results AS (
			SELECT 0 AS section, ROW_NUMBER() OVER (ORDER BY latest DESC NULLS LAST, tool_name, error_key, legacy_key) AS position,
			       tool_name, error_key, fingerprint, title, last_seen, occurrences, sessions, repaired,
			       NULL AS session_id, NULL AS message_ordinal, NULL AS repair_ordinal, NULL AS occurred_at
			FROM patterns
			UNION ALL
			SELECT 1, position, NULL, error_key, fingerprint, NULL, NULL, NULL, NULL, NULL,
			       session_id, message_ordinal, repair_ordinal, occurred_at FROM repairs
		)
		SELECT section, tool_name, error_key, fingerprint, title, last_seen, occurrences, sessions, repaired,
		       session_id, message_ordinal, repair_ordinal, occurred_at
		FROM results ORDER BY section, position`, b.Args()...)
	if err != nil {
		return nil, fmt.Errorf("looking up friction errors: %w", err)
	}
	defer rows.Close()
	return scanFrictionLookup(rows)
}

func scanFrictionLookup(rows *sql.Rows) (*FrictionLookupResult, error) {
	out := &FrictionLookupResult{Patterns: []FrictionErrorPattern{}, Repairs: []FrictionErrorRepair{}}
	for rows.Next() {
		var section int
		var tool, key, fingerprint, title, last, session, occurred sql.NullString
		var occurrences, sessions, repaired, failedOrd, repairOrd sql.NullInt64
		if err := rows.Scan(&section, &tool, &key, &fingerprint, &title, &last, &occurrences, &sessions,
			&repaired, &session, &failedOrd, &repairOrd, &occurred); err != nil {
			return nil, fmt.Errorf("scanning friction lookup: %w", err)
		}
		if section == 0 {
			var date string
			if last.String != "" {
				t, err := parseFrictionTime(last.String)
				if err != nil {
					return nil, err
				}
				date = t.UTC().Format(time.DateOnly)
			}
			out.Patterns = append(out.Patterns, FrictionErrorPattern{
				ToolName: tool.String, ErrorKey: key.String, Fingerprint: fingerprint.String,
				Title: title.String, LastSeenDate: date, OccurrenceCount: int(occurrences.Int64),
				SessionCount: int(sessions.Int64), RepairedCount: int(repaired.Int64),
			})
			continue
		}
		r := FrictionErrorRepair{
			Fingerprint: fingerprint.String, ErrorKey: key.String, SessionID: session.String,
			FailingOrdinal: int(failedOrd.Int64), RepairOrdinal: int(repairOrd.Int64),
		}
		if occurred.String != "" {
			t, err := parseFrictionTime(occurred.String)
			if err != nil {
				return nil, err
			}
			r.OccurredAt = new(t.UTC())
		}
		out.Repairs = append(out.Repairs, r)
	}
	return out, rows.Err()
}
