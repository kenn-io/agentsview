package analyticsdb

import (
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestAnalyticsSummaryInvalidUTF8SessionID(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for id, model := range map[string]string{"good": "alpha", "bad\xff-id": "beta"} {
		coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T09:00:00Z")
		})
		coretest.InsertMessages(t, d.DB, db.Message{
			SessionID: id, Role: "assistant", Content: "answer", Model: model,
		})
	}

	summary := mustSummary(t, d, t.Context(), baseFilter())
	assert.Equal(t, 2, summary.TotalSessions)
	assert.Equal(t, []string{"alpha", "beta"}, summary.Models)
}

func TestAnalyticsModelsForSessionIDs(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"indexed", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			d := testDB(t)
			for id, models := range map[string][]string{
				"a": {"shared", "alpha"},
				"b": {"shared", "other"},
				"c": {""},
			} {
				coretest.InsertSession(t, d.DB, id, "project")
				for ordinal, model := range models {
					coretest.InsertMessages(t, d.DB, db.Message{
						SessionID: id, Ordinal: ordinal, Role: "assistant", Content: "answer", Model: model,
					})
				}
			}

			if mode == "fallback" {
				_, err := d.Writer().Exec(t.Context(), "DROP INDEX idx_messages_model_session")
				require.NoError(t, err)
			}
			for _, tc := range []struct {
				ids, want []string
			}{
				{[]string{"a"}, []string{"alpha", "shared"}},
				{[]string{"a", "b", "a"}, []string{"alpha", "other", "shared"}},
				{[]string{"c"}, []string{}},
			} {
				got, err := d.getAnalyticsModelsForSessionIDs(t.Context(), tc.ids)
				require.NoError(t, err)
				assert.Equal(t, tc.want, got, "sessions %v", tc.ids)
			}
		})
	}
}

func TestAnalyticsMetadataIndexLifecycle(t *testing.T) {
	for _, lifecycle := range []string{"reopen", "upgrade", "bulk import"} {
		t.Run(lifecycle, func(t *testing.T) {
			d := testDB(t)
			if lifecycle == "bulk import" {
				require.NoError(t, d.DropBulkImportIndexes(t.Context()))
			}
			for _, id := range []string{"a", "b"} {
				coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) {
					s.StartedAt = new("2024-06-01T09:00:00Z")
					s.MessageCount = 20
				})
				var messages []db.Message
				for ordinal := range 20 {
					messages = append(messages, db.Message{
						SessionID: id, Ordinal: ordinal, Role: "assistant",
						Content:   strings.Repeat("message body ", 1000),
						Timestamp: "2024-06-01T09:00:00Z", Model: "model-" + id,
						ToolCalls: []db.ToolCall{{SessionID: id, ToolName: "Read", Category: "Read"}},
					})
				}
				coretest.InsertMessages(t, d.DB, messages...)
			}
			if lifecycle == "upgrade" {
				// Model an archive whose metadata index predates tool evidence ordinals.
				_, err := d.Writer().Exec(t.Context(), `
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
				dReopened52, err := db.OpenIsolated(t.Context(), path)
				require.NoError(t, err)
				d = New(usagedb.New(dReopened52))
				t.Cleanup(func() { require.NoError(t, d.Close()) })
			}

			// Statistics must cover the competing index too. Analyzing only
			// the new index caused SQLite to keep choosing body-page reads.
			for _, index := range []string{
				"idx_messages_analytics_metadata", "idx_messages_session_role",
				"idx_tool_calls_session", "sqlite_autoindex_sessions_1",
			} {
				var stat string
				require.NoError(t, d.Reader().QueryRow(t.Context(),
					`SELECT stat FROM sqlite_stat1 WHERE idx = ?`, index).Scan(&stat))
				assert.NotEmpty(t, stat)
			}

			observedModels := observeQuery(t, "WITH RECURSIVE used")

			filter := baseFilter()
			summary, err := d.GetAnalyticsSummary(t.Context(), filter)
			require.NoError(t, err)
			assert.Equal(t, 2, summary.TotalSessions)
			assert.Equal(t, 40, summary.TotalMessages)
			assert.Equal(t, []string{"model-a", "model-b"}, summary.Models)
			modelsQuery := observedModels()
			toolSummary, err := d.GetAnalyticsTools(t.Context(), filter)
			require.NoError(t, err)
			assert.Equal(t, 40, toolSummary.TotalCalls)

			// Protect the index-only access used for summary model discovery
			// and the production tool-query builder's timestamp join.
			const modelSeek = "idx_messages_model_session (model=? AND session_id=?)"
			assert.Contains(t, coretest.QueryPlanOf(t, d.DB, modelsQuery, `["a","b"]`), modelSeek)
			toolsPlan := coretest.QueryPlanOf(t, d.DB, analyticsToolsQuery("(?)", "", "", true, sqliteAnalyticsMinuteKey()), "a")
			assert.Contains(t, toolsPlan, "USING COVERING INDEX idx_messages_analytics_metadata")
			fastKey := sqliteToolsDateKey(db.AnalyticsFilter{From: "2025-03-01", To: "2025-03-31", Timezone: "America/New_York"})
			fastPlan := coretest.QueryPlanOf(t, d.DB, analyticsToolsQuery("(?)", "", "", true, fastKey), "a", "America/New_York")
			assert.Contains(t, fastPlan, "USING COVERING INDEX idx_messages_analytics_metadata")

			_, err = d.Writer().Exec(t.Context(), "DROP INDEX idx_messages_model_session")
			require.NoError(t, err)
			observedFallback := observeQuery(t, "SELECT DISTINCT model")
			_, err = d.GetAnalyticsSummary(t.Context(), filter)
			require.NoError(t, err)
			fallbackPlan := coretest.QueryPlanOf(t, d.DB, observedFallback(), "a", "b")
			assert.Contains(t, fallbackPlan, "USING COVERING INDEX idx_messages_analytics_metadata")
		})
	}
}

func TestAnalyticsToolsCoveringIndexes(t *testing.T) {
	d := analyticsReadToolDB(t)
	observed := observeToolsQuery(t)
	got, err := d.GetAnalyticsTools(t.Context(), baseFilter())
	require.NoError(t, err)
	require.Equal(t, 1, got.TotalCalls)
	q := observed()
	plan := coretest.QueryPlanOf(t, d.DB, q, make([]any, strings.Count(q, "?"))...)
	assert.Contains(t, plan, "USING COVERING INDEX idx_tool_calls_session_category")
	assert.Contains(t, plan, "USING COVERING INDEX idx_messages_analytics_metadata")

	// A bulk import drops the index after Tools has checked its columns.
	observe := analyticsQueryObserver
	analyticsQueryObserver = func(query string) {
		observe(query)
		if strings.Contains(query, analyticsMetadataHint) {
			analyticsQueryObserver = observe
			require.NoError(t, d.DropBulkImportIndexes(t.Context()))
		}
	}
	got, err = d.GetAnalyticsTools(t.Context(), db.AnalyticsFilter{})
	require.NoError(t, err)
	require.Equal(t, 1, got.TotalCalls)
	require.Contains(t, observed(), analyticsMetadataHint)

	// The next query should omit the missing index without a retry.
	rows, err := d.analyticsToolRows(t.Context(), baseFilter())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.NotContains(t, observed(), "INDEXED BY")
}

func TestSQLiteToolsDateKeyOpenEnd(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	f := db.AnalyticsFilter{From: "2025-03-01", Timezone: "America/New_York"}
	key := sqliteToolsDateKey(f)
	require.Contains(t, key, "strftime")
	for _, ts := range []string{"2025-03-09T04:30:00Z", "2025-03-09T07:30:00Z", "2025-03-10T04:30:00Z", "2199-03-12T04:30:00Z"} {
		var got string
		err := d.Reader().QueryRowContext(t.Context(), "SELECT "+key+" FROM (SELECT ? AS timestamp) m CROSS JOIN (SELECT '' AS started_at, '' AS created_at) s", f.Timezone, ts).Scan(&got)
		require.NoError(t, err)
		assert.Equal(t, db.LocalDate(ts, f.Location()), got, ts)
	}
}
