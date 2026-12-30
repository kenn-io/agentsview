package listingdb

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestClickHouseDialectRendersUncorrelatedFilters(t *testing.T) {
	t.Parallel()
	filter := db.SessionFilter{
		Starred: true, IncludeChildren: true, IncludeOrphans: true,
		Project: "p", DateTo: "2026-06-30", Timezone: "UTC",
		AutomatedScope: "automated",
	}
	got, args := db.BuildSessionFilterSQL(filter, db.ClickHouseQueryDialect())
	normalized := coretest.NormalizeSQL(got)

	assert.Contains(t, normalized, ") UNION ALL SELECT s.id FROM sessions s")
	assert.Contains(t, normalized, "AND root_session.is_automated = true")
	assert.NotContains(t, normalized, ") UNION SELECT")
	assert.Contains(t, normalized,
		"root_session.id IN (SELECT session_id FROM starred_sessions)")
	assert.NotContains(t, normalized, "EXISTS (")
	assert.Contains(t, normalized,
		"(root_session.parent_session_id IS NULL OR root_session.parent_session_id NOT IN (SELECT id FROM sessions))")
	assert.Contains(t, normalized,
		"COALESCE(root_session.started_at, root_session.created_at) < parseDateTime64BestEffort(?, 6, 'UTC')")
	assert.Contains(t, normalized,
		"COALESCE(p.started_at, p.created_at) < parseDateTime64BestEffort(?, 6, 'UTC')")
	assert.Equal(t, []any{
		"p", "2026-07-01T00:00:00Z", // root
		"p", "2026-07-01T00:00:00Z", // parent
	}, args)
}

func TestClickHouseDialectDateEndUsesLastMessageAt(t *testing.T) {
	t.Parallel()
	got, _ := db.BuildSessionFilterSQL(db.SessionFilter{
		DateFrom: "2026-06-01", Timezone: "UTC",
	}, db.ClickHouseQueryDialect())
	assert.Contains(t, coretest.NormalizeSQL(got),
		"COALESCE(ended_at, last_message_at, started_at, created_at) >= parseDateTime64BestEffort(?, 6, 'UTC')")
	assert.NotContains(t, got, "SELECT MAX(m.timestamp)")
}

func TestClickHouseDialectPredicatesAndCursorCasts(t *testing.T) {
	t.Parallel()
	b := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
	assert.Equal(t, "content ILIKE ? ", b.ContainsPredicate("content", "a_b%"))
	assert.Equal(t, "match(content, concat('(?i)', ?))", b.RegexPredicate("content", "he+llo"))
	assert.Equal(t, []any{`%a\_b\%%`, "he+llo"}, b.Args())

	filter := db.SessionFilter{OrderBy: "recent,messages"}
	rs := ResolveSort(filter)
	require.Len(t, rs, 2)
	cursor := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
	pred := cursor.CursorPredicate(rs, filter, []any{"2026-06-08T12:00:00Z", int64(3)}, "sess-1")
	assert.Contains(t, pred,
		"COALESCE(ended_at, last_message_at, started_at, created_at) < parseDateTime64BestEffort(?, 6, 'UTC')")
	assert.Contains(t, pred, "message_count > toInt64(?)")
	assert.Equal(t,
		"ORDER BY COALESCE(ended_at, last_message_at, started_at, created_at) DESC, message_count ASC, id ASC",
		cursor.OrderByClause(rs, filter))
}

func TestClickHouseTreeModelLookupIsBoundedByTreeCandidates(t *testing.T) {
	t.Parallel()
	got, args := db.BuildSessionFilterSQL(
		db.SessionFilter{Model: "m", Project: "p", IncludeChildren: true}, db.ClickHouseQueryDialect())
	normalized := coretest.NormalizeSQL(got)

	for _, table := range []string{"messages m", "usage_events ue"} {
		assert.Regexp(t, `FROM `+table+` WHERE session_id IN \(WITH RECURSIVE tree`, normalized)
	}
	// Placeholders are positional: each tree copy carries the project, and
	// each model lookup its own model, in text order.
	assert.Len(t, args, strings.Count(normalized, "?"))
	assert.Equal(t, []any{"p", "p", "m", "p", "m"}, args)
}

func TestClickHouseFlatModelLookupBindsLabelBeforeModel(t *testing.T) {
	t.Parallel()
	_, args := db.BuildSessionFilterSQL(
		db.SessionFilter{Model: "m", Labels: []string{"skip"}, IncludeChildren: true, Flat: true},
		db.ClickHouseQueryDialect())

	assert.Equal(t, []any{"skip", "m", "skip", "m", "skip"}, args)
}
