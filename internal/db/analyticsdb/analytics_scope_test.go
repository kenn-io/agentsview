package analyticsdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestResolveAnalyticsMessageScope(t *testing.T) {
	const (
		sessionA = "scope-sess-a"
		sessionB = "scope-sess-b"
		model    = "claude-sonnet"
		otherM   = "gpt-4o"
	)

	setup := func(t *testing.T) *Analytics {
		t.Helper()
		d := testDB(t)

		coretest.InsertSession(t, d.DB, sessionA, "proj")
		coretest.InsertSession(t, d.DB, sessionB, "proj")

		// sessionA: user turn then selected-model assistant turn
		msgs := []db.Message{
			{
				SessionID:     sessionA,
				Ordinal:       1,
				Role:          "user",
				Content:       "hello content",
				ContentLength: len("hello content"),
				Timestamp:     coretest.TsZero,
			},
			{
				SessionID:     sessionA,
				Ordinal:       2,
				Role:          "assistant",
				Model:         model,
				Content:       "world content",
				ContentLength: len("world content"),
				Timestamp:     coretest.TsZeroS1,
			},
		}

		// sessionB: user turn then NON-selected-model assistant turn
		msgs = append(msgs,
			db.Message{
				SessionID:     sessionB,
				Ordinal:       1,
				Role:          "user",
				Content:       "ignored user",
				ContentLength: len("ignored user"),
				Timestamp:     coretest.TsZero,
			},
			db.Message{
				SessionID:     sessionB,
				Ordinal:       2,
				Role:          "assistant",
				Model:         otherM,
				Content:       "ignored asst",
				ContentLength: len("ignored asst"),
				Timestamp:     coretest.TsZeroS1,
			},
		)

		coretest.InsertMessages(t, d.DB, msgs...)
		return d
	}

	t.Run("blank model returns nil", func(t *testing.T) {
		d := setup(t)
		scope, err := d.resolveAnalyticsMessageScope(
			t.Context(),
			[]string{sessionA},
			db.AnalyticsFilter{},
			false,
		)
		require.NoError(t, err)
		assert.Nil(t, scope)
	})

	t.Run("matching session has roles and content; other model has no rows", func(t *testing.T) {
		d := setup(t)
		scope, err := d.resolveAnalyticsMessageScope(
			t.Context(),
			[]string{sessionA, sessionB},
			db.AnalyticsFilter{Model: model},
			true,
		)
		require.NoError(t, err)
		require.NotNil(t, scope)

		bySession := scope

		// sessionA: user + assistant pair both emitted
		rowsA := bySession[sessionA]
		require.Len(t, rowsA, 2, "sessionA should have 2 matched rows")
		assert.Equal(t, "user", rowsA[0].Role)
		assert.Equal(t, "assistant", rowsA[1].Role)
		assert.Equal(t, "hello content", rowsA[0].Content)
		assert.Equal(t, "world content", rowsA[1].Content)

		// sessionB: no rows (assistant used a different model)
		assert.Empty(t, bySession[sessionB],
			"sessionB should yield no rows")
	})

	t.Run("includeContent=false omits content", func(t *testing.T) {
		d := setup(t)
		scope, err := d.resolveAnalyticsMessageScope(
			t.Context(),
			[]string{sessionA},
			db.AnalyticsFilter{Model: model},
			false,
		)
		require.NoError(t, err)
		require.NotNil(t, scope)

		rows := scope[sessionA]
		require.Len(t, rows, 2)
		for _, row := range rows {
			assert.Empty(t, row.Content, "content should be empty when includeContent=false")
		}
	})

	t.Run("deduplicates sessionIDs", func(t *testing.T) {
		d := setup(t)
		// Pass sessionA twice; resolver must not error or double-count.
		scope, err := d.resolveAnalyticsMessageScope(
			t.Context(),
			[]string{sessionA, sessionA},
			db.AnalyticsFilter{Model: model},
			false,
		)
		require.NoError(t, err)
		require.NotNil(t, scope)

		rows := scope[sessionA]
		assert.Len(t, rows, 2, "dedup should keep exactly 2 rows")
	})
}

func TestScopeUsageOutput(t *testing.T) {
	d := testDB(t)
	const start = "2026-06-10T09:59:00Z"
	const end = "2026-06-10T10:01:00Z"
	coretest.InsertSession(t, d.DB, "chat", "proj", func(s *db.Session) { s.StartedAt = coretest.Ptr(start) })
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "chat", Ordinal: 0, Role: "user", Content: "q", Timestamp: start},
		db.Message{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "a", Model: "alpha", Timestamp: end, HasOutputTokens: true, OutputTokens: 70})
	require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), "chat", []db.UsageEvent{
		{Source: "posit-assistant-classifier", Model: "alpha", OutputTokens: 500, DedupKey: "background"},
		{Source: "provider", Model: "alpha", OutputTokens: 10, DedupKey: "no-time"},
		{Source: "provider", Model: "alpha", OutputTokens: 20, DedupKey: "early", OccurredAt: start},
		{Source: "provider", Model: "alpha", OutputTokens: 40, DedupKey: "late", OccurredAt: end},
		{Source: "provider", Model: "beta", OutputTokens: 99, DedupKey: "other", OccurredAt: start},
	}))
	for _, tc := range []struct {
		hour             *int
		messages, tokens int
	}{{nil, 2, 70}, {coretest.Ptr(9), 1, 0}, {coretest.Ptr(10), 1, 70}} {
		stats, err := d.summaryMessageStats(t.Context(), []string{"chat"}, db.AnalyticsFilter{Model: "alpha", Timezone: "UTC", Hour: tc.hour})
		require.NoError(t, err)
		stat := stats["chat"]
		assert.Equal(t, tc.messages, stat.Messages)
		assert.Equal(t, tc.tokens, stat.OutputTokens)
	}
}

func TestModelOutputSources(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "mixed", "proj")
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "mixed", Role: "assistant", Model: "alpha", Content: "a", HasOutputTokens: true, OutputTokens: 50}, db.Message{SessionID: "mixed", Ordinal: 1, Role: "assistant", Model: "beta", Content: "b"})
	require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), "mixed", []db.UsageEvent{{Source: "provider", Model: "alpha", OutputTokens: 40, DedupKey: "a"}, {Source: "provider", Model: "beta", OutputTokens: 100, DedupKey: "b"}}))
	stats, err := d.summaryMessageStats(t.Context(), []string{"mixed"}, db.AnalyticsFilter{Model: "alpha,beta"})
	require.NoError(t, err)
	assert.Equal(t, 150, stats["mixed"].OutputTokens)
}

func TestAnalyticsDurationCoveringIndex(t *testing.T) {
	d := testDB(t)
	plan := coretest.QueryPlanOf(t, d.DB, analyticsScopeSQL("(?, ?)", false, scopeDuration), "a", "b")
	assert.Contains(t, plan, "USING COVERING INDEX idx_messages_velocity")
}
