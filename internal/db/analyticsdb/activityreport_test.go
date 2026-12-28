package analyticsdb

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"math/rand/v2"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	pricingpkg "go.kenn.io/agentsview/internal/pricing"
)

func reportSessionIDs(sessions []activity.SessionRow) map[string]struct{} {
	out := make(map[string]struct{}, len(sessions))
	for _, s := range sessions {
		out[s.SessionID] = struct{}{}
	}
	return out
}

func TestActivityReportSecondReadLane(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s", "project-a", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:02:00Z")
	})
	coretest.SeedMessage(t, d.DB, "s", 1, "user", "2026-06-16T10:00:00Z", "")
	coretest.SeedMessage(t, d.DB, "s", 2, "assistant", "2026-06-16T10:02:00Z", "opus")
	q := dayQuery(t, "2026-06-16", "UTC")
	assertLaneFree := func(t *testing.T) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		for range db.BulkReadSlots {
			release, err := d.AcquireBulkRead(ctx)
			require.NoError(t, err)
			defer release()
		}
	}
	release, ok := (activityReportBackend{Analytics: d}).ActivityReportSecondRead()
	require.True(t, ok, "a free lane allows a second read")
	assert.Len(t, d.BulkReads.Slots, 1)
	release()
	assertLaneFree(t)

	for _, busy := range []bool{false, true} {
		t.Run(fmt.Sprintf("busy=%t", busy), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if busy {
				for range db.BulkReadSlots - 1 {
					release, err := d.AcquireBulkRead(ctx)
					require.NoError(t, err)
					defer release()
				}
			}
			_, err := d.BuildActivityReportArtifacts(ctx, db.AnalyticsFilter{Timezone: "UTC"}, q, func(p activity.Progress) {
				if busy && p.Phase == activity.ProgressLoadingSessions {
					release, ok := (activityReportBackend{Analytics: d}).ActivityReportSecondRead()
					if ok {
						release()
					}
					assert.False(t, ok, "the build holds the last bulk read slot")
				}
			})
			require.NoError(t, err)
		})
		assertLaneFree(t)
	}
}

// dayQuery resolves a single-day "day" Query for date/tz against a fixed
// far-future now, so the candidate range is the full local day and the
// report is never partial regardless of the wall clock.
func dayQuery(t *testing.T, date, tz string) activity.Query {
	t.Helper()
	now, err := time.Parse(time.RFC3339, "2030-01-01T00:00:00Z")
	require.NoError(t, err)
	q, err := activity.ResolveQuery(
		activity.QueryInput{Preset: "day", Date: date, Timezone: tz}, now)
	require.NoError(t, err)
	return q
}

func TestGetActivityReportAutomatedSubagentPrecedence(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "root", "project-a")
	coretest.InsertSession(t, d.DB, "deleted-root", "project-a")
	for _, tc := range []struct {
		id     string
		parent *string
	}{
		{"task", coretest.Ptr("root")},
		{"worker", nil},
		{"dangling-task", coretest.Ptr("deleted-root")},
	} {
		coretest.InsertSession(t, d.DB, tc.id, "project-a", func(s *db.Session) {
			s.ParentSessionID = tc.parent
			s.RelationshipType = "subagent"
			if tc.id == "dangling-task" {
				s.Entrypoint = "sdk-cli"
			}
			if tc.id == "worker" {
				// A parentless headless run has no parser relationship; the
				// write promotes it from its shape.
				s.SessionKind = "non-interactive"
				s.RelationshipType = ""
			}
			s.FirstMessage = coretest.Ptr("You are a code reviewer. Review this change.")
			s.UserMessageCount = 1
			s.StartedAt = coretest.Ptr("2026-06-14T10:00:00Z")
			s.EndedAt = coretest.Ptr("2026-06-14T10:01:00Z")
		})
		coretest.SeedMessage(t, d.DB, tc.id, 0, "assistant", "2026-06-14T10:00:00Z", "")
	}
	require.NoError(t, d.DeleteSession(t.Context(), "deleted-root"))
	_, err := d.Writer().Exec(t.Context(), db.ClearDanglingSubagentParentQuery("(?)"), "dangling-task")
	require.NoError(t, err)
	dangling, err := d.GetSession(t.Context(), "dangling-task")
	require.NoError(t, err)
	require.NotNil(t, dangling)
	require.Nil(t, dangling.ParentSessionID)
	require.Equal(t, "subagent", dangling.RelationshipType)
	require.True(t, dangling.IsAutomated)
	report, err := d.GetActivityReport(t.Context(), db.AnalyticsFilter{Timezone: "UTC"}, dayQuery(t, "2026-06-14", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, 2, report.Totals.SubagentSessions)
	assert.Equal(t, 1, report.Totals.AutomatedSessions)
	assert.Zero(t, report.Totals.InteractiveSessions)
}

func TestActivityReportMessageCounts(t *testing.T) {
	d := testDB(t)
	for _, id := range []string{"conversation", "lone", "delivery-only", "automated", "subagent", "other-project"} {
		coretest.InsertSession(t, d.DB, id, "project-a", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("2026-06-14T09:00:00Z")
			s.EndedAt = coretest.Ptr("2026-06-14T11:00:00Z")
			if id == "automated" {
				s.IsAutomated = true
			}
			if id == "subagent" {
				s.RelationshipType = "subagent"
			}
			if id == "other-project" {
				s.Project = "project-b"
			}
		})
	}
	messages := []db.Message{
		{Role: "user", Timestamp: "2026-06-14T09:59:59Z"},
		{Role: "user", Timestamp: "2026-06-14T10:00:00Z"},
		{Role: "assistant", Timestamp: "2026-06-14T10:04:59.999999Z"},
		{Role: "user", Timestamp: "2026-06-14T10:05:00Z"},
		{Role: "assistant", Timestamp: "2026-06-14T10:10:00Z"},
		{Role: "assistant", Timestamp: "2026-06-14T10:10:30.499Z"},
		{Role: "assistant", Timestamp: "2026-06-14T10:10:30.500Z"},
		{Role: "user"},
		{Role: "user", Timestamp: "2026-06-14T10:01:00Z", SourceSubtype: "tool_result"},
		{Role: "user", Timestamp: "2026-06-14T10:06:00Z", SourceSubtype: "harness_message"},
		{Role: "assistant", Timestamp: "2026-06-14T10:02:00Z", IsSystem: true},
		{Role: "user", Timestamp: "2026-06-14T10:03:00Z", IsSystem: true},
		{Role: "tool", Timestamp: "2026-06-14T10:04:00Z"},
		{Role: "user", Timestamp: "2026-06-14T10:invalid"},
		{Role: "user", Timestamp: "2026-06-14T10:02:00Z", SourceType: "inherited"},
	}
	for i := range messages {
		messages[i].SessionID = "conversation"
		messages[i].Ordinal = i
		messages[i].Content = "message"
	}
	coretest.InsertMessages(t, d.DB, messages...)
	coretest.SeedMessage(t, d.DB, "lone", 0, "user", "2026-06-14T10:08:00Z", "")
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "delivery-only", Ordinal: 0, Role: "user", Content: "message",
		Timestamp: "2026-06-14T10:06:00Z", SourceSubtype: "harness_message",
	})
	coretest.SeedMessage(t, d.DB, "other-project", 0, "user", "2026-06-14T10:00:00Z", "")
	for _, id := range []string{"automated", "subagent"} {
		coretest.SeedMessage(t, d.DB, id, 0, "user", "2026-06-14T10:00:00Z", "")
		coretest.SeedMessage(t, d.DB, id, 1, "assistant", "2026-06-14T10:00:00Z", "")
	}
	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "custom", Timezone: "UTC", BucketOverride: "5m",
		From: "2026-06-14T10:00:00Z", To: "2026-06-14T10:15:00Z",
	}, time.Date(2026, 6, 14, 10, 10, 30, 500_000_000, time.UTC))
	require.NoError(t, err)

	for _, tc := range []struct {
		name            string
		filter          db.AnalyticsFilter
		user, assistant []int
	}{
		{"all", db.AnalyticsFilter{}, []int{2, 2, 0}, []int{3, 0, 2}},
		{"project", db.AnalyticsFilter{Project: "project-a"}, []int{1, 2, 0}, []int{3, 0, 2}},
		{"interactive", db.AnalyticsFilter{Project: "project-a", ExcludeAutomated: true}, []int{1, 2, 0}, []int{2, 0, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			artifacts, err := d.BuildActivityReportArtifacts(t.Context(), tc.filter, q, nil)
			require.NoError(t, err)
			var user, assistant []int
			for _, bucket := range artifacts.Report.Buckets {
				user = append(user, bucket.UserMessages)
				assistant = append(assistant, bucket.AssistantMessages)
			}
			assert.Equal(t, tc.user, user)
			assert.Equal(t, tc.assistant, assistant)
			page, err := activity.PageSessions(artifacts.Sessions, artifacts.Membership,
				activity.SessionPageOptions{BucketRange: &activity.BucketRange{Start: 1, End: 2}})
			require.NoError(t, err)
			assert.Contains(t, reportSessionIDs(page.Sessions), "lone")
			assert.NotContains(t, reportSessionIDs(page.Sessions), "delivery-only")
			assert.False(t, artifacts.Membership["lone"].Contains(0))
		})
	}
}

func TestSQLiteActivityReportCandidatesMatchGoPairingAtScanBounds(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "edge", "p", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-15T23:54:59Z")
		s.EndedAt = coretest.Ptr("2026-06-17T00:20:00Z")
	})
	events := []activity.ActivityEvent{
		{SessionID: "edge", Ordinal: 1, Timestamp: "2026-06-15T23:54:59Z", Role: "user"},
		{SessionID: "edge", Ordinal: 2, Timestamp: "2026-06-15T23:59:30Z", Role: "assistant", Model: "old"},
		{SessionID: "edge", Ordinal: 3, Timestamp: "2026-06-15T23:59:20Z", Role: "assistant", Model: "ignored"},
		{SessionID: "edge", Ordinal: 4, Timestamp: "", Role: "user"},
		{SessionID: "edge", Ordinal: 5, Timestamp: "not-a-timestamp", Role: "assistant", Model: "malformed"},
		{SessionID: "edge", Ordinal: 6, Timestamp: "2026-06-16T23:59:00Z", Role: "user"},
		{SessionID: "edge", Ordinal: 7, Timestamp: "2026-06-17T00:20:00Z", Role: "assistant", Model: "new"},
	}
	for _, event := range events {
		coretest.SeedMessage(t, d.DB, event.SessionID, event.Ordinal, event.Role, event.Timestamp, event.Model)
	}
	q := dayQuery(t, "2026-06-16", "UTC")
	want := activity.PairActivityEvents(
		events, q.RangeStart, q.EffectiveEnd,
		time.Duration(q.GapCapSeconds)*time.Second,
	)

	got, err := d.activityReportCandidates(ctx, []string{"edge"}, q)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestSQLiteActivityReportMessageQueryUsesExistingSessionIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	plan := coretest.QueryPlanOf(t, d.DB, activityReportMessagesSQL, `["session"]`)
	assert.Contains(t, plan, "USING COVERING INDEX idx_messages_velocity")
	assert.NotContains(t, plan, "idx_messages_activity_timestamp")
	assert.NotContains(t, plan, "SCAN messages")
	assert.NotContains(t, plan, "TEMP B-TREE")
}

func TestSQLiteActivityReportCandidatesMatchGoPairingWithoutModels(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "modelless", "p", func(s *db.Session) {
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:09:00Z")
	})
	events := []activity.ActivityEvent{
		{SessionID: "modelless", Ordinal: 0, Timestamp: "2026-06-16T10:00:00Z", Role: "user"},
		{SessionID: "modelless", Ordinal: 1, Timestamp: "2026-06-16T10:01:00Z", Role: "assistant"},
		{SessionID: "modelless", Ordinal: 2, Timestamp: "2026-06-16T10:02:00Z", Role: "user"},
		{SessionID: "modelless", Ordinal: 3, Timestamp: "2026-06-16T10:03:00Z", Role: "assistant"},
		{SessionID: "modelless", Ordinal: 4, Timestamp: "2026-06-16T10:04:00Z", Role: "assistant", Model: "model-a"},
		{SessionID: "modelless", Ordinal: 5, Timestamp: "2026-06-16T10:05:00Z", Role: "user"},
		{SessionID: "modelless", Ordinal: 6, Timestamp: "2026-06-16T10:06:00Z", Role: "assistant"},
		{SessionID: "modelless", Ordinal: 7, Timestamp: "2026-06-16T10:07:00Z", Role: "user"},
		{SessionID: "modelless", Ordinal: 8, Timestamp: "2026-06-16T10:08:00Z", Role: "assistant", Model: "model-b"},
		{SessionID: "modelless", Ordinal: 9, Timestamp: "2026-06-16T10:09:00Z", Role: "user"},
	}
	for _, event := range events {
		coretest.SeedMessage(t, d.DB, event.SessionID, event.Ordinal, event.Role, event.Timestamp, event.Model)
	}
	q := dayQuery(t, "2026-06-16", "UTC")
	want := activity.PairActivityEvents(
		events, q.RangeStart, q.EffectiveEnd,
		time.Duration(q.GapCapSeconds)*time.Second,
	)

	got, err := d.activityReportCandidates(t.Context(), []string{"modelless"}, q)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	priors := make([]string, 0, len(got))
	for _, candidate := range got {
		priors = append(priors, candidate.PriorModel)
	}
	assert.Equal(t, []string{
		"unknown", "unknown", "unknown", "unknown",
		"model-a", "model-a", "model-a", "model-a", "model-b",
	}, priors)
}

func TestSQLiteActivityReportTerminalQuerySeeksSessionsWithStaleStats(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	_, err := d.Writer().Exec(ctx, `ANALYZE;
		DELETE FROM sqlite_stat1 WHERE idx IN ('idx_tool_result_events_terminal', 'idx_tool_result_events_session');
		INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES
			('tool_result_events', 'idx_tool_result_events_terminal', '2 1 1'),
			('tool_result_events', 'idx_tool_result_events_session', '856763 28');
		ANALYZE sqlite_schema;`)
	require.NoError(t, err)
	reader, err := db.OpenReadOnly(ctx, d.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	q := dayQuery(t, "2026-06-16", "UTC")
	plan := coretest.QueryPlanOf(t, reader, activityReportTerminalCandidatesSQL, `["session"]`,
		q.RangeStart.Add(-5*time.Minute).UnixMicro(), q.EffectiveEnd.UnixMicro())
	assert.Contains(t, plan, "MATERIALIZE terminal_events")
	assert.Contains(t, plan, "SEARCH tre USING INDEX idx_tool_result_events_terminal (session_id=?")
	assert.NotContains(t, plan, "SCAN tre")
	assert.Contains(t, plan,
		"SEARCH prior USING INDEX idx_messages_assistant_model (session_id=? AND ordinal<?)")
}

func TestSQLiteActivityReportCandidateSourceStopsOnCancellation(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "cancel", "p", func(s *db.Session) {
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:03:00Z")
	})
	for ordinal, timestamp := range []string{
		"2026-06-16T10:00:00Z",
		"2026-06-16T10:01:00Z",
		"2026-06-16T10:02:00Z",
		"2026-06-16T10:03:00Z",
	} {
		coretest.SeedMessage(t, d.DB, "cancel", ordinal, "user", timestamp, "")
	}
	ctx, cancel := context.WithCancel(t.Context())
	seen := 0
	err := d.activityReportCandidateSource(
		[]string{"cancel"}, dayQuery(t, "2026-06-16", "UTC"),
	)(ctx, func(activity.IntervalCandidate) error {
		seen++
		cancel()
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, seen)
}

func TestSQLiteActivityReportCandidateSourceDoesNotRequireGlobalTimestampIndex(
	t *testing.T,
) {
	d := testDB(t)
	_, err := d.Writer().Exec(t.Context(), `DROP INDEX IF EXISTS idx_messages_activity_timestamp`)
	require.NoError(t, err)
	coretest.InsertSession(t, d.DB, "legacy-index", "p", func(s *db.Session) {
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:01:00Z")
	})
	coretest.SeedMessage(t, d.DB, "legacy-index", 0, "user", "2026-06-16T10:00:00Z", "")
	coretest.SeedMessage(t, d.DB, "legacy-index", 1, "assistant", "2026-06-16T10:01:00Z", "model")

	candidates, err := d.activityReportCandidates(
		t.Context(), []string{"legacy-index"},
		dayQuery(t, "2026-06-16", "UTC"),
	)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
}

func TestGetActivityReport_InlineToolCompletionResetsGapCap(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "inline-completion", "tools", func(s *db.Session) {
		s.Agent = "grok"
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:11:00Z")
	})
	coretest.SeedMessage(t, d.DB, "inline-completion", 0, "user",
		"2026-06-16T10:00:00Z", "")
	coretest.SeedMessage(t, d.DB, "inline-completion", 1, "assistant",
		"2026-06-16T10:01:00Z", "model-x")
	coretest.SeedMessage(t, d.DB, "inline-completion", 2, "assistant",
		"2026-06-16T10:11:00Z", "model-x")
	timingInsertToolResultEvent(t, d, "inline-completion", 1, 0,
		"sample-call", "completed", "2026-06-16T10:10:00Z", 1)

	report, err := d.GetActivityReport(
		t.Context(), db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"),
	)
	require.NoError(t, err)
	require.Len(t, report.BySession, 1)
	require.NotNil(t, report.BySession[0].AgentMinutes)
	assert.InDelta(t, 7.0, *report.BySession[0].AgentMinutes, 1e-9)
}

func TestGetActivityReport_ToolCompletionAfterRangeClosesFinalMessage(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "completion-after-range", "tools", func(s *db.Session) {
		s.Agent = "grok"
		s.StartedAt = coretest.Ptr("2026-06-16T23:59:00Z")
		s.EndedAt = coretest.Ptr("2026-06-17T00:01:00Z")
	})
	coretest.SeedMessage(t, d.DB, "completion-after-range", 0, "assistant",
		"2026-06-16T23:59:00Z", "model-x")
	timingInsertToolResultEvent(t, d, "completion-after-range", 0, 0,
		"sample-call", "completed", "2026-06-17T00:01:00Z", 1)

	report, err := d.GetActivityReport(
		t.Context(), db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"),
	)
	require.NoError(t, err)
	require.Len(t, report.BySession, 1)
	require.NotNil(t, report.BySession[0].AgentMinutes)
	assert.InDelta(t, 1.0, *report.BySession[0].AgentMinutes, 1e-9)
}

func BenchmarkSQLiteActivityReportCandidateSource100K(b *testing.B) {
	d, ids, q := seedSQLiteActivityReportCandidateBenchmark(b)
	source := d.activityReportCandidateSQL(ids, q, nil)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		count := 0
		err := source(b.Context(), func(activity.IntervalCandidate) error {
			count++
			return nil
		})
		require.NoError(b, err)
		require.Equal(b, 100_000, count)
	}
}

// BenchmarkSQLiteActivityReportRunsWarm100K reads the runs of 1,000 kept
// sessions that hold 100,000 candidates.
func BenchmarkSQLiteActivityReportRunsWarm100K(b *testing.B) {
	d, ids, q := seedSQLiteActivityReportCandidateBenchmark(b)
	runs, _, err := d.activityReportRuns(b.Context(), ids, q)
	require.NoError(b, err)
	require.Len(b, runs, len(ids))
	require.Equal(b, len(ids), d.activityMemo.Len())
	rewriteActivityModels(b, d, "reread", ids...)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		runs, _, err := d.activityReportRuns(b.Context(), ids, q)
		require.NoError(b, err)
		require.Empty(b, rereadRuns(runs, "reread"))
	}
}

func seedSQLiteActivityReportCandidateBenchmark(b *testing.B) (*Analytics, []string, activity.Query) {
	b.Helper()
	d := testDB(b)
	const sessionCount = 1_000
	_, err := d.Writer().Exec(b.Context(), `
		WITH RECURSIVE n(i) AS (
			VALUES(1) UNION ALL SELECT i + 1 FROM n WHERE i < ?
		)
		INSERT INTO sessions(id, project, started_at, ended_at, message_count)
		SELECT printf('bench-%06d', i), 'bench',
			'2026-07-01T10:00:00Z', '2026-07-01T11:40:00Z', 101
		FROM n`, sessionCount)
	require.NoError(b, err)
	_, err = d.Writer().Exec(b.Context(), `
		WITH RECURSIVE n(i) AS (
			VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 100
		)
		INSERT INTO messages(session_id, ordinal, role, content, timestamp, model)
		SELECT s.id, n.i, 'assistant', 'x',
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-07-01T10:00:00Z', printf('+%d minutes', n.i)), 'model'
		FROM sessions s CROSS JOIN n`)
	require.NoError(b, err)
	ids := make([]string, sessionCount)
	for i := range ids {
		ids[i] = fmt.Sprintf("bench-%06d", i+1)
	}
	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "month", Date: "2026-07-01", Timezone: "UTC",
	}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(b, err)
	return d, ids, q
}

// BenchmarkSQLiteActivityReportCandidateSourceLongSession covers the opposite
// archive shape from the many-session benchmark: one transcript with a large
// ordinal index range. It guards against accidentally turning the successor or
// prior-model lookup into a per-candidate linear scan.
func BenchmarkSQLiteActivityReportCandidateSourceLongSession(b *testing.B) {
	d := testDB(b)
	const messageCount = 100_001
	_, err := d.Writer().Exec(b.Context(), `
		INSERT INTO sessions(
			id, project, started_at, ended_at, message_count
		) VALUES (
			'bench-long', 'bench', '2026-07-01T00:00:00Z',
			'2026-07-02T03:46:40Z', ?
		)`, messageCount)
	require.NoError(b, err)
	_, err = d.Writer().Exec(b.Context(), `
		WITH RECURSIVE n(i) AS (
			VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < ?
		)
		INSERT INTO messages(
			session_id, ordinal, role, content, timestamp, model
		)
		SELECT 'bench-long', i,
			CASE WHEN i % 2 = 0 THEN 'user' ELSE 'assistant' END,
			'x',
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-07-01T00:00:00Z',
				printf('+%d seconds', i)),
			CASE WHEN i % 2 = 0 THEN '' ELSE 'model' END
		FROM n`, messageCount-1)
	require.NoError(b, err)
	full, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "month", Date: "2026-07-01", Timezone: "UTC",
	}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(b, err)
	narrow, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "custom", Timezone: "UTC",
		From: "2026-07-02T00:00:00Z", To: "2026-07-02T01:00:00Z",
	}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(b, err)
	for _, benchmark := range []struct {
		name string
		q    activity.Query
		want int
	}{
		{name: "full-100k", q: full, want: messageCount - 1},
		{name: "narrow-3900", q: narrow, want: 3900},
	} {
		b.Run(benchmark.name, func(b *testing.B) {
			source := d.activityReportCandidateSQL([]string{"bench-long"}, benchmark.q, nil)
			b.ReportAllocs()
			for range b.N {
				count := 0
				err := source(b.Context(), func(activity.IntervalCandidate) error {
					count++
					return nil
				})
				require.NoError(b, err)
				require.Equal(b, benchmark.want, count)
			}
		})
	}
}

// BenchmarkSQLiteActivityReportCandidateSourceModelless covers a transcript
// whose assistant turns record no model. Each candidate looks back for the
// latest assistant turn with a model, so a lookup that steps through every
// earlier message grows with the square of the session length.
func BenchmarkSQLiteActivityReportCandidateSourceModelless(b *testing.B) {
	d := testDB(b)
	const messageCount = 2_000
	_, err := d.Writer().Exec(b.Context(), `
		INSERT INTO sessions(
			id, project, started_at, ended_at, message_count
		) VALUES (
			'bench-modelless', 'bench', '2026-07-01T00:00:00Z',
			'2026-07-01T00:33:19Z', ?
		)`, messageCount)
	require.NoError(b, err)
	_, err = d.Writer().Exec(b.Context(), `
		WITH RECURSIVE n(i) AS (
			VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < ?
		)
		INSERT INTO messages(
			session_id, ordinal, role, content, timestamp, model
		)
		SELECT 'bench-modelless', i,
			CASE WHEN i % 2 = 0 THEN 'user' ELSE 'assistant' END,
			substr(hex(zeroblob(1000)), 1, 1500),
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-07-01T00:00:00Z',
				printf('+%d seconds', i)),
			''
		FROM n`, messageCount-1)
	require.NoError(b, err)
	_, err = d.Writer().Exec(b.Context(), `ANALYZE`)
	require.NoError(b, err)
	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "month", Date: "2026-07-01", Timezone: "UTC",
	}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(b, err)
	source := d.activityReportCandidateSQL([]string{"bench-modelless"}, q, nil)
	b.ReportAllocs()
	for b.Loop() {
		count := 0
		err := source(b.Context(), func(candidate activity.IntervalCandidate) error {
			count++
			if candidate.PriorModel != "unknown" {
				return fmt.Errorf("prior model %q, want unknown", candidate.PriorModel)
			}
			return nil
		})
		require.NoError(b, err)
		require.Equal(b, messageCount-1, count)
	}
}

func BenchmarkSQLiteActivityReportArtifacts100K(b *testing.B) {
	d, _, q := seedSQLiteActivityReportBenchmark(b)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		artifacts, err := d.BuildActivityReportArtifacts(
			b.Context(), db.AnalyticsFilter{Timezone: "UTC"}, q, nil,
		)
		require.NoError(b, err)
		require.Len(b, artifacts.Sessions, 100_000)
		page, err := activity.PageSessions(
			artifacts.Sessions, artifacts.Membership, activity.SessionPageOptions{},
		)
		require.NoError(b, err)
		report := artifacts.Report
		report.BySession = page.Sessions
		encoded, err := json.Marshal(report)
		require.NoError(b, err)
		b.ReportMetric(float64(len(encoded)), "response_bytes")
	}
}

func seedSQLiteActivityReportBenchmark(
	b *testing.B,
) (*Analytics, []string, activity.Query) {
	b.Helper()

	d := testDB(b)
	const sessionCount = 100_000
	_, err := d.Writer().Exec(b.Context(), `
		WITH RECURSIVE n(i) AS (
			VALUES(1) UNION ALL SELECT i + 1 FROM n WHERE i < ?
		)
		INSERT INTO sessions(id, project, started_at, ended_at, message_count)
		SELECT printf('bench-%06d', i), 'bench',
			'2026-07-01T10:00:00Z', '2026-07-28T10:02:00Z', 2
		FROM n`, sessionCount)
	require.NoError(b, err)
	_, err = d.Writer().Exec(b.Context(), `
		WITH RECURSIVE n(i) AS (
			VALUES(1) UNION ALL SELECT i + 1 FROM n WHERE i < ?
		)
		INSERT INTO messages(session_id, ordinal, role, content, timestamp, model)
		SELECT printf('bench-%06d', i), 1, 'user', 'x',
			printf('2026-07-%02dT10:00:00Z', 1 + (i % 28)), ''
		FROM n
		UNION ALL
		SELECT printf('bench-%06d', i), 2, 'assistant', 'x',
			printf('2026-07-%02dT10:02:00Z', 1 + (i % 28)), 'model'
		FROM n WHERE i % 10 != 0`, sessionCount)
	require.NoError(b, err)
	ids := make([]string, sessionCount)
	for i := range ids {
		ids[i] = fmt.Sprintf("bench-%06d", i+1)
	}
	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "month", Date: "2026-07-01", Timezone: "UTC",
	}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(b, err)
	return d, ids, q
}

func TestGetActivityReport_BasicConcurrency(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	// Two overlapping sessions on 2026-06-16 (UTC), each two messages.
	// started_at/ended_at are set explicitly so the candidate-session
	// window anchors on the target day regardless of the wall clock; a
	// created_at fallback would drift to the prior/next day when the
	// suite runs near UTC midnight.
	coretest.InsertSession(t, d.DB, "a", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:02:00Z")
	})
	coretest.SeedMessage(t, d.DB, "a", 1, "user", "2026-06-16T10:00:00Z", "")
	coretest.SeedMessage(t, d.DB, "a", 2, "assistant", "2026-06-16T10:02:00Z", "opus")
	coretest.InsertSession(t, d.DB, "b", "proj2", func(s *db.Session) {
		s.Agent = "codex"
		s.StartedAt = coretest.Ptr("2026-06-16T10:01:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:03:00Z")
	})
	coretest.SeedMessage(t, d.DB, "b", 1, "user", "2026-06-16T10:01:00Z", "")
	coretest.SeedMessage(t, d.DB, "b", 2, "assistant", "2026-06-16T10:03:00Z", "gpt5")

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, 2, r.Peak.Agents)
	assert.Equal(t, 2, r.Totals.Sessions)
	assert.Equal(t, 2, r.SessionsTotal)
	assert.GreaterOrEqual(t, len(r.ByModel), 2)
}

func TestActivityReportEmptyProjectsMapExcludesUnrelatedObservations(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.SeedProjectIdentityObservation(t, d.DB, "unrelated-project")

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Empty(t, r.BySession)
	assert.Empty(t, r.Projects)
}

func TestGetActivityReport_UsageCostAndTokens(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:  "claude-sonnet-4-20250514",
		InputPerMTok:  money.MustParseDollars("3.0"),
		OutputPerMTok: money.MustParseDollars("15.0"),
	}}), "UpsertModelPricing")

	coretest.InsertSession(t, d.DB, "s1", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:30:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:30:00Z")
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID:  "s1",
		Ordinal:    0,
		Role:       "assistant",
		Content:    "x",
		Timestamp:  "2026-06-16T10:30:00Z",
		Model:      "claude-sonnet-4-20250514",
		TokenUsage: jsontext.Value(`{"input_tokens":1000,"output_tokens":500}`),
	})

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, 1, r.Totals.Sessions)
	assert.Equal(t, 500, r.Totals.OutputTokens)
	// Cost = (1000*3 + 500*15) / 1e6 = 0.0105
	assert.Equal(t, money.MustParseDollars("0.0105"), r.Totals.Cost)
	require.NotNil(t, r.Pricing)
	provenance := r.Pricing.Models["claude-sonnet-4-20250514"]
	require.Len(t, provenance.Resolutions, 1)
	assert.Equal(t, 1,
		provenance.Resolutions[0].Application.BaseRequestCount)
}

func TestGetActivityReportFiltersAfterCrossSessionSnapshotSelection(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "activity-parent", "parent-project", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "activity-child", "child-project", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:01:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:01:00Z")
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "activity-parent", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-06-16T10:00:00Z", Model: "partial-model",
			TokenUsage: jsontext.Value(
				`{"input_tokens":10,"output_tokens":5}`),
			ClaudeMessageID: "activity-message",
			ClaudeRequestID: "activity-request",
		},
		db.Message{
			SessionID: "activity-child", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-06-16T10:01:00Z", Model: "complete-model",
			TokenUsage: jsontext.Value(
				`{"input_tokens":1000,"output_tokens":631}`),
			ClaudeMessageID: "activity-message",
			ClaudeRequestID: "activity-request",
		},
	)

	parentReport, err := d.GetActivityReport(ctx, db.AnalyticsFilter{
		Project: "parent-project", Timezone: "UTC",
	}, dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, 1, parentReport.Totals.Sessions)
	assert.Equal(t, 631, parentReport.Totals.OutputTokens,
		"the parent filter must retain the complete child snapshot")

	childReport, err := d.GetActivityReport(ctx, db.AnalyticsFilter{
		Project: "child-project", Timezone: "UTC",
	}, dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, 1, childReport.Totals.Sessions)
	assert.Zero(t, childReport.Totals.OutputTokens,
		"the child source must not claim usage attributed to the parent")
}

func TestGetActivityReportDeduplicatesAfterProjectFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "excluded-earlier", "excluded-project", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "included-later", "included-project", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:01:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:01:00Z")
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "excluded-earlier", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-06-16T10:00:00Z", Model: "model-x",
			TokenUsage: jsontext.Value(`{"input_tokens":10,"output_tokens":5}`),
			SourceUUID: "shared-source",
		},
		db.Message{
			SessionID: "included-later", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-06-16T10:01:00Z", Model: "model-x",
			TokenUsage: jsontext.Value(`{"input_tokens":20,"output_tokens":631}`),
			SourceUUID: "shared-source",
		},
	)

	report, err := d.GetActivityReport(ctx, db.AnalyticsFilter{
		Project: "included-project", Timezone: "UTC",
	}, dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, 631, report.Totals.OutputTokens,
		"an excluded duplicate must not suppress included usage")
}

func TestLoadActivityReportUsageCandidatesBoundsFilteredWorkingSet(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "candidate", "included-project", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "snapshot-peer", "excluded-project", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:01:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:01:00Z")
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "candidate", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-06-16T10:00:00Z", Model: "partial-model",
			TokenUsage:      jsontext.Value(`{"input_tokens":10,"output_tokens":5}`),
			ClaudeMessageID: "shared-message", ClaudeRequestID: "shared-request",
		},
		db.Message{
			SessionID: "snapshot-peer", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-06-16T10:01:00Z", Model: "complete-model",
			TokenUsage:      jsontext.Value(`{"input_tokens":20,"output_tokens":631}`),
			ClaudeMessageID: "shared-message", ClaudeRequestID: "shared-request",
		},
	)
	for i := range 64 {
		id := fmt.Sprintf("unrelated-%02d", i)
		coretest.InsertSession(t, d.DB, id, "excluded-project", func(s *db.Session) {
			s.Agent = "claude"
			s.StartedAt = coretest.Ptr("2026-06-16T11:00:00Z")
			s.EndedAt = coretest.Ptr("2026-06-16T11:00:00Z")
		})
		coretest.InsertMessages(t, d.DB, db.Message{
			SessionID: id, Ordinal: 0, Role: "assistant",
			Timestamp: "2026-06-16T11:00:00Z", Model: "unrelated-model",
			TokenUsage: jsontext.Value(`{"input_tokens":1,"output_tokens":1}`),
		})
	}

	capture := &coretest.SessionExportQueryCapture{Inner: d.Reader()}
	candidates, _, _, err := d.loadActivityReportUsageCandidatesFrom(
		ctx, capture, []string{"candidate"},
		"2026-06-15T10:00:00Z", "2026-06-17T10:00:00Z", false)
	require.NoError(t, err)
	require.Len(t, candidates, 2,
		"the working set contains the candidate and its Claude peer only")
	assert.ElementsMatch(t, []string{"candidate", "snapshot-peer"}, []string{
		candidates[0].Scan.SessionID,
		candidates[1].Scan.SessionID,
	})

	// Returning only matching rows is insufficient: scanning unrelated usage
	// before filtering made a day report scale with the entire archive.
	var details []string
	for _, captured := range capture.Queries {
		rows, err := d.Reader().QueryContext(
			ctx, "EXPLAIN QUERY PLAN "+captured.Query, captured.Args...,
		)
		require.NoError(t, err)
		defer rows.Close()
		details = append(details, coretest.ExplainQueryPlanDetails(t, rows)...)
		require.NoError(t, rows.Close())
	}
	plan := strings.Join(details, "\n")
	assert.NotContains(t, plan, "SCAN m ",
		"candidate and peer lookups must not scan unrelated message history")
	assert.Contains(t, plan,
		"idx_messages_claude_snapshot (claude_message_id=? AND claude_request_id=?)")
}

func TestGetSessionUsageRowsPricesCanonicalClaudeSnapshotAcrossSessions(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:  "claude-sonnet-test",
		OutputPerMTok: money.MustParseDollars("1"),
	}}), "UpsertModelPricing")

	coretest.InsertSession(t, d.DB, "root", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "child", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:02Z")
		s.ParentSessionID = coretest.Ptr("root")
		s.RelationshipType = "subagent"
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "root", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-06-16T10:00:00Z",
			Model:     "claude-sonnet-test",
			TokenUsage: jsontext.Value(
				`{"input_tokens":2,"output_tokens":5}`),
			ClaudeMessageID: "msg-stream",
			ClaudeRequestID: "req-stream",
		},
		db.Message{
			SessionID: "child", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-06-16T10:00:01Z",
			Model:     "claude-sonnet-test",
			TokenUsage: jsontext.Value(
				`{"input_tokens":2,"output_tokens":631}`),
			ClaudeMessageID: "msg-stream",
			ClaudeRequestID: "req-stream",
		},
	)

	rowSet, err := d.GetSessionUsageRows(ctx, []string{"root", "child"})
	require.NoError(t, err)
	require.Len(t, rowSet.Rows, 1)
	assert.Equal(t, money.Money{Microdollars: 631}, rowSet.Rows[0].Cost)
}

// The usage sort moves each candidate once instead of many times. Its order
// must match a stable sort on the same keys, including ties, equivalent
// instants written differently, and unparseable timestamps.
func TestSortActivityReportUsageCandidatesMatchesStableSort(t *testing.T) {
	t.Parallel()
	stamps := []string{
		"2026-06-16T10:00:00Z", "2026-06-16T05:00:00-05:00",
		"2026-06-16T10:00:00.5Z", "2026-06-16T09:59:59Z", "", "bad",
	}
	rng := rand.New(rand.NewPCG(1, 2))
	candidates := make([]ActivityReportUsageCandidate, 500)
	for i := range candidates {
		ts := stamps[rng.IntN(len(stamps))]
		parsed, err := db.ParseTimestamp(ts)
		candidates[i] = ActivityReportUsageCandidate{
			Scan: db.DailyUsageScanRow{
				SessionID:   []string{"a", "b", "c"}[rng.IntN(3)],
				Ts:          ts,
				UsageSource: []string{"message", "event"}[rng.IntN(2)],
				// ProviderID is not a sort key; it identifies each candidate.
				ProviderID: strconv.Itoa(i),
			},
			Ts: parsed, ValidTS: err == nil, ordinal: int64(rng.IntN(3)),
		}
	}
	want := slices.Clone(candidates)
	sort.SliceStable(want, func(i, j int) bool {
		a, b := want[i], want[j]
		if a.ValidTS && b.ValidTS {
			if !a.Ts.Equal(b.Ts) {
				return a.Ts.Before(b.Ts)
			}
		} else {
			if a.ValidTS != b.ValidTS {
				return a.ValidTS
			}
			if a.Scan.Ts != b.Scan.Ts {
				return a.Scan.Ts < b.Scan.Ts
			}
		}
		if a.Scan.SessionID != b.Scan.SessionID {
			return a.Scan.SessionID < b.Scan.SessionID
		}
		if a.ordinal != b.ordinal {
			return a.ordinal < b.ordinal
		}
		return compareDailyUsageSemantic(a.Scan, b.Scan) < 0
	})
	sortActivityReportUsageCandidates(candidates)
	providers := func(cs []ActivityReportUsageCandidate) []string {
		out := make([]string, len(cs))
		for i, c := range cs {
			out[i] = c.Scan.ProviderID
		}
		return out
	}
	assert.Equal(t, providers(want), providers(candidates))
}

func TestSQLiteSessionUsageRowLessEquivalentInstantUsesSessionOrder(t *testing.T) {
	t.Parallel()
	instant := time.Date(2026, 6, 16, 10, 0, 0, 0, time.UTC)
	parent := sqliteSessionUsageOrderedRow{
		scan: db.UsageScanRow{
			SessionID: "a-parent",
			Ts:        "2026-06-16T10:00:00Z",
		},
		ts:      instant,
		validTS: true,
	}
	child := sqliteSessionUsageOrderedRow{
		scan: db.UsageScanRow{
			SessionID: "z-child",
			Ts:        "2026-06-16T05:00:00-05:00",
		},
		ts:      instant,
		validTS: true,
	}
	sessionOrder := map[string]int{"z-child": 0, "a-parent": 1}

	assert.False(t, sqliteSessionUsageRowLess(parent, child, sessionOrder))
	assert.True(t, sqliteSessionUsageRowLess(child, parent, sessionOrder))
}

func TestSQLiteActivityReportRowStatusCanonicalizesKimiAliasByTimestamp(t *testing.T) {
	tests := []struct {
		name         string
		timestamp    string
		canonical    string
		expectedCost money.Money
	}{
		{
			name:         "before cutoff",
			timestamp:    "2026-07-18T23:59:59Z",
			canonical:    pricingpkg.KimiK26Canonical,
			expectedCost: money.MustParseDollars("1"),
		},
		{
			name:         "at cutoff",
			timestamp:    "2026-07-19T00:00:00Z",
			canonical:    pricingpkg.KimiK3Canonical,
			expectedCost: money.MustParseDollars("2"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolver := export.NewPricingResolver([]export.EffectivePricingRow{
				{
					ModelPattern: pricingpkg.KimiK26Canonical,
					Rates: export.ModelRates{
						InputPerMTok: money.MustParseDollars("1"),
					},
				},
				{
					ModelPattern: pricingpkg.KimiK3Canonical,
					Rates: export.ModelRates{
						InputPerMTok: money.MustParseDollars("2"),
					},
				},
			})

			cost, priced, contributes, err := sqliteActivityReportRowStatus(
				db.DailyUsageScanRow{
					UsageSource: "provider",
					Model:       "daimon-kimi-code",
					Ts:          tt.timestamp,
					PricingTS:   tt.timestamp,
					InputTokens: 1_000_000,
				},
				resolver,
			)

			require.NoError(t, err)
			assert.True(t, priced)
			assert.True(t, contributes)
			assert.Equal(t, tt.expectedCost, cost)
			block, err := resolver.BuildBlock()
			require.NoError(t, err)
			require.Contains(t, block.Models, "daimon-kimi-code")
			resolutions := block.Models["daimon-kimi-code"].Resolutions
			require.Len(t, resolutions, 1)
			assert.Equal(t, tt.canonical, resolutions[0].PricedModel)
			assert.NotContains(t, block.Models, tt.canonical)
		})
	}
}

func TestSQLiteActivityReportRowStatusPrefersExactCustomKimiAlias(t *testing.T) {
	t.Parallel()
	resolver := export.NewPricingResolver([]export.EffectivePricingRow{
		{
			ModelPattern: "daimon-kimi-code",
			Rates: export.ModelRates{
				InputPerMTok: money.MustParseDollars("7"),
				Source:       export.PricingRowSourceCustom,
			},
		},
		{
			ModelPattern: pricingpkg.KimiK3Canonical,
			Rates: export.ModelRates{
				InputPerMTok: money.MustParseDollars("2"),
				Source:       export.PricingRowSourceFetched,
			},
		},
	})

	cost, priced, contributes, err := sqliteActivityReportRowStatus(
		db.DailyUsageScanRow{
			UsageSource: "provider",
			Model:       "daimon-kimi-code",
			Ts:          "2026-07-19T00:00:00Z",
			PricingTS:   "2026-07-19T00:00:00Z",
			InputTokens: 1_000_000,
		},
		resolver,
	)

	require.NoError(t, err)
	assert.True(t, priced)
	assert.True(t, contributes)
	assert.Equal(t, money.MustParseDollars("7"), cost)
	block, err := resolver.BuildBlock()
	require.NoError(t, err)
	require.Contains(t, block.Models, "daimon-kimi-code")
	resolutions := block.Models["daimon-kimi-code"].Resolutions
	require.Len(t, resolutions, 1)
	assert.Equal(t, "daimon-kimi-code", resolutions[0].PricedModel)
}

func TestGetActivityReport_CopilotReportedCostReplacesSessionEstimates(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{
		{ModelPattern: "copilot-model-a", InputPerMTok: money.MustParseDollars("10")},
		{ModelPattern: "copilot-model-b", InputPerMTok: money.MustParseDollars("20")},
	}))
	coretest.InsertSession(t, d.DB, "copilot:activity-authoritative", "proj1", func(s *db.Session) {
		s.Agent = "copilot"
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:10:00Z")
	})
	reportedCost := money.MustParseDollars("0.03")
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx,
		"copilot:activity-authoritative",
		[]db.UsageEvent{
			{
				Source: "shutdown", Model: "copilot-model-a",
				InputTokens: 1_000_000,
				OccurredAt:  "2026-06-16T10:05:00Z", DedupKey: "first",
			},
			{
				Source: "shutdown", Model: "copilot-model-b",
				InputTokens: 1_000_000,
				Cost:        &reportedCost, CostStatus: "exact",
				CostSource: db.CopilotReportedCostSource,
				OccurredAt: "2026-06-16T10:10:00Z", DedupKey: "final",
			},
		},
	))

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, reportedCost, r.Totals.Cost)
	require.Len(t, r.BySession, 1)
	assert.Equal(t, reportedCost, r.BySession[0].Cost)
	modelCosts := make(map[string]money.Money, len(r.ByModel))
	for _, model := range r.ByModel {
		modelCosts[model.Key] = model.Cost
	}
	assert.Equal(t, money.MustParseDollars("0.01"), modelCosts["copilot-model-a"])
	assert.Equal(t, money.MustParseDollars("0.02"), modelCosts["copilot-model-b"])
	assert.Equal(t, r.Totals.Cost,
		money.MustAdd(modelCosts["copilot-model-a"], modelCosts["copilot-model-b"]))
}

func TestGetActivityReport_PricingModelsOnlyIncludeDedupSurvivors(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern:  "partial-model",
			InputPerMTok:  money.MustParseDollars("3.0"),
			OutputPerMTok: money.MustParseDollars("15.0"),
		},
		{
			ModelPattern:  "complete-model",
			InputPerMTok:  money.MustParseDollars("3.0"),
			OutputPerMTok: money.MustParseDollars("15.0"),
		},
	}), "UpsertModelPricing")

	coretest.InsertSession(t, d.DB, "earlier", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:30:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:30:00Z")
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "earlier", Ordinal: 0, Role: "assistant", Content: "x",
		Timestamp:       "2026-06-16T10:30:00Z",
		Model:           "partial-model",
		ClaudeMessageID: "m-dup", ClaudeRequestID: "r-dup",
		TokenUsage: jsontext.Value(`{"input_tokens":1000,"output_tokens":500}`),
	})
	coretest.InsertSession(t, d.DB, "later", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:31:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:31:00Z")
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "later", Ordinal: 0, Role: "assistant", Content: "x",
		Timestamp:       "2026-06-16T10:31:00Z",
		Model:           "complete-model",
		ClaudeMessageID: "m-dup", ClaudeRequestID: "r-dup",
		TokenUsage: jsontext.Value(`{"input_tokens":2000,"output_tokens":900}`),
	})

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	require.NotNil(t, r.Pricing)
	assert.Contains(t, r.Pricing.Models, "complete-model")
	assert.NotContains(t, r.Pricing.Models, "partial-model")
}

// TestGetActivityReport_IncludesSubagentUsage confirms subagent and fork
// sessions are candidates so their usage lands in the totals, keeping the
// activity cost consistent with GetDailyUsage (which never filters by
// relationship_type). A fork whose only usage row replays the root's
// Claude ids contributes a session row but no extra cost: the aggregator's
// first-seen dedup collapses the duplicate, the same guarantee
// GetDailyUsage relies on.
func TestGetActivityReport_IncludesSubagentUsage(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{
		{ModelPattern: "root-model", InputPerMTok: money.MustParseDollars("3.0"), OutputPerMTok: money.MustParseDollars("15.0")},
		{ModelPattern: "sub-model", InputPerMTok: money.MustParseDollars("3.0"), OutputPerMTok: money.MustParseDollars("15.0")},
	}), "UpsertModelPricing")

	coretest.InsertSession(t, d.DB, "root", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:10:00Z")
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "root", Ordinal: 0, Role: "assistant", Content: "x",
		Timestamp: "2026-06-16T10:00:00Z", Model: "root-model",
		ClaudeMessageID: "m-root", ClaudeRequestID: "r-root",
		TokenUsage: jsontext.Value(`{"input_tokens":1000,"output_tokens":500}`),
	})
	coretest.InsertSession(t, d.DB, "agent-sub", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.ParentSessionID = coretest.Ptr("root")
		s.RelationshipType = "subagent"
		s.StartedAt = coretest.Ptr("2026-06-16T10:02:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:04:00Z")
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "agent-sub", Ordinal: 0, Role: "assistant", Content: "y",
		Timestamp: "2026-06-16T10:03:00Z", Model: "sub-model",
		ClaudeMessageID: "m-sub", ClaudeRequestID: "r-sub",
		TokenUsage: jsontext.Value(`{"input_tokens":2000,"output_tokens":700}`),
	})
	// Fork replaying the root's message: same Claude ids, so the dedup
	// must drop its usage row while the session itself still appears.
	coretest.InsertSession(t, d.DB, "fork", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.ParentSessionID = coretest.Ptr("root")
		s.RelationshipType = "fork"
		s.StartedAt = coretest.Ptr("2026-06-16T10:05:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:06:00Z")
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "fork", Ordinal: 0, Role: "assistant", Content: "x",
		Timestamp: "2026-06-16T10:05:00Z", Model: "root-model",
		ClaudeMessageID: "m-root", ClaudeRequestID: "r-root",
		TokenUsage: jsontext.Value(`{"input_tokens":1000,"output_tokens":500}`),
	})

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	ids := reportSessionIDs(r.BySession)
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
}

// TestGetActivityReport_ExcludesOtherDays confirms the candidate-session
// window and the usage ts-bounds keep a session whose only activity
// falls outside the target day from contributing to that day.
func TestGetActivityReport_ExcludesOtherDays(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "today", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:02:00Z")
	})
	coretest.SeedMessage(t, d.DB, "today", 1, "user", "2026-06-16T10:00:00Z", "")
	coretest.SeedMessage(t, d.DB, "today", 2, "assistant", "2026-06-16T10:02:00Z", "opus")

	coretest.InsertSession(t, d.DB, "yesterday", "proj2", func(s *db.Session) {
		s.Agent = "codex"
		s.StartedAt = coretest.Ptr("2026-06-10T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-10T10:02:00Z")
	})
	coretest.SeedMessage(t, d.DB, "yesterday", 1, "user", "2026-06-10T10:00:00Z", "")
	coretest.SeedMessage(t, d.DB, "yesterday", 2, "assistant", "2026-06-10T10:02:00Z", "gpt5")

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	// Only the in-day session has timed intervals on 2026-06-16.
	assert.Equal(t, 1, r.Peak.Agents)
	require.Len(t, r.ByAgent, 1)
	assert.Equal(t, "claude", r.ByAgent[0].Key)
}

// TestGetActivityReport_PriorDayWithinPadExcluded confirms the candidate
// window uses the EXACT local day, not the +/-14h padded bounds: a
// session that began and ended on the prior day but lands inside the
// pad must NOT appear as an untimed session in the target day's report.
func TestGetActivityReport_PriorDayWithinPadExcluded(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "today", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:02:00Z")
	})
	coretest.SeedMessage(t, d.DB, "today", 1, "user", "2026-06-16T10:00:00Z", "")
	coretest.SeedMessage(t, d.DB, "today", 2, "assistant", "2026-06-16T10:02:00Z", "opus")

	// Prior-day session at 2026-06-15T12:00Z: within the old -14h pad
	// (2026-06-15T10:00Z) but outside the exact 2026-06-16 UTC window.
	coretest.InsertSession(t, d.DB, "prior", "proj2", func(s *db.Session) {
		s.Agent = "codex"
		s.StartedAt = coretest.Ptr("2026-06-15T12:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-15T12:05:00Z")
	})

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	ids := reportSessionIDs(r.BySession)
	assert.Contains(t, ids, "today")
	assert.NotContains(t, ids, "prior", "prior-day session must not leak in")
	assert.Equal(t, 1, r.Totals.Sessions)
	assert.Equal(t, 0, r.Totals.UntimedSessions)
}

// TestGetActivityReport_UntimedSessionOnDayIncluded confirms a session
// that started on the target day but has no timestamped messages still
// appears in the report as an untimed candidate.
func TestGetActivityReport_UntimedSessionOnDayIncluded(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "untimed", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T09:00:00Z")
	})

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	ids := reportSessionIDs(r.BySession)
	assert.Contains(t, ids, "untimed")
	assert.Equal(t, 1, r.Totals.UntimedSessions)
}

// TestGetActivityReport_EmptyStringEndedAtIncluded confirms the overlap
// predicate uses NULLIF so a session with an empty-string ended_at but a
// valid started_at on the target day is not excluded by COALESCE
// treating an empty string as a real upper bound.
func TestGetActivityReport_EmptyStringEndedAtIncluded(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "empty-end", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T09:00:00Z")
		s.EndedAt = coretest.Ptr("")
	})

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	ids := reportSessionIDs(r.BySession)
	assert.Contains(t, ids, "empty-end", "empty ended_at must fall back to started_at")
}

// TestGetActivityReport_SubSecondDayStartIncluded confirms a session whose
// only activity lands in the first sub-second of the day is not dropped by
// SQLite's lexicographic TEXT comparison. A stored RFC3339Nano value like
// "2026-06-14T00:00:00.123Z" sorts before a Z-suffixed day-start bound
// ("2026-06-14T00:00:00Z") because '.' < 'Z', so a Z-suffixed bound would
// wrongly exclude it. The zone-less day bound fixes that.
func TestGetActivityReport_SubSecondDayStartIncluded(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "subsec", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-14T00:00:00.123Z")
		s.EndedAt = coretest.Ptr("2026-06-14T00:00:00.123Z")
	})
	coretest.SeedMessage(t, d.DB, "subsec", 0, "user", "2026-06-14T00:00:00.123Z", "")
	coretest.SeedMessage(t, d.DB, "subsec", 1, "assistant", "2026-06-14T00:00:00.456Z", "opus")

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-14", "UTC"))
	require.NoError(t, err)
	ids := reportSessionIDs(r.BySession)
	assert.Contains(t, ids, "subsec",
		"first-sub-second session must not be dropped by the day-start bound")
	assert.GreaterOrEqual(t, r.Totals.Sessions, 1)
}

// TestGetActivityReport_ExcludesIneligibleUsage confirms the usage union
// applies the same eligibility filters as GetDailyUsage: a message with
// an empty model and empty token_usage must not inflate the day totals.
func TestGetActivityReport_ExcludesIneligibleUsage(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:  "claude-sonnet-4-20250514",
		InputPerMTok:  money.MustParseDollars("3.0"),
		OutputPerMTok: money.MustParseDollars("15.0"),
	}}), "UpsertModelPricing")

	coretest.InsertSession(t, d.DB, "s1", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:30:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:31:00Z")
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID:  "s1",
		Ordinal:    0,
		Role:       "assistant",
		Content:    "x",
		Timestamp:  "2026-06-16T10:30:00Z",
		Model:      "claude-sonnet-4-20250514",
		TokenUsage: jsontext.Value(`{"input_tokens":1000,"output_tokens":500}`),
	})
	// Ineligible: a synthetic-model message carrying real token_usage.
	// UsageMessageEligibility drops m.model == '<synthetic>', so these
	// tokens must NOT leak into the day totals even though the blob is
	// non-empty.
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID:  "s1",
		Ordinal:    1,
		Role:       "assistant",
		Content:    "y",
		Timestamp:  "2026-06-16T10:31:00Z",
		Model:      "<synthetic>",
		TokenUsage: jsontext.Value(`{"input_tokens":9000,"output_tokens":7000}`),
	})

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, 500, r.Totals.OutputTokens, "synthetic message excluded")
	assert.Equal(t, money.MustParseDollars("0.0105"), r.Totals.Cost)
}

// TestGetActivityReport_HourlyRange exercises a multi-day custom range so
// the bucket auto-policy selects hourly buckets, and confirms the fetch
// window spans the whole range: a session whose only activity falls on the
// middle day populates the hourly bucket that contains it.
func TestGetActivityReport_HourlyRange(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "mid", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-17T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-17T10:30:00Z")
	})
	coretest.SeedMessage(t, d.DB, "mid", 1, "user", "2026-06-17T10:00:00Z", "")
	coretest.SeedMessage(t, d.DB, "mid", 2, "assistant", "2026-06-17T10:30:00Z", "opus")

	// 3-day span -> hourly buckets per the auto policy.
	now, err := time.Parse(time.RFC3339, "2030-01-01T00:00:00Z")
	require.NoError(t, err)
	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "custom", Timezone: "UTC",
		From: "2026-06-16T00:00:00Z", To: "2026-06-19T00:00:00Z",
	}, now)
	require.NoError(t, err)

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, q)
	require.NoError(t, err)
	assert.Equal(t, "hour", r.BucketUnit)
	assert.Equal(t, 72, r.BucketCount, "3 days of hourly buckets")
	// The 30-min gap caps to 5 min and lands in the 2026-06-17T10:00 bucket.
	var found bool
	for _, b := range r.Buckets {
		if b.Start == "2026-06-17T10:00:00Z" {
			found = true
			assert.Equal(t, "2026-06-17T11:00:00Z", b.End)
			assert.InDelta(t, 5.0, b.AgentMinutes, 1e-9,
				"mid-range hourly bucket is populated")
		}
	}
	assert.True(t, found, "the 2026-06-17T10:00 hourly bucket must be present")
}

// TestGetActivityReport_UsageDedupOrdering checks parsed time and session-ID ties before source UUID deduplication.
func TestGetActivityReport_UsageDedupOrdering(t *testing.T) {
	for _, tc := range []struct {
		name, firstID, secondID, secondTimestamp string
		firstOutput, secondOutput, wantOutput    int
	}{
		{"parsed time", "z-earlier", "a-later", "2026-06-16T10:30:00.123Z", 500, 9000, 500},
		{"equal instant uses session ID before token payload", "z-session", "a-session", "2026-06-16T05:30:00-05:00", 500, 9000, 9000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
				ModelPattern:  "claude-sonnet-4-20250514",
				InputPerMTok:  money.MustParseDollars("3.0"),
				OutputPerMTok: money.MustParseDollars("15.0"),
			}}), "UpsertModelPricing")

			coretest.InsertSession(t, d.DB, tc.firstID, "proj1", func(s *db.Session) {
				s.Agent = "claude"
				s.StartedAt = coretest.Ptr("2026-06-16T10:30:00Z")
				s.EndedAt = coretest.Ptr("2026-06-16T10:30:00Z")
			})
			coretest.InsertMessages(t, d.DB, db.Message{
				SessionID: tc.firstID, Ordinal: 0, Role: "assistant", Content: "x",
				Timestamp:  "2026-06-16T10:30:00Z",
				Model:      "claude-sonnet-4-20250514",
				SourceUUID: "src-dup",
				TokenUsage: jsontext.Value(fmt.Sprintf(`{"input_tokens":1000,"output_tokens":%d}`, tc.firstOutput)),
			})
			coretest.InsertSession(t, d.DB, tc.secondID, "proj2", func(s *db.Session) {
				s.Agent = "claude"
				s.StartedAt = coretest.Ptr("2026-06-16T10:30:00Z")
				s.EndedAt = coretest.Ptr("2026-06-16T10:30:00Z")
			})
			coretest.InsertMessages(t, d.DB, db.Message{
				SessionID: tc.secondID, Ordinal: 0, Role: "assistant", Content: "x",
				Timestamp:  tc.secondTimestamp,
				Model:      "claude-sonnet-4-20250514",
				SourceUUID: "src-dup",
				TokenUsage: jsontext.Value(fmt.Sprintf(`{"input_tokens":1000,"output_tokens":%d}`, tc.secondOutput)),
			})

			r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
				dayQuery(t, "2026-06-16", "UTC"))
			require.NoError(t, err)
			assert.Equal(t, tc.wantOutput, r.Totals.OutputTokens,
				"first-seen dedup follows parsed time, then session ID")
		})
	}
}

// TestGetActivityReport_TitleSkipsEmptyDisplayName confirms the Title fallback
// null-checks each candidate independently: an empty (non-NULL) display_name
// must not mask a real session_name. A nested COALESCE(display_name,
// session_name) would return an empty string and be NULLIF'd away, wrongly
// skipping to first_message. RenameSession stores a literal empty string (only
// nil clears to NULL), so this reproduces a session renamed to "" that still
// has a session_name.
func TestGetActivityReport_TitleSkipsEmptyDisplayName(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.SessionName = coretest.Ptr("real-session-name")
		s.FirstMessage = coretest.Ptr("first message text")
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:02:00Z")
	})
	require.NoError(t, d.RenameSession(ctx, "s", coretest.Ptr("")))
	coretest.SeedMessage(t, d.DB, "s", 1, "user", "2026-06-16T10:00:00Z", "")
	coretest.SeedMessage(t, d.DB, "s", 2, "assistant", "2026-06-16T10:02:00Z", "opus")

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	require.Len(t, r.BySession, 1)
	assert.Equal(t, "real-session-name", r.BySession[0].Title,
		"empty display_name must not mask the real session_name")
}

func TestGetActivityReport_TitleNeverFallsBackToFirstMessage(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	ids := []string{
		"remote~codex:019b1df2-99e1-7a65-abc1-281612345678",
		"remote~codex:019b1df2-a095-7975-91f5-0fdd89abcdef",
		"qwenpaw:workspace:10011223344@im.wechat",
		"qwenpaw:workspace:10055667788@im.wechat",
	}
	for _, id := range ids {
		coretest.InsertSession(t, d.DB, id, "safe-project", func(s *db.Session) {
			s.Agent = "codex"
			s.FirstMessage = coretest.Ptr("distinctive private prompt sentinel")
			s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
			s.EndedAt = coretest.Ptr("2026-06-16T10:02:00Z")
		})
		coretest.SeedMessage(t, d.DB, id, 1, "user", "2026-06-16T10:00:00Z", "")
		coretest.SeedMessage(t, d.DB, id, 2, "assistant", "2026-06-16T10:02:00Z", "opus")
	}

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	require.Len(t, r.BySession, len(ids))
	for _, row := range r.BySession {
		assert.Empty(t, row.Title)
		assert.Equal(t, "safe-project", row.Project)
	}
}

// TestGetActivityReport_OpenSessionWithInRangeMessageIncluded confirms a
// still-open session (no ended_at) that started before the range but has a
// message inside it is not dropped. The effective-end fallback uses the
// session's latest message timestamp, not started_at, so the overlap
// predicate sees the in-range activity. Without the fix, ended_at falls back
// to the pre-range started_at and the session vanishes from the report.
func TestGetActivityReport_OpenSessionWithInRangeMessageIncluded(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// Started the day before and never closed (no ended_at), active in-range.
	coretest.InsertSession(t, d.DB, "open", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-15T23:00:00Z")
	})
	coretest.SeedMessage(t, d.DB, "open", 1, "user", "2026-06-16T10:00:00Z", "")
	coretest.SeedMessage(t, d.DB, "open", 2, "assistant", "2026-06-16T10:02:00Z", "opus")

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2026-06-16", "UTC"))
	require.NoError(t, err)
	ids := reportSessionIDs(r.BySession)
	assert.Contains(t, ids, "open",
		"open session active in-range must not be dropped by the started_at fallback")
	assert.Equal(t, 1, r.Totals.Sessions)
}

// TestGetActivityReport_AutomationFilterAndSessionSplit confirms the
// AnalyticsFilter automation class selects the right sessions and that the
// Totals carry the automated/interactive session-count split. "all" keeps
// both classes; ExcludeAutomated keeps only interactive sessions;
// ExcludeInteractive (the mirror predicate) keeps only automated ones.
func TestGetActivityReport_AutomationFilterAndSessionSplit(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	// Two automated (roborev-style) sessions and one interactive, all timed
	// on 2026-06-16 so each is a candidate for that day's report. Automated
	// sessions are classified the way the sync path does it: a single-turn
	// session whose first message matches a known automated prompt prefix.
	for _, id := range []string{"auto1", "auto2"} {
		start := "2026-06-16T10:00:00Z"
		end := "2026-06-16T10:02:00Z"
		coretest.InsertSession(t, d.DB, id, "proj1", func(s *db.Session) {
			s.Agent = "claude"
			s.FirstMessage = coretest.Ptr("You are a code reviewer.")
			s.UserMessageCount = 1
			s.StartedAt = coretest.Ptr(start)
			s.EndedAt = coretest.Ptr(end)
		})
		coretest.SeedMessage(t, d.DB, id, 1, "user", start, "")
		coretest.SeedMessage(t, d.DB, id, 2, "assistant", end, "opus")
	}
	coretest.InsertSession(t, d.DB, "human", "proj2", func(s *db.Session) {
		s.Agent = "codex"
		s.StartedAt = coretest.Ptr("2026-06-16T12:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T12:02:00Z")
	})
	coretest.SeedMessage(t, d.DB, "human", 1, "user", "2026-06-16T12:00:00Z", "")
	coretest.SeedMessage(t, d.DB, "human", 2, "assistant", "2026-06-16T12:02:00Z", "gpt5")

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
			r, err := d.GetActivityReport(ctx, tc.filter,
				dayQuery(t, "2026-06-16", "UTC"))
			require.NoError(t, err)
			assert.Equal(t, len(tc.wantIDs), r.Totals.Sessions)
			assert.Equal(t, tc.wantAutomated, r.Totals.AutomatedSessions)
			assert.Equal(t, tc.wantInteractive, r.Totals.InteractiveSessions)
			ids := reportSessionIDs(r.BySession)
			require.Len(t, ids, len(tc.wantIDs))
			for _, id := range tc.wantIDs {
				assert.Contains(t, ids, id)
			}
		})
	}
}

// TestGetActivityReport_ManySessionsWithinSQLiteVarLimit reproduces the older
// SQLite 999-variable limit on the reader pool, then builds a report whose
// candidate set exceeds it. The usage fetch binds each id chunk twice (the
// message-where and usage-event-where subqueries) plus two time bounds, so a
// generic MaxSQLVars chunk would emit 2*MaxSQLVars+2 = 1002 variables and fail
// on such builds. The fetch must instead chunk small enough to stay within the
// limit while still aggregating usage across every chunk.
func TestGetActivityReport_ManySessionsWithinSQLiteVarLimit(t *testing.T) {
	t.Parallel()
	d := openChunkedAnalyticsFixtureDB(t)
	ctx := t.Context()

	coretest.ForceReaderVarLimit(t, d.DB, 999)

	// Guard: prove the lowered limit is live on the pool, so a setup that
	// failed to constrain it cannot mask the regression checked below.
	overLimitPh, overLimitArgs := db.InPlaceholders(make([]string, 1001))
	var probe int
	probeErr := d.Reader().QueryRowContext(
		ctx, "SELECT 1 WHERE '' IN "+overLimitPh, overLimitArgs...).Scan(&probe)
	require.Error(t, probeErr, "reader variable limit was not constrained")

	r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
		dayQuery(t, "2024-06-01", "UTC"))
	require.NoError(t, err)
	assert.Len(t, reportSessionIDs(r.BySession),
		chunkedAnalyticsFixtureSessionCount,
		"every candidate session survives id chunking")
	assert.Positive(t, r.Totals.OutputTokens,
		"usage aggregated across all id chunks")
}

func TestActivityReportLauncherFiltersAndLinkChanges(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, tc := range []struct{ id, project string }{{"visible", "project-a"}, {"hidden", "project-b"}} {
		coretest.InsertSession(t, d.DB, tc.id, tc.project, func(s *db.Session) {
			s.StartedAt = coretest.Ptr("2026-06-15T10:00:00Z")
			s.EndedAt = coretest.Ptr("2026-06-15T10:02:00Z")
		})
	}
	coretest.InsertSession(t, d.DB, "run", "project-a", func(s *db.Session) {
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:04:00Z")
	})
	coretest.SeedMessage(t, d.DB, "run", 1, "user", "2026-06-16T10:00:00Z", "")
	coretest.SeedMessage(t, d.DB, "run", 2, "assistant", "2026-06-16T10:04:00Z", "")
	_, err := d.SetSessionExternalParent(t.Context(), "run", "visible")
	require.NoError(t, err)
	q := dayQuery(t, "2026-06-16", "UTC")
	filter := db.AnalyticsFilter{Timezone: "UTC", Project: "project-a"}
	before, err := d.GetActivityReport(t.Context(), filter, q)
	require.NoError(t, err)
	assert.Equal(t, 1, before.InteractivePeak.Agents)
	assert.Equal(t, 2, before.Peak.Agents)
	_, err = d.SetSessionExternalParent(t.Context(), "run", "hidden")
	require.NoError(t, err)
	after, err := d.GetActivityReport(t.Context(), filter, q)
	require.NoError(t, err)
	assert.Zero(t, after.InteractivePeak.Agents)
}

func TestActivityReportFilteredRunsKeepMatchingLauncherActive(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		filter                   db.AnalyticsFilter
		childAgent, childProject string
		automated                bool
	}{
		{name: "agent", filter: db.AnalyticsFilter{Agent: "claude"}, childAgent: "codex", childProject: "project-a"},
		{name: "project", filter: db.AnalyticsFilter{Project: "project-a"}, childAgent: "claude", childProject: "project-b"},
		{name: "automation", filter: db.AnalyticsFilter{ExcludeAutomated: true}, childAgent: "claude", childProject: "project-a", automated: true},
		{name: "human scope", filter: db.AnalyticsFilter{AutomatedScope: "human"}, childAgent: "claude", childProject: "project-a", automated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			coretest.InsertSession(t, d.DB, "parent", "project-a", func(s *db.Session) {
				s.Agent = "claude"
				s.StartedAt = coretest.Ptr("2026-06-15T10:00:00Z")
				s.EndedAt = coretest.Ptr("2026-06-15T10:02:00Z")
			})
			coretest.InsertSession(t, d.DB, "child", tc.childProject, func(s *db.Session) {
				s.Agent = tc.childAgent
				s.IsAutomated = tc.automated
				s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
				s.EndedAt = coretest.Ptr("2026-06-16T10:04:00Z")
			})
			coretest.SeedMessage(t, d.DB, "child", 1, "user", "2026-06-16T10:00:00Z", "")
			coretest.SeedMessage(t, d.DB, "child", 2, "assistant", "2026-06-16T10:04:00Z", "")
			tc.filter.Timezone = "UTC"
			q := dayQuery(t, "2026-06-16", "UTC")
			before, err := d.GetActivityReport(t.Context(), tc.filter, q)
			require.NoError(t, err)
			assert.Zero(t, before.Peak.Agents)
			_, err = d.SetSessionExternalParent(t.Context(), "child", "parent")
			require.NoError(t, err)
			report, err := d.GetActivityReport(t.Context(), tc.filter, q)
			require.NoError(t, err)
			assert.Equal(t, 1, report.InteractivePeak.Agents)
			assert.Equal(t, 1, report.Peak.Agents)
		})
	}
}

func TestActivityReportEvidenceIncludesLaunchedRuns(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, id := range []string{"root", "child"} {
		coretest.InsertSession(t, d.DB, id, "project-a", func(s *db.Session) {
			s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
			s.EndedAt = coretest.Ptr("2026-06-16T10:04:00Z")
		})
	}
	_, err := d.SetSessionExternalParent(t.Context(), "child", "root")
	require.NoError(t, err)
	q := dayQuery(t, "2026-06-16", "UTC")
	backend := activityReportBackend{Analytics: d, filter: db.AnalyticsFilter{Timezone: "UTC"}}
	sessions, err := backend.ActivityReportEvidence(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	assert.Equal(t, "child", sessions[0].SessionID)
}

func TestGetActivityReport_SubagentFallsBackToParentTitle(t *testing.T) {
	ctx := t.Context()
	tests := []struct {
		name      string
		seed      func(t *testing.T, d *Analytics)
		wantTitle string
	}{
		{
			name: "unnamed subagent inherits parent session_name in same day",
			seed: func(t *testing.T, d *Analytics) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "parent", "parent-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.SessionName = coretest.Ptr("auth-refactor")
					s.StartedAt = coretest.Ptr("2026-06-16T09:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-16T10:00:00Z")
				})
				coretest.InsertSession(t, d.DB, "child", "child-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.RelationshipType = "subagent"
					s.ParentSessionID = coretest.Ptr("parent")
					s.FirstMessage = coretest.Ptr("private child prompt")
					s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-16T10:05:00Z")
				})
			},
			wantTitle: "auth-refactor",
		},
		{
			name: "unnamed subagent inherits parent display_name when parent is outside day range",
			seed: func(t *testing.T, d *Analytics) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "parent", "parent-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.SessionName = coretest.Ptr("old-name")
					s.StartedAt = coretest.Ptr("2026-06-14T09:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-14T10:00:00Z")
				})
				require.NoError(t, d.RenameSession(ctx, "parent", coretest.Ptr("Renamed parent")))
				coretest.InsertSession(t, d.DB, "child", "child-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.RelationshipType = "subagent"
					s.ParentSessionID = coretest.Ptr("parent")
					s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-16T10:05:00Z")
				})
			},
			wantTitle: "Renamed parent",
		},
		{
			name: "subagent keeps its own session_name over parent title",
			seed: func(t *testing.T, d *Analytics) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "parent", "parent-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.SessionName = coretest.Ptr("auth-refactor")
					s.StartedAt = coretest.Ptr("2026-06-14T09:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-14T10:00:00Z")
				})
				coretest.InsertSession(t, d.DB, "child", "child-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.RelationshipType = "subagent"
					s.ParentSessionID = coretest.Ptr("parent")
					s.SessionName = coretest.Ptr("Audit auth handler: token checks")
					s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-16T10:05:00Z")
				})
			},
			wantTitle: "Audit auth handler: token checks",
		},
		{
			name: "nested unnamed subagent walks to named grandparent",
			seed: func(t *testing.T, d *Analytics) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "root", "root-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.SessionName = coretest.Ptr("Root plan")
					s.StartedAt = coretest.Ptr("2026-06-14T09:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-14T10:00:00Z")
				})
				coretest.InsertSession(t, d.DB, "mid", "mid-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.RelationshipType = "subagent"
					s.ParentSessionID = coretest.Ptr("root")
					s.StartedAt = coretest.Ptr("2026-06-15T09:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-15T10:00:00Z")
				})
				coretest.InsertSession(t, d.DB, "child", "child-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.RelationshipType = "subagent"
					s.ParentSessionID = coretest.Ptr("mid")
					s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-16T10:05:00Z")
				})
			},
			wantTitle: "Root plan",
		},
		{
			name: "unnamed parent never leaks first_message or parent project to child",
			seed: func(t *testing.T, d *Analytics) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "parent", "parent-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.FirstMessage = coretest.Ptr("secret parent prompt")
					s.StartedAt = coretest.Ptr("2026-06-14T09:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-14T10:00:00Z")
				})
				coretest.InsertSession(t, d.DB, "child", "child-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.RelationshipType = "subagent"
					s.ParentSessionID = coretest.Ptr("parent")
					s.FirstMessage = coretest.Ptr("secret child prompt")
					s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-16T10:05:00Z")
				})
			},
			wantTitle: "child-proj",
		},
		{
			name: "soft-deleted parent title is ignored",
			seed: func(t *testing.T, d *Analytics) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "parent", "parent-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.SessionName = coretest.Ptr("Deleted parent")
					s.StartedAt = coretest.Ptr("2026-06-14T09:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-14T10:00:00Z")
				})
				require.NoError(t, d.SoftDeleteSession(ctx, "parent"))
				coretest.InsertSession(t, d.DB, "child", "child-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.RelationshipType = "subagent"
					s.ParentSessionID = coretest.Ptr("parent")
					s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-16T10:05:00Z")
				})
			},
			wantTitle: "child-proj",
		},
		{
			name: "soft-deleted intermediate subagent is skipped to inherit named grandparent",
			seed: func(t *testing.T, d *Analytics) {
				t.Helper()
				coretest.InsertSession(t, d.DB, "root", "root-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.SessionName = coretest.Ptr("Root plan")
					s.StartedAt = coretest.Ptr("2026-06-14T09:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-14T10:00:00Z")
				})
				coretest.InsertSession(t, d.DB, "mid", "mid-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.RelationshipType = "subagent"
					s.ParentSessionID = coretest.Ptr("root")
					s.SessionName = coretest.Ptr("Deleted middle title")
					s.StartedAt = coretest.Ptr("2026-06-15T09:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-15T10:00:00Z")
				})
				require.NoError(t, d.SoftDeleteSession(ctx, "mid"))
				coretest.InsertSession(t, d.DB, "child", "child-proj", func(s *db.Session) {
					s.Agent = "claude"
					s.RelationshipType = "subagent"
					s.ParentSessionID = coretest.Ptr("mid")
					s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
					s.EndedAt = coretest.Ptr("2026-06-16T10:05:00Z")
				})
			},
			wantTitle: "Root plan",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			tc.seed(t, d)
			coretest.SeedMessage(t, d.DB, "child", 1, "user", "2026-06-16T10:00:00Z", "")
			coretest.SeedMessage(t, d.DB, "child", 2, "assistant", "2026-06-16T10:05:00Z", "opus")

			r, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"},
				dayQuery(t, "2026-06-16", "UTC"))
			require.NoError(t, err)
			var childRow *activity.SessionRow
			for i := range r.BySession {
				if r.BySession[i].SessionID == "child" {
					childRow = &r.BySession[i]
					break
				}
			}
			require.NotNil(t, childRow)
			assert.Equal(t, tc.wantTitle, childRow.Title)
		})
	}
}
