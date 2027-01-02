package frictiondb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
)

var ErrFrictionGroupsUnavailable = errors.New("error groups are unavailable on this schema; upgrade the writable archive or push to upgrade the PostgreSQL replica")

type FrictionErrorGroupReader interface {
	FrictionErrorGroups(ctx context.Context, sessionID string, limit int) ([]FrictionErrorGroup, error)
}

// FrictionErrorGroup is one group of current error findings, with the
// location of its most recent call.
type FrictionErrorGroup struct {
	GroupKey        string     `json:"group_key,omitempty"`
	ToolName        string     `json:"tool_name"`
	Title           string     `json:"title"`
	OccurrenceCount int        `json:"occurrence_count"`
	SessionCount    int        `json:"session_count"`
	SessionID       string     `json:"session_id"`
	MessageOrdinal  int        `json:"message_ordinal"`
	CallIndex       int        `json:"call_index"`
	OccurredAt      *time.Time `json:"occurred_at,omitempty"`
}

// FrictionErrorGroups reads the archive without starting a backfill. Old
// read-only archives continue to serve existing findings and patterns.
func (store *Friction) FrictionErrorGroups(ctx context.Context, sessionID string, limit int) ([]FrictionErrorGroup, error) {
	release, err := store.AcquireBulkRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	reader := store.Reader()
	var hasKey bool
	if err = reader.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pragma_table_info('friction_findings') WHERE name = 'error_group_key'
	)`).Scan(&hasKey); err != nil {
		return nil, fmt.Errorf("checking friction group support: %w", err)
	}
	if !hasKey {
		return nil, ErrFrictionGroupsUnavailable
	}
	return ReadFrictionErrorGroups(ctx, reader.QueryContext, false, sessionID, limit)
}

// ReadFrictionErrorGroups runs the same ranking on SQLite and PostgreSQL.
// Each call counts once; a call without a key forms its own group.
func ReadFrictionErrorGroups(
	ctx context.Context, query func(context.Context, string, ...any) (*sql.Rows, error),
	pg bool, sessionID string, limit int,
) ([]FrictionErrorGroup, error) {
	rows, err := query(ctx, frictionErrorGroupsSQL(pg, sessionID != ""),
		friction.RulesVersion, sessionID, friction.ErrorGroupKeyPrefix, NormalizeFrictionLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("querying friction error groups: %w", err)
	}
	defer rows.Close()
	groups := []FrictionErrorGroup{}
	for rows.Next() {
		var g FrictionErrorGroup
		var key sql.NullString
		var sourceText, sourceLabel string
		var occurred any
		if err := rows.Scan(&key, &g.ToolName, &g.Title, &sourceText, &sourceLabel, &g.SessionID, &g.MessageOrdinal,
			&g.CallIndex, &occurred, &g.OccurrenceCount, &g.SessionCount); err != nil {
			return nil, fmt.Errorf("scanning friction error group: %w", err)
		}
		g.Title = db.FrictionFinding{
			SessionID: g.SessionID,
			Kind:      string(friction.KindError),
			ToolName:  g.ToolName,
			Label:     sourceLabel,
			Text:      sourceText,
			Title:     g.Title,
		}.Masked().Title
		g.GroupKey = key.String
		switch ts := occurred.(type) {
		case time.Time:
			g.OccurredAt = new(ts.UTC())
		case int64:
			g.OccurredAt = new(time.UnixMicro(ts).UTC())
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading friction error groups: %w", err)
	}
	return groups, nil
}

func frictionErrorGroupsSQL(pg, oneSession bool) string {
	// PostgreSQL stores microseconds; compare SQLite's RFC3339Nano text at
	// the same precision so both stores rank alike.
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
		scope = " AND s.provenance_kind <> 'raw'"
	}
	if oneSession {
		scope += " AND s.id = (SELECT session_filter FROM settings)"
	}
	return strings.NewReplacer(
		"@time@", timeSort, "@collate@", collation, "@valid@", validCall, "@scope@", scope,
	).Replace(`
WITH settings AS (
	SELECT CAST($1 AS TEXT) AS current_version, CAST($2 AS TEXT) AS session_filter, CAST($3 AS TEXT) AS key_prefix
), calls AS (
	SELECT ff.session_id, ff.message_ordinal, ff.call_index, ff.tool_name, ff.title, ff.text, ff.label, @time@ AS sort_at,
		CASE WHEN substr(ff.error_group_key, 1, length(key_prefix)) = key_prefix THEN ff.error_group_key END AS group_key,
		row_number() OVER (PARTITION BY ff.session_id COLLATE @collate@, ff.message_ordinal, ff.call_index
			ORDER BY ff.seq, ff.id) AS coordinate_rank
	FROM friction_findings ff JOIN sessions s ON s.id = ff.session_id CROSS JOIN settings
	WHERE s.deleted_at IS NULL @scope@ AND ff.kind = 'error' AND ff.rules_version = current_version
		AND s.friction_rules_version = current_version AND ff.message_ordinal >= 0 AND ff.call_index >= 0 AND @valid@
), bucketed AS (
	SELECT *, coalesce(group_key, 'call:' || session_id || ':' || message_ordinal || ':' || call_index)
		COLLATE @collate@ AS bucket
	FROM calls WHERE coordinate_rank = 1
), counts AS (
	SELECT bucket, count(*) AS occurrence_count, count(DISTINCT session_id COLLATE @collate@) AS session_count
	FROM bucketed GROUP BY bucket
), latest AS (
	SELECT *, row_number() OVER (PARTITION BY bucket
		ORDER BY sort_at DESC NULLS LAST, session_id COLLATE @collate@, message_ordinal DESC, call_index DESC) AS latest_rank
	FROM bucketed
)
SELECT l.group_key, l.tool_name, l.title, l.text, l.label, l.session_id, l.message_ordinal, l.call_index, l.sort_at,
	c.occurrence_count, c.session_count
FROM latest l JOIN counts c ON c.bucket = l.bucket
WHERE l.latest_rank = 1
ORDER BY c.occurrence_count DESC, l.sort_at DESC NULLS LAST, l.bucket COLLATE @collate@
LIMIT $4`)
}
