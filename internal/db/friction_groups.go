package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/friction"
)

var ErrFrictionGroupsUnavailable = errors.New("error groups are unavailable on this schema; upgrade the writable archive or push to upgrade the PostgreSQL replica")

type FrictionErrorGroupReader interface {
	FrictionErrorGroups(ctx context.Context, sessionID string, limit int) (FrictionErrorGroupReport, error)
}

// FrictionErrorGroupReport reports coverage in the selected live sessions,
// along with the highest-ranked groups of current error findings.
type FrictionErrorGroupReport struct {
	PendingSessions int                  `json:"pending_sessions"`
	SkippedSessions int                  `json:"skipped_sessions"`
	Groups          []FrictionErrorGroup `json:"groups"`
}

type FrictionErrorGroup struct {
	GroupKey        string             `json:"group_key,omitempty"`
	ToolName        string             `json:"tool_name"`
	Title           string             `json:"title"`
	OccurrenceCount int                `json:"occurrence_count"`
	SessionCount    int                `json:"session_count"`
	References      []FrictionErrorRef `json:"references"`
}

type FrictionErrorRef struct {
	SessionID      string     `json:"session_id"`
	MessageOrdinal int        `json:"message_ordinal"`
	CallIndex      int        `json:"call_index"`
	OccurredAt     *time.Time `json:"occurred_at,omitempty"`
}

const MaxFrictionErrorReferences = 100

// FrictionErrorGroups reads the archive without starting a backfill. Old
// read-only archives continue to serve existing findings and patterns.
func (db *DB) FrictionErrorGroups(ctx context.Context, sessionID string, limit int) (FrictionErrorGroupReport, error) {
	release, err := db.acquireBulkRead(ctx)
	if err != nil {
		return FrictionErrorGroupReport{}, err
	}
	defer release()
	reader := db.getReader()
	var hasKey bool
	if err = reader.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pragma_table_info('friction_findings') WHERE name = 'error_group_key'
	)`).Scan(&hasKey); err != nil {
		return FrictionErrorGroupReport{}, fmt.Errorf("checking friction group support: %w", err)
	}
	if !hasKey {
		return FrictionErrorGroupReport{}, ErrFrictionGroupsUnavailable
	}
	return ReadFrictionErrorGroups(ctx, reader.QueryContext, false, sessionID, limit)
}

// ReadFrictionErrorGroups gives both stores the same one-statement snapshot.
// Count all distinct coordinates and sessions before limiting either groups or
// references. Each absent key gets its own coordinate-based bucket.
func ReadFrictionErrorGroups(
	ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error),
	pg bool, sessionID string, limit int,
) (FrictionErrorGroupReport, error) {
	rows, err := query(ctx, frictionErrorGroupsSQL(pg, sessionID != ""),
		friction.RulesVersion, friction.SkippedRulesVersion, sessionID,
		friction.ErrorGroupKeyPrefix, NormalizeFrictionLimit(limit), MaxFrictionErrorReferences)
	if err != nil {
		return FrictionErrorGroupReport{}, fmt.Errorf("querying friction error groups: %w", err)
	}
	defer rows.Close()
	report := FrictionErrorGroupReport{Groups: []FrictionErrorGroup{}}
	var previousBucket string
	for rows.Next() {
		var bucket, key, tool, title, session sql.NullString
		var ordinal, callIndex, occurrences, sessions sql.NullInt64
		var occurred any
		if err := rows.Scan(&report.PendingSessions, &report.SkippedSessions,
			&bucket, &key, &tool, &title, &session, &ordinal, &callIndex,
			&occurred, &occurrences, &sessions); err != nil {
			return FrictionErrorGroupReport{}, fmt.Errorf("scanning friction error group: %w", err)
		}
		if !bucket.Valid {
			continue // The coverage row is present even when there are no groups.
		}
		if len(report.Groups) == 0 || bucket.String != previousBucket {
			report.Groups = append(report.Groups, FrictionErrorGroup{
				GroupKey: key.String, ToolName: tool.String, Title: title.String,
				OccurrenceCount: int(occurrences.Int64), SessionCount: int(sessions.Int64),
			})
			previousBucket = bucket.String
		}
		ref := FrictionErrorRef{SessionID: session.String, MessageOrdinal: int(ordinal.Int64), CallIndex: int(callIndex.Int64)}
		switch ts := occurred.(type) {
		case time.Time:
			ref.OccurredAt = new(ts.UTC())
		case int64:
			ref.OccurredAt = new(time.UnixMicro(ts).UTC())
		}
		g := &report.Groups[len(report.Groups)-1]
		g.References = append(g.References, ref)
	}
	if err := rows.Err(); err != nil {
		return FrictionErrorGroupReport{}, fmt.Errorf("reading friction error groups: %w", err)
	}
	return report, nil
}

func frictionErrorGroupsSQL(pg, oneSession bool) string {
	// pgx drops sub-microsecond digits when writing TIMESTAMPTZ. Use the
	// same precision for ranking and reference times, without rewriting
	// SQLite findings or requiring old replicas to recover lost digits.
	timeSort := "agentsview_timestamp_unix_micro(coalesce(ff.occurred_at, ''))"
	collation := "BINARY"
	validCall := `EXISTS (SELECT 1 FROM messages m JOIN tool_calls tc ON tc.message_id = m.id
		WHERE m.session_id = ff.session_id AND m.ordinal = ff.message_ordinal AND tc.call_index = ff.call_index)`
	scope := ""
	if pg {
		timeSort = "ff.occurred_at"
		collation = `"C"`
		validCall = `EXISTS (SELECT 1 FROM tool_calls tc JOIN messages m
			ON m.session_id = tc.session_id AND m.ordinal = tc.message_ordinal
			WHERE tc.session_id = ff.session_id AND tc.message_ordinal = ff.message_ordinal AND tc.call_index = ff.call_index)`
		scope = " AND provenance_kind <> 'raw'"
	}
	if oneSession {
		scope += " AND id = (SELECT session_filter FROM settings)"
	}
	return strings.NewReplacer(
		"@time@", timeSort, "@collate@", collation, "@valid@", validCall, "@scope@", scope,
	).Replace(`
WITH settings AS (
	SELECT CAST($1 AS TEXT) AS current_version, CAST($2 AS TEXT) AS skipped_version,
		CAST($3 AS TEXT) AS session_filter, CAST($4 AS TEXT) AS key_prefix
), scoped AS (
	SELECT id, friction_rules_version FROM sessions WHERE deleted_at IS NULL @scope@
), coverage AS (
	SELECT count(CASE WHEN friction_rules_version NOT IN (current_version, skipped_version) THEN 1 END) AS pending,
	       count(CASE WHEN friction_rules_version = skipped_version THEN 1 END) AS skipped
	FROM scoped CROSS JOIN settings
), error_rows AS (
	SELECT ff.session_id, ff.message_ordinal, ff.call_index, ff.tool_name, ff.title, @time@ AS sort_at,
		CASE WHEN substr(ff.error_group_key, 1, length(key_prefix)) = key_prefix THEN ff.error_group_key END AS group_key,
		row_number() OVER (PARTITION BY ff.session_id COLLATE @collate@, ff.message_ordinal, ff.call_index
			ORDER BY ff.seq, ff.id) AS coordinate_rank
	FROM friction_findings ff JOIN scoped s ON s.id = ff.session_id CROSS JOIN settings
	WHERE ff.kind = 'error' AND ff.rules_version = current_version AND s.friction_rules_version = current_version
		AND ff.message_ordinal >= 0 AND ff.call_index >= 0 AND @valid@
), calls AS (
	SELECT *, coalesce(group_key, 'call:' || session_id || ':' || message_ordinal || ':' || call_index)
		COLLATE @collate@ AS bucket
	FROM error_rows WHERE coordinate_rank = 1
), top_groups AS (
	SELECT bucket, count(*) AS occurrence_count, count(DISTINCT session_id COLLATE @collate@) AS session_count, max(sort_at) AS latest
	FROM calls GROUP BY bucket
	ORDER BY occurrence_count DESC, latest DESC NULLS LAST, bucket COLLATE @collate@
	LIMIT $5
), ranked AS (
	SELECT c.*, g.occurrence_count, g.session_count, g.latest,
		row_number() OVER (PARTITION BY c.bucket
			ORDER BY c.sort_at DESC NULLS LAST, c.session_id COLLATE @collate@, c.message_ordinal, c.call_index) AS ref_rank
	FROM calls c JOIN top_groups g ON g.bucket = c.bucket
)
SELECT pending, skipped, r.bucket, r.group_key, r.tool_name, r.title, r.session_id, r.message_ordinal,
	r.call_index, r.sort_at, r.occurrence_count, r.session_count
FROM coverage LEFT JOIN ranked r ON r.ref_rank <= $6
ORDER BY r.occurrence_count DESC, r.latest DESC NULLS LAST, r.bucket COLLATE @collate@, r.ref_rank`)
}
