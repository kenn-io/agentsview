package db

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClickHouseDialectRendersUncorrelatedFilters(t *testing.T) {
	t.Parallel()
	filter := SessionFilter{
		Starred: true, IncludeChildren: true, IncludeOrphans: true,
		Project: "p", DateTo: "2026-06-30", Timezone: "UTC",
		AutomatedScope: "automated",
	}
	got, args := BuildSessionFilterSQL(filter, ClickHouseQueryDialect())
	normalized := normalizeSQL(got)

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

func TestClickHouseRecentFileActivityCategoryAndSessionCounts(t *testing.T) {
	t.Parallel()
	b := NewQueryBuilder(ClickHouseQueryDialect(), 0)
	query := BuildRecentFileActivityQuery(NormalizeRecentFileActivityParams(RecentFileActivityParams{
		Category: "Read", Project: "proj", Search: "src/", Limit: 1, Offset: 2,
	}), b, "activity_paths AS paths")

	assert.Contains(t, query, "tc.category = ?")
	assert.NotContains(t, query, "tc.category IN")
	assert.Contains(t, normalizeSQL(query), "toInt64(uniqExact(session_id)) AS session_count FROM ranked GROUP BY project, path_key")
	assert.Equal(t, []any{"Read", "proj", 2, 2, "errored", "cancelled", "error", "denied", "completed", "success", "", "apply_patch verification failed: ", "Exit code: 1", "Exit code: 2", "Exit code: 3", "Exit code: 4", "Exit code: 5", "Exit code: 6", "Exit code: 7", "Exit code: 8", "Exit code: 9", 20}, b.Args())
}

func TestClickHouseDialectDateEndUsesLastMessageAt(t *testing.T) {
	t.Parallel()
	got, _ := BuildSessionFilterSQL(SessionFilter{
		DateFrom: "2026-06-01", Timezone: "UTC",
	}, ClickHouseQueryDialect())
	assert.Contains(t, normalizeSQL(got),
		"COALESCE(ended_at, last_message_at, started_at, created_at) >= parseDateTime64BestEffort(?, 6, 'UTC')")
	assert.NotContains(t, got, "SELECT MAX(m.timestamp)")
}

func TestClickHouseDialectPredicatesAndCursorCasts(t *testing.T) {
	t.Parallel()
	b := NewQueryBuilder(ClickHouseQueryDialect(), 0)
	assert.Equal(t, "content ILIKE ? ", b.ContainsPredicate("content", "a_b%"))
	assert.Equal(t, "match(content, concat('(?i)', ?))", b.RegexPredicate("content", "he+llo"))
	assert.Equal(t, []any{`%a\_b\%%`, "he+llo"}, b.Args())

	filter := SessionFilter{OrderBy: "recent,messages"}
	rs := ResolveSort(filter)
	require.Len(t, rs, 2)
	cursor := NewQueryBuilder(ClickHouseQueryDialect(), 0)
	pred := cursor.CursorPredicate(rs, filter, []any{"2026-06-08T12:00:00Z", int64(3)}, "sess-1")
	assert.Contains(t, pred,
		"COALESCE(ended_at, last_message_at, started_at, created_at) < parseDateTime64BestEffort(?, 6, 'UTC')")
	assert.Contains(t, pred, "message_count > toInt64(?)")
	assert.Equal(t,
		"ORDER BY COALESCE(ended_at, last_message_at, started_at, created_at) DESC, message_count ASC, id ASC",
		cursor.OrderByClause(rs, filter))
}

func TestRegexLiteralFilter(t *testing.T) {
	t.Parallel()
	b := NewQueryBuilder(ClickHouseQueryDialect(), 0)
	assert.Empty(t, b.RegexLiteralFilter("body", nil))
	assert.Equal(t, "AND body ILIKE ? AND body ILIKE ?", normalizeSQL(b.RegexLiteralFilter("body", []RegexText{{Text: `a%_\b`}, {Text: "fold", Fold: true}})))
	assert.Equal(t, []any{`%a\%\_\\b%`, "%fold%"}, b.Args())
}

func TestClickHouseTreeModelLookupIsBoundedByTreeCandidates(t *testing.T) {
	t.Parallel()
	got, args := BuildSessionFilterSQL(
		SessionFilter{Model: "m", Project: "p", IncludeChildren: true}, ClickHouseQueryDialect())
	normalized := normalizeSQL(got)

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
	_, args := BuildSessionFilterSQL(
		SessionFilter{Model: "m", Labels: []string{"skip"}, IncludeChildren: true, Flat: true},
		ClickHouseQueryDialect())

	assert.Equal(t, []any{"skip", "m", "skip", "m", "skip"}, args)
}
