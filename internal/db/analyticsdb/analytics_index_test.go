package analyticsdb

import (
	"fmt"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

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

			observedModels := observeQuery(t, "SELECT DISTINCT model")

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
			modelsPlan := coretest.QueryPlanOf(t, d.DB, modelsQuery, make([]any, strings.Count(modelsQuery, "?"))...)
			assert.Contains(t, modelsPlan, "USING COVERING INDEX idx_messages_analytics_metadata")
			toolsPlan := coretest.QueryPlanOf(t, d.DB, analyticsToolsQuery("(?)", "", "", true, sqliteAnalyticsMinuteKey()), "a")
			assert.Contains(t, toolsPlan, "USING COVERING INDEX idx_messages_analytics_metadata")
			fastKey := sqliteToolsDateKey(db.AnalyticsFilter{From: "2025-03-01", To: "2025-03-31", Timezone: "America/New_York"})
			fastPlan := coretest.QueryPlanOf(t, d.DB, analyticsToolsQuery("(?)", "", "", true, fastKey), "a", "America/New_York")
			assert.Contains(t, fastPlan, "USING COVERING INDEX idx_messages_analytics_metadata")

			// With skewed statistics (one dominant model) and a large IN-list,
			// SQLite skip-scans idx_messages_model_session unless the unary '+'
			// on model keeps that partial index out of the plan.
			_, err = d.Writer().Exec(t.Context(), `
				UPDATE sqlite_stat1 SET stat = '100000 50' WHERE tbl = 'messages' AND idx IS NOT NULL;
				UPDATE sqlite_stat1 SET stat = '100000' WHERE tbl = 'messages' AND idx IS NULL;
				DELETE FROM sqlite_stat1 WHERE tbl = 'messages' AND idx IN ('idx_messages_analytics_metadata', 'idx_messages_model_session');
				INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES
					('messages', 'idx_messages_analytics_metadata', '100000 50 1 1 1 1 1'),
					('messages', 'idx_messages_model_session', '100000 100000 50');
				ANALYZE sqlite_schema`)
			require.NoError(t, err)
			reader, err := db.OpenReadOnly(t.Context(), d.Path())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })

			chunk := make([]string, db.MaxSQLVars)
			for i := range chunk {
				chunk[i] = fmt.Sprintf("s-%d", i)
			}
			ph, chunkArgs := db.InPlaceholders(chunk)
			largeModelsQuery := strings.Replace(modelsQuery, "(?,?)", ph, 1)
			require.NotEqual(t, modelsQuery, largeModelsQuery)
			largeModelsPlan := coretest.QueryPlanOf(t, reader, largeModelsQuery, chunkArgs...)
			assert.Contains(t, largeModelsPlan, "USING COVERING INDEX idx_messages_analytics_metadata")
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
