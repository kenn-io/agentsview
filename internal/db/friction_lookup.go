package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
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

var (
	ErrInvalidFrictionLookup = errors.New("invalid friction lookup")
	frictionLookupKey        = regexp.MustCompile(`^(ek1:[0-9a-fA-F]{64}:[0-9a-fA-F]{64}|fl1:[0-9a-fA-F]{64})$`)
)

// FrictionLookupQuery matches archived tool errors by text, stable key or filing fingerprint.
type FrictionLookupQuery struct {
	Text  string `json:"text" minLength:"1" maxLength:"65536" doc:"Error text, exact ek1 error key, or exact fl1 fingerprint"`
	Tool  string `json:"tool,omitempty" doc:"Exact tool name; omit to search across tools"`
	Limit int    `json:"limit,omitempty" minimum:"0" maximum:"100" doc:"Maximum patterns and occurrence references, each (default 20)"`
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

// FrictionLookupResult contains matching groups and recent references from those groups.
type FrictionLookupResult struct {
	Patterns    []FrictionErrorPattern    `json:"patterns"`
	Occurrences []FrictionErrorOccurrence `json:"occurrences"`
}

type FrictionErrorPattern struct {
	Fingerprint     string `json:"fingerprint" doc:"Filing fingerprint of the most recent matching finding"`
	ErrorKey        string `json:"error_key,omitempty"`
	ToolName        string `json:"tool_name"`
	Title           string `json:"title"`
	OccurrenceCount int    `json:"occurrence_count"`
	SessionCount    int    `json:"session_count"`
	LastSeenDate    string `json:"last_seen_date,omitempty"`
}

type FrictionErrorOccurrence struct {
	Fingerprint    string     `json:"fingerprint" doc:"Representative fingerprint of the matched pattern"`
	ErrorKey       string     `json:"error_key,omitempty"`
	SessionID      string     `json:"session_id"`
	FailingOrdinal int        `json:"failing_ordinal"`
	CallIndex      *int       `json:"call_index,omitempty"`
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
	hasKey := true
	if d.ReadOnly() {
		// A cold CLI open may precede the writable schema upgrade.
		if err := reader.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pragma_table_info('friction_findings') WHERE name = 'error_key')`).Scan(&hasKey); err != nil {
			return nil, fmt.Errorf("checking friction lookup schema: %w", err)
		}
	}
	return QueryFrictionErrors(ctx, reader.QueryContext, SQLiteQueryDialect(), q, hasKey)
}

// QueryFrictionErrors shares the bounded lookup between the archive and its
// PostgreSQL mirror. Old read-only schemas support fingerprint and literal matching.
func QueryFrictionErrors(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), dialect QueryDialect, q FrictionLookupQuery, hasKey bool) (*FrictionLookupResult, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	q.Text = strings.TrimSpace(q.Text)
	if q.Limit == 0 {
		q.Limit = DefaultFrictionLookupLimit
	}
	if frictionLookupKey.MatchString(q.Text) {
		if strings.HasPrefix(q.Text, "fl1:") {
			return queryFrictionErrors(ctx, query, dialect, q, hasKey, lookupFingerprint)
		}
		if !hasKey {
			return emptyFrictionLookup(), nil
		}
		return queryFrictionErrors(ctx, query, dialect, q, true, lookupExactKey)
	}
	if hasKey {
		out, err := queryFrictionErrors(ctx, query, dialect, q, true, lookupKeyPrefix)
		if err != nil || len(out.Patterns) != 0 {
			return out, err
		}
	}
	return queryFrictionErrors(ctx, query, dialect, q, hasKey, lookupText)
}

type frictionLookupMode int

const (
	lookupFingerprint frictionLookupMode = iota
	lookupExactKey
	lookupKeyPrefix
	lookupText
)

func queryFrictionErrors(ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error), dialect QueryDialect, q FrictionLookupQuery, hasKey bool, mode frictionLookupMode) (*FrictionLookupResult, error) {
	b := NewQueryBuilder(dialect, 0)
	var match string
	switch mode {
	case lookupFingerprint:
		match = "ff.fingerprint = " + b.Add(strings.ToLower(q.Text))
	case lookupExactKey:
		key := strings.ToLower(q.Text)
		match = frictionErrorKeyPrefixSQL + " = " + b.Add(key[:68]) + " AND ff.error_key = " + b.Add(key)
	case lookupKeyPrefix:
		match = frictionErrorKeyPrefixSQL + " = " + b.Add(friction.ErrorKeyPrefix(q.Text))
	case lookupText:
		match = dialect.Position("ff.text", b.Add(q.Text)) + " > 0"
	}
	if q.Tool != "" {
		match += " AND ff.tool_name = " + b.Add(q.Tool)
	}
	errorKey := "ff.error_key"
	if !hasKey {
		errorKey = "CAST('' AS TEXT)"
	}
	sortAt := "ff.occurred_at"
	if dialect.emptyStringIsNull {
		// RFC3339Nano omits the fractional suffix for exact seconds. Without
		// the trailing Z, a whole second sorts before its fractions.
		sortAt = "NULLIF(rtrim(ff.occurred_at, 'Z'), '')"
	}
	patternLimit, occurrenceLimit := b.Add(q.Limit), b.Add(q.Limit)
	rows, err := query(ctx, `
		WITH matches AS (
			SELECT ff.id, ff.seq, ff.session_id, ff.message_ordinal, ff.call_index, ff.tool_name,
			       ff.title, ff.fingerprint, ff.occurred_at, `+sortAt+` AS sort_at,
			       `+errorKey+` AS error_key,
			       CASE WHEN `+errorKey+` = '' THEN ff.fingerprint ELSE '' END AS legacy_key,
			       s.friction_rules_version = ff.rules_version AS coordinates_current
			FROM friction_findings ff JOIN sessions s ON s.id = ff.session_id
			WHERE s.deleted_at IS NULL AND ff.kind = 'error' AND `+match+`
		), ranked AS (
			SELECT *, ROW_NUMBER() OVER (PARTITION BY tool_name, error_key, legacy_key
				ORDER BY sort_at DESC NULLS LAST, session_id, seq DESC, id DESC) AS rank
			FROM matches
		), grouped AS (
			SELECT tool_name, error_key, legacy_key,
			       MAX(CASE WHEN rank = 1 THEN fingerprint END) AS fingerprint,
			       MAX(CASE WHEN rank = 1 THEN title END) AS title,
			       MAX(CASE WHEN rank = 1 THEN occurred_at END) AS last_seen,
			       MAX(sort_at) AS latest, COUNT(*) AS occurrences,
			       COUNT(DISTINCT session_id) AS sessions
			FROM ranked GROUP BY tool_name, error_key, legacy_key
		), patterns AS (
			SELECT *, ROW_NUMBER() OVER (ORDER BY latest DESC NULLS LAST, tool_name, error_key, legacy_key) AS position
			FROM grouped ORDER BY position LIMIT `+patternLimit+`
		), occurrences AS (
			SELECT m.session_id, m.message_ordinal, m.call_index, m.occurred_at, p.error_key, p.fingerprint,
			       ROW_NUMBER() OVER (ORDER BY m.sort_at DESC NULLS LAST, m.session_id, m.seq DESC, m.id DESC) AS position
			FROM matches m JOIN patterns p USING (tool_name, error_key, legacy_key)
			WHERE m.coordinates_current AND m.message_ordinal IS NOT NULL
			ORDER BY position LIMIT `+occurrenceLimit+`
		)
		SELECT 0 AS section, position, tool_name, error_key, fingerprint, title, last_seen, occurrences, sessions,
		       NULL AS session_id, NULL AS message_ordinal, NULL AS call_index
		FROM patterns
		UNION ALL
		SELECT 1, position, NULL, error_key, fingerprint, NULL, occurred_at, NULL, NULL,
		       session_id, message_ordinal, call_index FROM occurrences
		ORDER BY section, position`, b.Args()...)
	if err != nil {
		return nil, fmt.Errorf("looking up friction errors: %w", err)
	}
	defer rows.Close()
	return scanFrictionLookup(rows)
}

func emptyFrictionLookup() *FrictionLookupResult {
	return &FrictionLookupResult{Patterns: []FrictionErrorPattern{}, Occurrences: []FrictionErrorOccurrence{}}
}

func scanFrictionLookup(rows *sql.Rows) (*FrictionLookupResult, error) {
	out := emptyFrictionLookup()
	for rows.Next() {
		var section int
		var tool, title, last, session sql.NullString
		var key, fingerprint string
		var occurrences, sessions, ordinal, callIndex sql.NullInt64
		if err := rows.Scan(&section, new(int), &tool, &key, &fingerprint, &title, &last, &occurrences, &sessions,
			&session, &ordinal, &callIndex); err != nil {
			return nil, fmt.Errorf("scanning friction lookup: %w", err)
		}
		var at *time.Time
		if last.String != "" {
			t, err := parseFrictionTime(last.String)
			if err != nil {
				return nil, err
			}
			at = new(t.UTC())
		}
		if section == 0 {
			var date string
			if at != nil {
				date = at.Format(time.DateOnly)
			}
			out.Patterns = append(out.Patterns, FrictionErrorPattern{
				ToolName: tool.String, ErrorKey: key, Fingerprint: fingerprint,
				Title: title.String, LastSeenDate: date, OccurrenceCount: int(occurrences.Int64),
				SessionCount: int(sessions.Int64),
			})
			continue
		}
		o := FrictionErrorOccurrence{
			Fingerprint: fingerprint, ErrorKey: key, SessionID: session.String,
			FailingOrdinal: int(ordinal.Int64), OccurredAt: at,
		}
		if callIndex.Valid {
			o.CallIndex = new(int(callIndex.Int64))
		}
		out.Occurrences = append(out.Occurrences, o)
	}
	return out, rows.Err()
}
