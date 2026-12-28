//go:build pgtest

package postgres

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

// pgDayQuery resolves a single-day "day" Query for date/tz against a fixed
// far-future now, so the candidate range is the full local day and the
// report is never partial regardless of the wall clock.
func pgDayQuery(t *testing.T, date, tz string) activity.Query {
	t.Helper()
	now, err := time.Parse(time.RFC3339, "2030-01-01T00:00:00Z")
	require.NoError(t, err)
	q, err := activity.ResolveQuery(
		activity.QueryInput{Preset: "day", Date: date, Timezone: tz}, now)
	require.NoError(t, err)
	return q
}

// seedPGDailyFixture inserts two overlapping sessions on 2026-06-16
// (UTC), each with two timestamped messages, mirroring the SQLite
// fixture in internal/db/analyticsdb/activityreport_test.go.
func seedPGDailyFixture(t *testing.T, store *Store) {
	t.Helper()
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES
			('a', 'test-machine', 'proj1', 'claude',
			 '2026-06-16T10:00:00Z'::timestamptz,
			 '2026-06-16T10:02:00Z'::timestamptz, 2, 1),
			('b', 'test-machine', 'proj2', 'codex',
			 '2026-06-16T10:01:00Z'::timestamptz,
			 '2026-06-16T10:03:00Z'::timestamptz, 2, 1)`)
	require.NoError(t, err, "insert sessions")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			content_length, model
		) VALUES
			('a', 1, 'user', 'x',
			 '2026-06-16T10:00:00Z'::timestamptz, 1, ''),
			('a', 2, 'assistant', 'x',
			 '2026-06-16T10:02:00Z'::timestamptz, 1, 'opus'),
			('b', 1, 'user', 'x',
			 '2026-06-16T10:01:00Z'::timestamptz, 1, ''),
			('b', 2, 'assistant', 'x',
			 '2026-06-16T10:03:00Z'::timestamptz, 1, 'gpt5')`)
	require.NoError(t, err, "insert messages")
}

func TestPGActivityReportReadersAvoidPreparedStatements(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	seedPGDailyFixture(t, store)
	tx, err := store.DB().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	view := store.readView(tx)
	q := pgDayQuery(t, "2026-06-16", "UTC")
	q.Partial, q.EffectiveEnd = true, q.RangeEnd.Add(-time.Second)
	_, err = view.BuildActivityReportArtifacts(t.Context(), db.AnalyticsFilter{Timezone: "UTC"}, q, nil)
	require.NoError(t, err)
	for _, reader := range []string{
		"%AS web_search_requests%",
		"%SELECT session_id, ordinal, role, timestamp, model%",
		"%WITH terminal_events AS%",
	} {
		var prepared int
		require.NoError(t, tx.QueryRowContext(t.Context(),
			"SELECT count(*) FROM pg_prepared_statements WHERE statement LIKE $1", reader).Scan(&prepared))
		assert.Zero(t, prepared, "Activity reader must plan with its actual parameters: %s", reader)
	}
}

func TestPGActivityReportSourceProbeUsesMirrorSchema(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()

	before, err := store.ActivityReportSourceProbe(ctx)
	require.NoError(t, err)
	seedPGDailyFixture(t, store)
	after, err := store.ActivityReportSourceProbe(ctx)
	require.NoError(t, err)

	assert.Equal(t, before.SessionCount+2, after.SessionCount)
	assert.NotEmpty(t, after.MaxSessionModified)
	assert.Greater(t, after.MaxMessageID, before.MaxMessageID)

	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sync_metadata (key, value)
		VALUES ('activity_report_project_identity_generation', '1')`)
	require.NoError(t, err)
	afterIdentity, err := store.ActivityReportSourceProbe(ctx)
	require.NoError(t, err)
	assert.NotEqual(t, after, afterIdentity,
		"identity-only mirror updates must change the Activity probe")
}

// The probe reports the newest pricing time across model prices and the
// GenAI document, so a change to either refreshes open Activity reports. A
// table without a time does not hide the other's.
func TestPGActivityReportSourceProbeReportsNewestPricingTime(t *testing.T) {
	_, store := prepareUsageSchema(t, "agentsview_activity_probe_pricing_test")
	ctx := t.Context()
	for _, step := range []struct{ sql, want string }{
		{`SELECT 1`, ""},
		{`INSERT INTO genai_pricing (singleton, version, source, data_json)
		  VALUES (1, 'v1', 'embedded', '\x7b7d')`, ""},
		{`INSERT INTO model_pricing (model_pattern, updated_at)
		  VALUES ('probe-model', '2026-07-01T00:00:02Z')`, "2026-07-01 00:00:02+00"},
		{`UPDATE genai_pricing SET updated_at = '2026-07-02T00:00:00Z'`, "2026-07-02 00:00:00+00"},
	} {
		_, err := store.DB().ExecContext(ctx, step.sql)
		require.NoError(t, err, step.sql)
		probe, err := store.ActivityReportSourceProbe(ctx)
		require.NoError(t, err)
		assert.Equal(t, step.want, probe.MaxPricingUpdated, step.sql)
	}
}

func TestPGGetActivityReport(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()
	seedPGDailyFixture(t, store)

	r, err := store.GetActivityReport(
		ctx, db.AnalyticsFilter{Timezone: "UTC"},
		pgDayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, 2, r.Peak.Agents)
	assert.Equal(t, 2, r.Totals.Sessions)
	assert.Equal(t, 2, r.SessionsTotal)
	assert.GreaterOrEqual(t, len(r.ByModel), 2)
}

func TestPGActivityReportSecondRead(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	seedPGDailyFixture(t, store)
	ctx := t.Context()
	q := pgDayQuery(t, "2026-06-16", "UTC")
	f := db.AnalyticsFilter{Timezone: "UTC"}

	release, ok := (activityReportBackend{Store: store}).ActivityReportSecondRead()
	require.True(t, ok, "a pool-backed report can read usage while pairing")
	release()
	var poolProgress []activity.Progress
	pooled, err := store.BuildActivityReportArtifacts(ctx, f, q, func(p activity.Progress) {
		poolProgress = append(poolProgress, p)
	})
	require.NoError(t, err)
	require.Len(t, pooled.Sessions, 2)
	assert.Equal(t, 2, pooled.Report.Peak.Agents)

	// Force the transaction view to build rather than reuse the pooled report.
	store.runtimeState().activityKept.DeleteSlots(func(string) bool { return true })
	tx, err := store.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	view := store.readView(tx)
	_, ok = (activityReportBackend{Store: view}).ActivityReportSecondRead()
	require.False(t, ok, "a transaction view must read usage and candidates in order")
	var viewProgress []activity.Progress
	sequential, err := view.BuildActivityReportArtifacts(ctx, f, q, func(p activity.Progress) {
		viewProgress = append(viewProgress, p)
	})
	require.NoError(t, err)
	assert.Equal(t, pooled, sequential)
	assert.Equal(t, poolProgress, viewProgress)
}

// TestPGGetActivityReportOpenSessionWithInRangeMessageIncluded confirms a
// still-open session (no ended_at) that started before the range but has a
// message inside it is not dropped. The effective-end fallback uses the
// session's latest message timestamp, not started_at, matching SQLite.
// Mirrors the SQLite
// TestGetActivityReport_OpenSessionWithInRangeMessageIncluded.
func TestPGGetActivityReportOpenSessionWithInRangeMessageIncluded(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()

	// Started the day before, never closed (ended_at NULL), active in-range.
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES (
			'open', 'test-machine', 'proj1', 'claude',
			'2026-06-15T23:00:00Z'::timestamptz, NULL, 2, 1
		)`)
	require.NoError(t, err, "insert session")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			content_length, model
		) VALUES
			('open', 1, 'user', 'x',
			 '2026-06-16T10:00:00Z'::timestamptz, 1, ''),
			('open', 2, 'assistant', 'x',
			 '2026-06-16T10:02:00Z'::timestamptz, 1, 'opus')`)
	require.NoError(t, err, "insert messages")

	r, err := store.GetActivityReport(
		ctx, db.AnalyticsFilter{Timezone: "UTC"},
		pgDayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	ids := make(map[string]struct{}, len(r.BySession))
	for _, s := range r.BySession {
		ids[s.SessionID] = struct{}{}
	}
	assert.Contains(t, ids, "open",
		"open session active in-range must not be dropped by the started_at fallback")
	assert.Equal(t, 1, r.Totals.Sessions)
}

// TestPGGetActivityReportUsageCostAndTokens exercises the PG usage
// union + cost path: a single priced assistant message must surface
// its input and output tokens and computed cost in the day totals, matching
// the SQLite reference behavior.
func TestPGGetActivityReportUsageCostAndTokens(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()

	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES ('claude-sonnet-4-20250514', 3000000, 15000000, 0, 0, '2026-01-01T00:00:00Z')`)
	require.NoError(t, err, "insert pricing")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES (
			's1', 'test-machine', 'proj1', 'claude',
			'2026-06-16T10:30:00Z'::timestamptz,
			'2026-06-16T10:30:00Z'::timestamptz, 1, 1
		)`)
	require.NoError(t, err, "insert session")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			content_length, model, token_usage
		) VALUES (
			's1', 0, 'assistant', 'x',
			'2026-06-16T10:30:00Z'::timestamptz, 1,
			'claude-sonnet-4-20250514',
			'{"input_tokens":1000,"output_tokens":500}'
		)`)
	require.NoError(t, err, "insert message")

	r, err := store.GetActivityReport(
		ctx, db.AnalyticsFilter{Timezone: "UTC"},
		pgDayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, 1, r.Totals.Sessions)
	require.Len(t, r.Buckets, 288)
	assert.Equal(t, 1000, r.Buckets[126].InputTokens)
	assert.Equal(t, 500, r.Totals.OutputTokens)
	// Cost = (1000*3 + 500*15) / 1e6 = 0.0105
	assert.Equal(t, money.MustParseDollars("0.0105"), r.Totals.Cost)
	require.NotNil(t, r.Pricing)
	provenance := r.Pricing.Models["claude-sonnet-4-20250514"]
	require.Len(t, provenance.Resolutions, 1)
	assert.Equal(t, 1,
		provenance.Resolutions[0].Application.BaseRequestCount)
}

func TestPGGetActivityReportCopilotReportedCostReplacesSessionEstimates(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES
			('copilot-model-a', 10000000, 0, 0, 0, '2026-01-01T00:00:00Z'),
			('copilot-model-b', 20000000, 0, 0, 0, '2026-01-01T00:00:00Z')`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES (
			'copilot:activity-authoritative', 'test-machine', 'proj1', 'copilot',
			'2026-06-16T10:00:00Z'::timestamptz,
			'2026-06-16T10:10:00Z'::timestamptz, 1, 1
		)`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO usage_events (
			session_id, source, model, input_tokens, cost_microdollars,
			cost_status, cost_source, occurred_at, dedup_key
		) VALUES
			('copilot:activity-authoritative', 'shutdown', 'copilot-model-a',
			 1000000, NULL, '', '', '2026-06-16T10:05:00Z'::timestamptz, 'first'),
			('copilot:activity-authoritative', 'shutdown', 'copilot-model-b',
			 1000000, 30000, 'exact', 'copilot-reported',
			 '2026-06-16T10:10:00Z'::timestamptz, 'final')`)
	require.NoError(t, err)

	r, err := store.GetActivityReport(
		ctx, db.AnalyticsFilter{Timezone: "UTC"},
		pgDayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, money.MustParseDollars("0.03"), r.Totals.Cost)
	require.Len(t, r.BySession, 1)
	assert.Equal(t, money.MustParseDollars("0.03"), r.BySession[0].Cost)
	modelCosts := make(map[string]money.Money, len(r.ByModel))
	for _, model := range r.ByModel {
		modelCosts[model.Key] = model.Cost
	}
	assert.Equal(t, money.MustParseDollars("0.01"), modelCosts["copilot-model-a"])
	assert.Equal(t, money.MustParseDollars("0.02"), modelCosts["copilot-model-b"])
	assert.Equal(t, r.Totals.Cost,
		money.MustAdd(modelCosts["copilot-model-a"], modelCosts["copilot-model-b"]))
}

// TestPGGetActivityReportIncludesSubagentUsage mirrors the SQLite
// TestGetActivityReport_IncludesSubagentUsage: subagent and fork sessions
// are candidates so their usage lands in the totals (matching
// GetDailyUsage, which never filters by relationship_type). The fork's
// replayed usage row dedups away, so it adds a session row but no cost.
func TestPGGetActivityReportIncludesSubagentUsage(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()

	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES
			('root-model', 3000000, 15000000, 0, 0, '2026-01-01T00:00:00Z'),
			('sub-model', 3000000, 15000000, 0, 0, '2026-01-01T00:00:00Z')`)
	require.NoError(t, err, "insert pricing")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count,
			parent_session_id, relationship_type
		) VALUES
			('root', 'test-machine', 'proj1', 'claude',
			 '2026-06-16T10:00:00Z'::timestamptz,
			 '2026-06-16T10:10:00Z'::timestamptz, 1, 1, NULL, ''),
			('agent-sub', 'test-machine', 'proj1', 'claude',
			 '2026-06-16T10:02:00Z'::timestamptz,
			 '2026-06-16T10:04:00Z'::timestamptz, 1, 1, 'root', 'subagent'),
			('fork', 'test-machine', 'proj1', 'claude',
			 '2026-06-16T10:05:00Z'::timestamptz,
			 '2026-06-16T10:06:00Z'::timestamptz, 1, 1, 'root', 'fork')`)
	require.NoError(t, err, "insert sessions")
	_, err = store.DB().ExecContext(ctx, `UPDATE sessions SET is_automated = true WHERE id = 'agent-sub'`)
	require.NoError(t, err)

	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			content_length, model, token_usage,
			claude_message_id, claude_request_id
		) VALUES
			('root', 0, 'assistant', 'x',
			 '2026-06-16T10:00:00Z'::timestamptz, 1, 'root-model',
			 '{"input_tokens":1000,"output_tokens":500}', 'm-root', 'r-root'),
			('agent-sub', 0, 'assistant', 'y',
			 '2026-06-16T10:03:00Z'::timestamptz, 1, 'sub-model',
			 '{"input_tokens":2000,"output_tokens":700}', 'm-sub', 'r-sub'),
			('fork', 0, 'assistant', 'x',
			 '2026-06-16T10:05:00Z'::timestamptz, 1, 'root-model',
			 '{"input_tokens":1000,"output_tokens":500}', 'm-root', 'r-root')`)
	require.NoError(t, err, "insert messages")

	r, err := store.GetActivityReport(
		ctx, db.AnalyticsFilter{Timezone: "UTC"},
		pgDayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	ids := make(map[string]struct{}, len(r.BySession))
	for _, s := range r.BySession {
		ids[s.SessionID] = struct{}{}
	}
	assert.Contains(t, ids, "root")
	assert.Contains(t, ids, "agent-sub",
		"subagent session must be a candidate")
	assert.Contains(t, ids, "fork", "fork session must be a candidate")
	assert.Equal(t, 3, r.Totals.Sessions)
	assert.Equal(t, 2, r.Totals.InteractiveSessions, "subagents are not interactive conversations")
	assert.Equal(t, 1, r.Totals.SubagentSessions)
	assert.Zero(t, r.Totals.AutomatedSessions)
	assert.Equal(t, 1200, r.Totals.OutputTokens,
		"totals include subagent usage; the fork's replayed row dedups away")
	// Cost = root (1000*3+500*15)/1e6 + subagent (2000*3+700*15)/1e6; the
	// fork's duplicate row contributes nothing.
	assert.Equal(t, money.MustParseDollars("0.027"), r.Totals.Cost)
	_, err = store.DB().ExecContext(ctx, `UPDATE sessions SET entrypoint = 'sdk-cli', parent_session_id = NULL WHERE id = 'agent-sub'`)
	require.NoError(t, err)
	r, err = store.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, pgDayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, 1, r.Totals.SubagentSessions)
	assert.Zero(t, r.Totals.AutomatedSessions)
}

func TestPGGetActivityReportPricingModelsOnlyIncludeDedupSurvivors(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()

	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES
			('partial-model', 3000000, 15000000, 0, 0, '2026-01-01T00:00:00Z'),
			('complete-model', 3000000, 15000000, 0, 0, '2026-01-01T00:00:00Z')`)
	require.NoError(t, err, "insert pricing")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES
			('earlier', 'test-machine', 'proj1', 'claude',
			 '2026-06-16T10:30:00Z'::timestamptz,
			 '2026-06-16T10:30:00Z'::timestamptz, 1, 1),
			('later', 'test-machine', 'proj1', 'claude',
			 '2026-06-16T10:31:00Z'::timestamptz,
			 '2026-06-16T10:31:00Z'::timestamptz, 1, 1)`)
	require.NoError(t, err, "insert sessions")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			content_length, model, token_usage,
			claude_message_id, claude_request_id
		) VALUES
			('earlier', 0, 'assistant', 'x',
			 '2026-06-16T10:30:00Z'::timestamptz, 1,
			 'partial-model',
			 '{"input_tokens":1000,"output_tokens":500}', 'M1', 'R1'),
			('later', 0, 'assistant', 'x',
			 '2026-06-16T10:31:00Z'::timestamptz, 1,
			 'complete-model',
			 '{"input_tokens":2000,"output_tokens":900}', 'M1', 'R1')`)
	require.NoError(t, err, "insert messages")

	r, err := store.GetActivityReport(
		ctx, db.AnalyticsFilter{Timezone: "UTC"},
		pgDayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, 900, r.Totals.OutputTokens)
	require.NotNil(t, r.Pricing)
	assert.Contains(t, r.Pricing.Models, "complete-model")
	assert.NotContains(t, r.Pricing.Models, "partial-model")
}

// TestPGGetActivityReportExcludesOtherDays confirms the candidate-session
// window plus the usage ts-bounds keep a session whose only activity
// falls outside the target day from contributing to that day.
func TestPGGetActivityReportExcludesOtherDays(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()

	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES
			('today', 'test-machine', 'proj1', 'claude',
			 '2026-06-16T10:00:00Z'::timestamptz,
			 '2026-06-16T10:02:00Z'::timestamptz, 2, 1),
			('yesterday', 'test-machine', 'proj2', 'codex',
			 '2026-06-10T10:00:00Z'::timestamptz,
			 '2026-06-10T10:02:00Z'::timestamptz, 2, 1)`)
	require.NoError(t, err, "insert sessions")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			content_length, model
		) VALUES
			('today', 1, 'user', 'x',
			 '2026-06-16T10:00:00Z'::timestamptz, 1, ''),
			('today', 2, 'assistant', 'x',
			 '2026-06-16T10:02:00Z'::timestamptz, 1, 'opus'),
			('yesterday', 1, 'user', 'x',
			 '2026-06-10T10:00:00Z'::timestamptz, 1, ''),
			('yesterday', 2, 'assistant', 'x',
			 '2026-06-10T10:02:00Z'::timestamptz, 1, 'gpt5')`)
	require.NoError(t, err, "insert messages")

	r, err := store.GetActivityReport(
		ctx, db.AnalyticsFilter{Timezone: "UTC"},
		pgDayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	// Only the in-day session has timed intervals on 2026-06-16.
	assert.Equal(t, 1, r.Peak.Agents)
	require.Len(t, r.ByAgent, 1)
	assert.Equal(t, "claude", r.ByAgent[0].Key)
}

// reportSessionIDsPG collects the session IDs present in a report's
// BySession rows.
func reportSessionIDsPG(sessions []activity.SessionRow) map[string]struct{} {
	out := make(map[string]struct{}, len(sessions))
	for _, s := range sessions {
		out[s.SessionID] = struct{}{}
	}
	return out
}

// TestPGGetActivityReportPriorDayWithinPadExcluded confirms the PG
// candidate window uses the EXACT local day, not the +/-14h padded
// bounds: a session that began and ended on the prior day but lands
// inside the pad must NOT appear in the target day's report.
func TestPGGetActivityReportPriorDayWithinPadExcluded(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()

	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES
			('today', 'test-machine', 'proj1', 'claude',
			 '2026-06-16T10:00:00Z'::timestamptz,
			 '2026-06-16T10:02:00Z'::timestamptz, 2, 1),
			('prior', 'test-machine', 'proj2', 'codex',
			 '2026-06-15T12:00:00Z'::timestamptz,
			 '2026-06-15T12:05:00Z'::timestamptz, 2, 1)`)
	require.NoError(t, err, "insert sessions")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			content_length, model
		) VALUES
			('today', 1, 'user', 'x',
			 '2026-06-16T10:00:00Z'::timestamptz, 1, ''),
			('today', 2, 'assistant', 'x',
			 '2026-06-16T10:02:00Z'::timestamptz, 1, 'opus')`)
	require.NoError(t, err, "insert messages")

	r, err := store.GetActivityReport(
		ctx, db.AnalyticsFilter{Timezone: "UTC"},
		pgDayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	ids := reportSessionIDsPG(r.BySession)
	assert.Contains(t, ids, "today")
	assert.NotContains(t, ids, "prior", "prior-day session must not leak in")
	assert.Equal(t, 1, r.Totals.Sessions)
	assert.Equal(t, 0, r.Totals.UntimedSessions)
}

// TestPGGetActivityReportExcludesIneligibleUsage confirms the PG usage
// union applies the same eligibility filters as GetDailyUsage: a
// synthetic-model message carrying real token_usage must not inflate
// the day totals.
func TestPGGetActivityReportExcludesIneligibleUsage(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()

	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES ('claude-sonnet-4-20250514', 3000000, 15000000, 0, 0, '2026-01-01T00:00:00Z')`)
	require.NoError(t, err, "insert pricing")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES (
			's1', 'test-machine', 'proj1', 'claude',
			'2026-06-16T10:30:00Z'::timestamptz,
			'2026-06-16T10:31:00Z'::timestamptz, 2, 1
		)`)
	require.NoError(t, err, "insert session")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			content_length, model, token_usage
		) VALUES
			('s1', 0, 'assistant', 'x',
			 '2026-06-16T10:30:00Z'::timestamptz, 1,
			 'claude-sonnet-4-20250514',
			 '{"input_tokens":1000,"output_tokens":500}'),
			('s1', 1, 'assistant', 'y',
			 '2026-06-16T10:31:00Z'::timestamptz, 1,
			 '<synthetic>',
			 '{"input_tokens":9000,"output_tokens":7000}')`)
	require.NoError(t, err, "insert messages")

	r, err := store.GetActivityReport(
		ctx, db.AnalyticsFilter{Timezone: "UTC"},
		pgDayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, 500, r.Totals.OutputTokens, "synthetic message excluded")
	assert.Equal(t, money.MustParseDollars("0.0105"), r.Totals.Cost)
}

// TestPGGetActivityReportDedupUsesChronologicalOrder confirms that
// first-seen cross-session dedup uses timestamp order rather than database or
// candidate-ID order.
func TestPGGetActivityReportDedupUsesChronologicalOrder(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()

	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES ('claude-sonnet-4-20250514', 3000000, 15000000, 0, 0, '2026-01-01T00:00:00Z')`)
	require.NoError(t, err, "insert pricing")

	// dup-a: earlier timestamp and 500 output tokens -> the correct global
	// survivor of the shared source UUID fallback key.
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES (
			'dup-a', 'test-machine', 'proj1', 'claude',
			'2026-06-16T10:00:00Z'::timestamptz,
			'2026-06-16T10:00:00Z'::timestamptz, 1, 1
		)`)
	require.NoError(t, err, "insert dup-a session")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			content_length, model, token_usage,
			source_uuid
		) VALUES (
			'dup-a', 0, 'assistant', 'x',
			'2026-06-16T10:00:00Z'::timestamptz, 1,
			'claude-sonnet-4-20250514',
			'{"input_tokens":250,"output_tokens":500}', 'R1'
		)`)
	require.NoError(t, err, "insert dup-a message")

	// dup-b: same source UUID dedup identity as dup-a but a later timestamp
	// and 900 output tokens; the
	// first-seen dedup must drop it in favor of dup-a.
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES (
			'dup-b', 'test-machine', 'proj1', 'claude',
			'2026-06-16T10:05:00Z'::timestamptz,
			'2026-06-16T10:05:00Z'::timestamptz, 1, 1
		)`)
	require.NoError(t, err, "insert dup-b session")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			content_length, model, token_usage,
			source_uuid
		) VALUES (
			'dup-b', 0, 'assistant', 'x',
			'2026-06-16T10:05:00Z'::timestamptz, 1,
			'claude-sonnet-4-20250514',
			'{"input_tokens":450,"output_tokens":900}', 'R1'
		)`)
	require.NoError(t, err, "insert dup-b message")

	ids := []string{"dup-b", "dup-a"}

	q := pgDayQuery(t, "2026-06-16", "UTC")
	lower := usagedb.PaddedUTCBound(q.RangeStart.UTC().Format(time.RFC3339), -14)
	upper := usagedb.PaddedUTCBound(q.RangeEnd.UTC().Format(time.RFC3339), 14)
	pricing, err := store.loadPricingMap(ctx)
	require.NoError(t, err)
	digest, err := export.EffectivePricingDigest(pricing)
	require.NoError(t, err)
	usage, _, err := store.activityReportUsage(ctx, ids, lower, upper, q, nil, pricing, digest, nil)
	require.NoError(t, err)

	// The shared dedup identity leaves one survivor.
	var shared []activity.UsageRow
	for _, u := range usage {
		if u.SessionID == "dup-a" || u.SessionID == "dup-b" {
			shared = append(shared, u)
		}
	}
	require.Len(t, shared, 1, "only one dedup-identity row survives")
	require.Equal(t, "R1", shared[0].SourceUUID, "rows carry a source UUID")
	assert.Equal(t, "dup-a", shared[0].SessionID,
		"earlier-timestamp row sorts first")
	assert.Equal(t, 500, shared[0].OutputTokens, "dup-a survives first-seen")
}

func TestPGGetActivityReportFiltersAfterCrossSessionSnapshotSelection(
	t *testing.T,
) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES
			('activity-parent', 'test-machine', 'parent-project', 'claude',
			 '2026-06-16T10:00:00Z'::timestamptz,
			 '2026-06-16T10:00:00Z'::timestamptz, 1, 1),
			('activity-child', 'test-machine', 'child-project', 'claude',
			 '2026-06-16T10:01:00Z'::timestamptz,
			 '2026-06-16T10:01:00Z'::timestamptz, 1, 1);
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage, claude_message_id, claude_request_id
		) VALUES
			('activity-parent', 0, 'assistant', 'partial',
			 '2026-06-16T10:00:00Z'::timestamptz, 7, 'partial-model',
			 '{"input_tokens":10,"output_tokens":5}',
			 'activity-message', 'activity-request'),
			('activity-child', 0, 'assistant', 'complete',
			 '2026-06-16T10:01:00Z'::timestamptz, 8, 'complete-model',
			 '{"input_tokens":1000,"output_tokens":631}',
			 'activity-message', 'activity-request')`)
	require.NoError(t, err)

	parentReport, err := store.GetActivityReport(ctx, db.AnalyticsFilter{
		Project: "parent-project", Timezone: "UTC",
	}, pgDayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, 1, parentReport.Totals.Sessions)
	assert.Equal(t, 631, parentReport.Totals.OutputTokens,
		"the parent filter must retain the complete child snapshot")

	childReport, err := store.GetActivityReport(ctx, db.AnalyticsFilter{
		Project: "child-project", Timezone: "UTC",
	}, pgDayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, 1, childReport.Totals.Sessions)
	assert.Zero(t, childReport.Totals.OutputTokens,
		"the child source must not claim usage attributed to the parent")
}

func TestPGGetActivityReportDeduplicatesAfterProjectFilter(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES
			('excluded-earlier', 'test-machine', 'excluded-project', 'claude',
			 '2026-06-16T10:00:00Z'::timestamptz,
			 '2026-06-16T10:00:00Z'::timestamptz, 1, 1),
			('included-later', 'test-machine', 'included-project', 'claude',
			 '2026-06-16T10:01:00Z'::timestamptz,
			 '2026-06-16T10:01:00Z'::timestamptz, 1, 1);
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage, source_uuid
		) VALUES
			('excluded-earlier', 0, 'assistant', 'excluded',
			 '2026-06-16T10:00:00Z'::timestamptz, 8, 'model-x',
			 '{"input_tokens":10,"output_tokens":5}', 'shared-source'),
			('included-later', 0, 'assistant', 'included',
			 '2026-06-16T10:01:00Z'::timestamptz, 8, 'model-x',
			 '{"input_tokens":20,"output_tokens":631}', 'shared-source')`)
	require.NoError(t, err)

	report, err := store.GetActivityReport(ctx, db.AnalyticsFilter{
		Project: "included-project", Timezone: "UTC",
	}, pgDayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, 631, report.Totals.OutputTokens,
		"an excluded duplicate must not suppress included usage")
}

// TestPGGetActivityReportAutomationFilterAndSessionSplit confirms the shared
// AnalyticsFilter automation class is honored through the PG analytics WHERE
// builder and that the Totals carry the automated/interactive session-count
// split. Mirrors the SQLite
// TestGetActivityReport_AutomationFilterAndSessionSplit.
func TestPGGetActivityReportAutomationFilterAndSessionSplit(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()

	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count, is_automated
		) VALUES
			('auto1', 'test-machine', 'proj1', 'claude',
			 '2026-06-16T10:00:00Z'::timestamptz,
			 '2026-06-16T10:02:00Z'::timestamptz, 2, 1, TRUE),
			('auto2', 'test-machine', 'proj1', 'claude',
			 '2026-06-16T11:00:00Z'::timestamptz,
			 '2026-06-16T11:02:00Z'::timestamptz, 2, 1, TRUE),
			('human', 'test-machine', 'proj2', 'codex',
			 '2026-06-16T12:00:00Z'::timestamptz,
			 '2026-06-16T12:02:00Z'::timestamptz, 2, 1, FALSE)`)
	require.NoError(t, err, "insert sessions")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			content_length, model
		) VALUES
			('auto1', 1, 'user', 'x', '2026-06-16T10:00:00Z'::timestamptz, 1, ''),
			('auto1', 2, 'assistant', 'x', '2026-06-16T10:02:00Z'::timestamptz, 1, 'opus'),
			('auto2', 1, 'user', 'x', '2026-06-16T11:00:00Z'::timestamptz, 1, ''),
			('auto2', 2, 'assistant', 'x', '2026-06-16T11:02:00Z'::timestamptz, 1, 'opus'),
			('human', 1, 'user', 'x', '2026-06-16T12:00:00Z'::timestamptz, 1, ''),
			('human', 2, 'assistant', 'x', '2026-06-16T12:02:00Z'::timestamptz, 1, 'gpt5')`)
	require.NoError(t, err, "insert messages")

	tests := []struct {
		name            string
		filter          db.AnalyticsFilter
		wantAutomated   int
		wantInteractive int
		wantIDs         []string
	}{
		{
			name:            "all keeps both classes",
			filter:          db.AnalyticsFilter{Timezone: "UTC"},
			wantAutomated:   2,
			wantInteractive: 1,
			wantIDs:         []string{"auto1", "auto2", "human"},
		},
		{
			name:            "exclude automated keeps interactive only",
			filter:          db.AnalyticsFilter{Timezone: "UTC", ExcludeAutomated: true},
			wantAutomated:   0,
			wantInteractive: 1,
			wantIDs:         []string{"human"},
		},
		{
			name:            "exclude interactive keeps automated only",
			filter:          db.AnalyticsFilter{Timezone: "UTC", ExcludeInteractive: true},
			wantAutomated:   2,
			wantInteractive: 0,
			wantIDs:         []string{"auto1", "auto2"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, err := store.GetActivityReport(ctx, tc.filter,
				pgDayQuery(t, "2026-06-16", "UTC"))
			require.NoError(t, err)
			assert.Equal(t, len(tc.wantIDs), r.Totals.Sessions)
			assert.Equal(t, tc.wantAutomated, r.Totals.AutomatedSessions)
			assert.Equal(t, tc.wantInteractive, r.Totals.InteractiveSessions)
			ids := reportSessionIDsPG(r.BySession)
			require.Len(t, ids, len(tc.wantIDs))
			for _, id := range tc.wantIDs {
				assert.Contains(t, ids, id)
			}
		})
	}
}

func TestPGGetActivityReportSubagentFallsBackToParentTitle(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()

	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, session_name, first_message,
			relationship_type, parent_session_id, deleted_at,
			started_at, ended_at, message_count, user_message_count
		) VALUES
			('parent-named', 'test-machine', 'parent-proj', 'claude', 'auth-refactor', 'parent prompt',
			 '', NULL, NULL, '2026-06-14T09:00:00Z'::timestamptz, '2026-06-14T10:00:00Z'::timestamptz, 2, 1),
			('mid-deleted', 'test-machine', 'mid-proj', 'claude', 'deleted-mid-title', 'mid prompt',
			 'subagent', 'parent-named', '2026-06-15T12:00:00Z'::timestamptz, '2026-06-15T09:00:00Z'::timestamptz, '2026-06-15T10:00:00Z'::timestamptz, 2, 1),
			('child-unnamed', 'test-machine', 'child-proj', 'claude', NULL, 'private child prompt',
			 'subagent', 'parent-named', NULL, '2026-06-16T10:00:00Z'::timestamptz, '2026-06-16T10:05:00Z'::timestamptz, 2, 1),
			('child-through-deleted', 'test-machine', 'child-proj', 'claude', NULL, 'private leaf prompt',
			 'subagent', 'mid-deleted', NULL, '2026-06-16T10:06:00Z'::timestamptz, '2026-06-16T10:09:00Z'::timestamptz, 2, 1),
			('child-named', 'test-machine', 'child-proj', 'claude', 'Audit auth handler: token checks', 'private child prompt',
			 'subagent', 'parent-named', NULL, '2026-06-16T10:10:00Z'::timestamptz, '2026-06-16T10:15:00Z'::timestamptz, 2, 1),
			('parent-unnamed', 'test-machine', 'other-proj', 'claude', NULL, 'private parent prompt',
			 '', NULL, NULL, '2026-06-14T09:00:00Z'::timestamptz, '2026-06-14T10:00:00Z'::timestamptz, 2, 1),
			('child-orphan-title', 'test-machine', 'child-proj', 'claude', NULL, 'private child prompt',
			 'subagent', 'parent-unnamed', NULL, '2026-06-16T10:20:00Z'::timestamptz, '2026-06-16T10:25:00Z'::timestamptz, 2, 1)`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length, model
		) VALUES
			('child-unnamed', 1, 'user', 'go', '2026-06-16T10:00:00Z'::timestamptz, 2, ''),
			('child-unnamed', 2, 'assistant', 'ok', '2026-06-16T10:05:00Z'::timestamptz, 2, 'opus'),
			('child-through-deleted', 1, 'user', 'go', '2026-06-16T10:06:00Z'::timestamptz, 2, ''),
			('child-through-deleted', 2, 'assistant', 'ok', '2026-06-16T10:09:00Z'::timestamptz, 2, 'opus'),
			('child-named', 1, 'user', 'go', '2026-06-16T10:10:00Z'::timestamptz, 2, ''),
			('child-named', 2, 'assistant', 'ok', '2026-06-16T10:15:00Z'::timestamptz, 2, 'opus'),
			('child-orphan-title', 1, 'user', 'go', '2026-06-16T10:20:00Z'::timestamptz, 2, ''),
			('child-orphan-title', 2, 'assistant', 'ok', '2026-06-16T10:25:00Z'::timestamptz, 2, 'opus')`)
	require.NoError(t, err)

	r, err := store.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		pgDayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)

	titles := make(map[string]string, len(r.BySession))
	for _, row := range r.BySession {
		titles[row.SessionID] = row.Title
	}
	assert.Equal(t, "auth-refactor", titles["child-unnamed"])
	assert.Equal(t, "auth-refactor", titles["child-through-deleted"])
	assert.Equal(t, "Audit auth handler: token checks", titles["child-named"])
	assert.Equal(t, "child-proj", titles["child-orphan-title"])
}
