//go:build chtest

package clickhouse

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestStoreAnalyticsReads(t *testing.T) {
	t.Parallel()
	store := newClonedReadStore(t)
	ctx := t.Context()
	filter := db.AnalyticsFilter{
		From: "2026-01-01",
		To:   "2026-01-31",
	}

	t.Run("summary_includes_subagents", func(t *testing.T) {
		summary, err := store.GetAnalyticsSummary(ctx, filter)
		require.NoError(t, err)
		assert.Equal(t, 3, summary.TotalSessions)
		assert.Equal(t, 4, summary.TotalMessages)
		assert.Equal(t, 1, summary.MedianMessages)
	})

	t.Run("activity_day_buckets", func(t *testing.T) {
		activity, err := store.GetAnalyticsActivity(ctx, filter, "day")
		require.NoError(t, err)
		byDate := map[string]db.ActivityEntry{}
		for _, entry := range activity.Series {
			byDate[entry.Date] = entry
		}
		_, has10 := byDate["2026-01-10"]
		_, has11 := byDate["2026-01-11"]
		assert.True(t, has10, "activity should cover 2026-01-10")
		assert.True(t, has11, "activity should cover 2026-01-11")
		if entry, ok := byDate["2026-01-10"]; ok {
			assert.Equal(t, 1, entry.Sessions)
			assert.Equal(t, 2, entry.Messages)
		}
		if entry, ok := byDate["2026-01-11"]; ok {
			assert.Equal(t, 1, entry.Sessions)
			assert.Equal(t, 1, entry.Messages)
		}
	})

	t.Run("heatmap_has_a_day", func(t *testing.T) {
		heatmap, err := store.GetAnalyticsHeatmap(ctx, filter, "messages")
		require.NoError(t, err)
		require.NotEmpty(t, heatmap.Entries)
		found := false
		for _, entry := range heatmap.Entries {
			if entry.Value > 0 {
				found = true
				break
			}
		}
		assert.True(t, found, "heatmap should have at least one day with messages")
	})

	t.Run("tools_lists_search", func(t *testing.T) {
		tools, err := store.GetAnalyticsTools(ctx, filter)
		require.NoError(t, err)
		names := make([]string, 0, len(tools.ByTool))
		for _, tool := range tools.ByTool {
			names = append(names, tool.ToolName)
		}
		assert.Contains(t, names, "search")
	})

	t.Run("top_sessions_by_messages", func(t *testing.T) {
		top, err := store.GetAnalyticsTopSessions(ctx, filter, "messages")
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(top.Sessions), 2)
		assert.Equal(t, fixtureAlphaID, top.Sessions[0].ID)
		assert.Equal(t, fixtureBetaID, top.Sessions[1].ID)
		assert.Equal(t, 2, top.Sessions[0].MessageCount)
		assert.Equal(t, 1, top.Sessions[1].MessageCount)
		require.NotNil(t, top.Sessions[0].DisplayName)
		assert.Equal(t, "Alpha Saved Title", *top.Sessions[0].DisplayName)
	})

	t.Run("signals_aggregate", func(t *testing.T) {
		signals, err := store.GetAnalyticsSignals(ctx, db.AnalyticsFilter{
			From:             "2026-01-01",
			To:               "2026-01-31",
			IncludeSubagents: true,
		})
		require.NoError(t, err)
		assert.Equal(t, 3, signals.OutcomeDistribution["success"],
			"alpha, beta, and the alpha subagent are seeded with outcome success")
	})

	t.Run("trends_term_clickhouse", func(t *testing.T) {
		terms, err := db.ParseTrendTerms([]string{"clickhouse"})
		require.NoError(t, err)
		trends, err := store.GetTrendsTerms(ctx, filter, terms, "week")
		require.NoError(t, err)
		require.NotEmpty(t, trends.Series)
		assert.GreaterOrEqual(t, trends.Series[0].Total, 1)
	})
}

func TestGetAnalyticsSummaryEmptyMedian(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, tc := range []struct {
		name      string
		populated bool
		filter    db.AnalyticsFilter
	}{
		{"empty_mirror", false, db.AnalyticsFilter{From: "2026-01-01", To: "2026-01-31"}},
		{"unmatched_filter", true, db.AnalyticsFilter{From: "2025-01-01", To: "2025-01-31"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var store *Store
			if tc.populated {
				store = newClonedReadStore(t)
			} else {
				dsn, database := chtest.FreshDatabase(t)
				require.NoError(t, EnsureSchema(ctx, Target{URL: dsn, Database: database}))
				var err error
				store, err = NewStore(ctx, Target{URL: dsn, Database: database})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, store.Close()) })
			}
			summary, err := store.GetAnalyticsSummary(ctx, tc.filter)
			require.NoError(t, err)
			assert.Equal(t, 0, summary.TotalSessions)
			assert.Equal(t, 0, summary.TotalMessages)
			assert.Equal(t, 0, summary.MedianMessages)
			assert.Equal(t, 0.0, summary.AvgMessages)
		})
	}
}

// TestAnalyticsSessionSetQueriesMatchSQLite covers the reads that select
// their sessions with a SQL subquery rather than an ID list: session shape
// autonomy buckets and velocity messages and tool counts.
func TestAnalyticsSessionSetQueriesMatchSQLite(t *testing.T) {
	t.Parallel()
	store, _, local := newPushedStore(t)
	ctx := t.Context()
	filter := db.AnalyticsFilter{
		From:     "2026-01-01",
		To:       "2026-01-31",
		Timezone: "UTC",
	}

	wantShape, err := local.GetAnalyticsSessionShape(ctx, filter)
	require.NoError(t, err)
	gotShape, err := store.GetAnalyticsSessionShape(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, wantShape.Count, gotShape.Count)
	assert.Equal(t, wantShape.AutonomyDistribution, gotShape.AutonomyDistribution)
	assert.NotEmpty(t, gotShape.AutonomyDistribution,
		"fixture sessions have user messages, so autonomy buckets must be populated")

	wantVelocity, err := local.GetAnalyticsVelocity(ctx, filter)
	require.NoError(t, err)
	gotVelocity, err := store.GetAnalyticsVelocity(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, wantVelocity, gotVelocity)
	assert.NotEmpty(t, gotVelocity.ByAgent,
		"fixture sessions have paired user and assistant messages, so velocity must have data")
}

// TestAnalyticsActivityRoleSplitMatchesSQLite pins the user / assistant /
// other split behind the stacked activity timeline on assistant-only,
// system-only, and mixed days.
func TestAnalyticsActivityRoleSplitMatchesSQLite(t *testing.T) {
	t.Parallel()
	local, target := seedFixture(t)
	ctx := t.Context()
	type row struct {
		role, subtype string
		system        bool
	}
	days := []struct {
		id, date string
		rows     []row
	}{
		{"ch-role-assistant", "2026-02-01", []row{{role: "assistant"}, {role: "assistant"}}},
		{"ch-role-system", "2026-02-02", []row{{role: "user", system: true}, {role: "user", system: true}}},
		{"ch-role-mixed", "2026-02-03", []row{
			{role: "user"},
			{role: "user", system: true},
			{role: "user", subtype: "tool_result"},
			{role: "assistant"},
		}},
	}
	writes := make([]db.SessionBatchWrite, 0, len(days))
	for _, day := range days {
		ts := day.date + "T10:00:00.000Z"
		msgs := make([]db.Message, 0, len(day.rows))
		for i, r := range day.rows {
			m := fixtureMessage(day.id, i, r.role, fmt.Sprintf("row %d", i), ts)
			m.IsSystem = r.system
			m.SourceSubtype = r.subtype
			msgs = append(msgs, m)
		}
		writes = append(writes, db.SessionBatchWrite{
			Session:         fixtureSession(day.id, "gamma", "row 0", ts, len(msgs)),
			Messages:        msgs,
			DataVersion:     1,
			ReplaceMessages: true,
		})
	}
	_, err := local.WriteSessionBatchAtomic(ctx, writes)
	require.NoError(t, err)
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	filter := db.AnalyticsFilter{From: "2026-02-01", To: "2026-02-03", Timezone: "UTC"}
	want, err := local.GetAnalyticsActivity(ctx, filter, "day")
	require.NoError(t, err)
	got, err := store.GetAnalyticsActivity(ctx, filter, "day")
	require.NoError(t, err)
	require.Len(t, want.Series, 3)
	require.Len(t, got.Series, 3)
	for i, w := range want.Series {
		g := got.Series[i]
		assert.Equal(t, w.Date, g.Date)
		assert.Equal(t, w.Messages, g.Messages, w.Date)
		assert.Equal(t, w.UserMessages, g.UserMessages, w.Date)
		assert.Equal(t, w.AssistantMessages, g.AssistantMessages, w.Date)
	}
	assert.Equal(t, 0, got.Series[0].UserMessages, "assistant-only day")
	assert.Equal(t, 2, got.Series[0].AssistantMessages, "assistant-only day")
	assert.Equal(t, 0, got.Series[1].UserMessages+got.Series[1].AssistantMessages, "system-only day")
	assert.Equal(t, 2, got.Series[1].Messages, "system-only day")
	assert.Equal(t, 1, got.Series[2].UserMessages, "mixed day")
}

// TestAnalyticsSummaryFromYearOne pins the year-one clamp on padded date
// bounds. Unclamped, From=0001-01-01 pads to 0000-12-31T10:00:00Z, which
// parseDateTime64BestEffort reads as a recent date and drops older sessions.
func TestAnalyticsSummaryFromYearOne(t *testing.T) {
	t.Parallel()
	local, target := seedFixture(t)
	ctx := t.Context()
	const id = "ch-year-one"
	ts := "2024-06-01T10:00:00.000Z"
	_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session:         fixtureSession(id, "gamma", "old", ts, 1),
		Messages:        []db.Message{fixtureMessage(id, 0, "user", "old", ts)},
		DataVersion:     1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	store, err := NewStore(ctx, target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	summary, err := store.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
		From: "0001-01-01", To: "2024-12-31", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 1, summary.TotalSessions)
	assert.Equal(t, 1, summary.TotalMessages)
}

func TestTrendsTermsSessionWindowParity(t *testing.T) {
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)
	cases := testutil.TrendsSessionWindowCases()
	for _, tc := range cases {
		sess := fixtureSession(tc.Project, tc.Project, "seam", tc.Started, len(tc.Messages()))
		if tc.Started == "" {
			sess.StartedAt = nil
			sess.EndedAt = nil
		}
		var msgs []db.Message
		for ordinal, m := range tc.Messages() {
			msg := fixtureMessage(tc.Project, ordinal, m.Role, m.Content, m.Timestamp)
			msg.Model = m.Model
			msgs = append(msgs, msg)
		}
		_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: sess, Messages: msgs, DataVersion: 1, ReplaceMessages: true}})
		require.NoError(t, err)
		// Ingestion assigns creation time; pin the fixture's fallback date.
		require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE sessions SET created_at = ? WHERE id = ?", tc.Created, tc.Project)
			return err
		}))
	}
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	terms, err := db.ParseTrendTerms([]string{"seam"})
	require.NoError(t, err)
	for _, tc := range cases {
		t.Run(tc.Project, func(t *testing.T) {
			for _, dayHour := range []bool{false, true} {
				f := db.AnalyticsFilter{From: "2024-06-05", To: "2024-06-05", Project: tc.Project, Timezone: tc.Timezone, Model: tc.Model}
				if dayHour {
					f.DayOfWeek = new(2)
					f.Hour = new(tc.Hour)
				}
				got, err := store.GetTrendsTerms(ctx, f, terms, "day")
				require.NoError(t, err)
				assert.Equal(t, tc.Want, got.MessageCount)
				require.Len(t, got.Series, 1)
				assert.Equal(t, tc.Want, got.Series[0].Total)
				want, err := local.GetTrendsTerms(ctx, f, terms, "day")
				require.NoError(t, err)
				assert.Equal(t, want, got)
			}
		})
	}
}

func TestTopSessionsSelectedModelTime(t *testing.T) {
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)
	for id, minutes := range map[string][]int{"mixed": {0, 1, 2, 7}, "alpha": {0, 3}} {
		var msgs []db.Message
		for i, m := range minutes {
			msg := db.Message{SessionID: id, Ordinal: i, Timestamp: fmt.Sprintf("2024-06-01T09:%02d:00Z", m), Role: "user", Content: "q", ContentLength: 1}
			if i%2 == 1 {
				msg.Role = "assistant"
				msg.Model = "alpha"
				if i == 3 {
					msg.Model = "beta"
				}
			}
			msgs = append(msgs, msg)
		}
		sess := fixtureSession(id, "proj", "q", msgs[0].Timestamp, len(msgs))
		sess.EndedAt = &msgs[len(msgs)-1].Timestamp
		write := db.SessionBatchWrite{Session: sess, Messages: msgs, DataVersion: 1, ReplaceMessages: true}
		if id == "mixed" {
			write.UsageEvents = []db.UsageEvent{
				{Source: "provider", Model: "alpha", OutputTokens: 42, DedupKey: "selected"},
				{Source: "provider", Model: "beta", OutputTokens: 88, DedupKey: "other"},
			}
		}
		_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{write})
		require.NoError(t, err)
	}
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	filter := db.AnalyticsFilter{From: "2024-06-01", To: "2024-06-01", Timezone: "UTC", Model: "alpha"}
	top, err := store.GetAnalyticsTopSessions(ctx, filter, "duration")
	require.NoError(t, err)
	require.Len(t, top.Sessions, 2)
	for i, want := range []float64{3, 1} {
		row := top.Sessions[i]
		assert.Equal(t, want, row.ActiveDurationMin)
		assert.Equal(t, 2, row.MessageCount)
	}
	top, err = store.GetAnalyticsTopSessions(ctx, filter, "output_tokens")
	require.NoError(t, err)
	require.Len(t, top.Sessions, 1)
	assert.Equal(t, 42, top.Sessions[0].OutputTokens)
}
