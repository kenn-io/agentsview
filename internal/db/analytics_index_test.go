package db

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStartupStatsKeepFTSSegmentDeletesIndexed(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	checkPlans := func() {
		t.Helper()
		for _, table := range []string{
			"messages_fts_data", "recall_entries_fts_data", "recall_evidence_fts_data",
		} {
			func() {
				rows, err := d.getWriter().Query(t.Context(),
					`EXPLAIN QUERY PLAN DELETE FROM `+table+` WHERE id>=? AND id<=?`, 10, 20)
				require.NoError(t, err)
				defer func() { require.NoError(t, rows.Close()) }()
				details := explainQueryPlanDetails(t, rows)
				assert.Contains(t, strings.Join(details, "\n"), "SEARCH "+table+" USING INTEGER PRIMARY KEY")
			}()
		}
	}
	checkPlans()

	for _, id := range []string{"a", "b", "c"} {
		insertSession(t, d, id, "project")
		insertMessages(t, d, userMsg(id, 0, "Investigate authentication latency"))
	}
	require.NoError(t, d.Close())
	d, err = OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	checkPlans()
}

func TestAnalyticsMetadataIndexLifecycle(t *testing.T) {
	for _, lifecycle := range []string{"reopen", "upgrade", "bulk import"} {
		t.Run(lifecycle, func(t *testing.T) {
			d := testDB(t)
			if lifecycle == "bulk import" {
				require.NoError(t, d.DropBulkImportIndexes(t.Context()))
			}
			for _, id := range []string{"a", "b"} {
				insertSession(t, d, id, "project", func(s *Session) {
					s.StartedAt = new("2024-06-01T09:00:00Z")
					s.MessageCount = 20
				})
				var messages []Message
				for ordinal := range 20 {
					messages = append(messages, Message{
						SessionID: id, Ordinal: ordinal, Role: "assistant",
						Content:   strings.Repeat("message body ", 1000),
						Timestamp: "2024-06-01T09:00:00Z", Model: "model-" + id,
						ToolCalls: []ToolCall{{SessionID: id, ToolName: "Read", Category: "Read"}},
					})
				}
				insertMessages(t, d, messages...)
			}
			if lifecycle == "upgrade" {
				// Model an archive whose metadata index predates tool evidence ordinals.
				_, err := d.getWriter().Exec(t.Context(), `
					DROP INDEX idx_messages_analytics_metadata;
					CREATE INDEX idx_messages_analytics_metadata ON messages(session_id, id, timestamp, model);
					ANALYZE;
					DELETE FROM sqlite_stat1`)
				require.NoError(t, err)
			}
			if lifecycle == "bulk import" {
				require.NoError(t, d.RebuildBulkImportIndexes(t.Context()))
			} else {
				path := d.Path()
				require.NoError(t, d.Close())
				var err error
				d, err = OpenIsolated(t.Context(), path)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, d.Close()) })
			}

			// Statistics must cover the competing index too. Analyzing only
			// the new index caused SQLite to keep choosing body-page reads.
			for _, index := range []string{
				"idx_messages_analytics_metadata", "idx_messages_session_role",
				"idx_tool_calls_session", "sqlite_autoindex_sessions_1",
			} {
				var stat string
				require.NoError(t, d.getReader().QueryRow(t.Context(),
					`SELECT stat FROM sqlite_stat1 WHERE idx = ?`, index).Scan(&stat))
				assert.NotEmpty(t, stat)
			}

			filter := baseFilter()
			summary, err := d.GetAnalyticsSummary(t.Context(), filter)
			require.NoError(t, err)
			assert.Equal(t, 2, summary.TotalSessions)
			assert.Equal(t, 40, summary.TotalMessages)
			assert.Equal(t, []string{"model-a", "model-b"}, summary.Models)
			toolSummary, err := d.GetAnalyticsTools(t.Context(), filter)
			require.NoError(t, err)
			assert.Equal(t, 40, toolSummary.TotalCalls)

			// Protect the index-only access used for summary model discovery
			// and the production tool-query builder's timestamp join.
			filter.IncludeSubagents = true
			where, args := sqliteAnalyticsWhereSQL(filter,
				"COALESCE(NULLIF(started_at, ''), created_at)", "s.id", true)
			modelsPlan := queryPlanOf(t, d, analyticsModelsQuery(where), args...)
			assert.Contains(t, modelsPlan, "USING COVERING INDEX idx_messages_analytics_metadata")
			toolsPlan := queryPlanOf(t, d, analyticsToolsQuery("(?)", "", "", true, sqliteAnalyticsMinuteKey()), "a")
			assert.Contains(t, toolsPlan, "USING COVERING INDEX idx_messages_analytics_metadata")
			fastKey := sqliteToolsDateKey(AnalyticsFilter{From: "2025-03-01", To: "2025-03-31", Timezone: "America/New_York"})
			fastPlan := queryPlanOf(t, d, analyticsToolsQuery("(?)", "", "", true, fastKey), "a", "America/New_York")
			assert.Contains(t, fastPlan, "USING COVERING INDEX idx_messages_analytics_metadata")
		})
	}
}

const narrowToolCategoryIndexSQL = `DROP INDEX idx_tool_calls_session_category;
	CREATE INDEX idx_tool_calls_session_category ON tool_calls(session_id, category)`

func toolsIndexFixture(t *testing.T) (*DB, func() string) {
	t.Helper()
	d := testDB(t)
	insertSession(t, d, "a", "project", func(s *Session) {
		s.StartedAt = new("2024-06-01T09:00:00Z")
		s.MessageCount = 1
	})
	msg := asstMsgAt("a", 0, "read", "2024-06-01T09:00:00Z")
	msg.ToolCalls = []ToolCall{{SessionID: "a", ToolName: "Read", Category: "Read"}}
	insertMessages(t, d, msg)
	var query string
	previous := analyticsQueryObserver
	analyticsQueryObserver = func(q string) {
		if strings.Contains(q, "FROM tool_calls tc") {
			query = q
		}
	}
	t.Cleanup(func() { analyticsQueryObserver = previous })
	return d, func() string {
		t.Helper()
		require.NotEmpty(t, query)
		q := query
		query = ""
		return q
	}
}

func TestAnalyticsToolsCoveringIndexes(t *testing.T) {
	d, observed := toolsIndexFixture(t)
	// Model the planner estimates on a large archive without storing its transcripts.
	_, err := d.getWriter().Exec(t.Context(), `
		DELETE FROM sqlite_stat1 WHERE tbl IN ('messages', 'tool_calls');
		INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES
			('messages', 'idx_messages_analytics_metadata', '524921 34 1 1 1 1'),
			('tool_calls', 'idx_tool_calls_session', '258580 21'),
			('tool_calls', 'idx_tool_calls_session_category', '258580 21 6 4 1 1 1 1');
		ANALYZE sqlite_schema`)
	require.NoError(t, err)
	reader, err := OpenReadOnly(t.Context(), d.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	got, err := reader.GetAnalyticsTools(t.Context(), baseFilter())
	require.NoError(t, err)
	require.Equal(t, 1, got.TotalCalls)
	q := observed()
	plan := queryPlanOf(t, reader, q, make([]any, strings.Count(q, "?"))...)
	assert.Contains(t, plan, "USING COVERING INDEX idx_tool_calls_session_category")
	assert.Contains(t, plan, "USING COVERING INDEX idx_messages_analytics_metadata")
}

func TestAnalyticsToolsIndexChanges(t *testing.T) {
	d, observed := toolsIndexFixture(t)
	read := func() ToolsAnalyticsResponse {
		t.Helper()
		rows, err := d.analyticsToolRows(t.Context(), baseFilter())
		require.NoError(t, err)
		return BuildToolsAnalytics(rows)
	}
	_, err := d.getWriter().Exec(t.Context(), narrowToolCategoryIndexSQL)
	require.NoError(t, err)
	before := read()
	require.Equal(t, 1, before.TotalCalls)
	assert.Contains(t, observed(), "INDEXED BY idx_messages_analytics_metadata")

	path := d.Path()
	require.NoError(t, d.Close())
	d, err = OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	requireIndexColumns(t, d, "idx_tool_calls_session_category", toolCategoryIndexColumns)
	assert.Equal(t, before, read())
	assert.Contains(t, observed(), "INDEXED BY idx_messages_analytics_metadata")

	_, err = d.getWriter().Exec(t.Context(), "DROP INDEX idx_messages_analytics_metadata")
	require.NoError(t, err)
	assert.Equal(t, before, read())
	assert.NotContains(t, observed(), "INDEXED BY")
}
