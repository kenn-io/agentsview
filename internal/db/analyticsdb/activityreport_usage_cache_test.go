package analyticsdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json/jsontext"
	"math"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

type busyUsageConnector struct{}

func (busyUsageConnector) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }

func (busyUsageConnector) Connect(ctx context.Context) (driver.Conn, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestConversationFactsBusyExtraReader(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.KeptActivitySession(t, d.DB, "root", "project", "2026-06-14")
	window, err := d.prepareActivityUsageWindow(t.Context(), "2026-06-14T00:00:00Z", "2026-06-15T00:00:00Z")
	require.NoError(t, err)
	cache, release, err := d.UsageCache.AcquireGeneration(t.Context(), window.databaseID)
	require.NoError(t, err)
	defer release()
	first, err := cache.DB.Conn(t.Context())
	require.NoError(t, err)
	defer first.Close()
	ids := make([]string, 2*usagedb.UsageFillShardMinSessions)
	ids[0] = "root"

	synctest.Test(t, func(t *testing.T) {
		// The pool reports space, but the extra reader never becomes available.
		pool := sql.OpenDB(busyUsageConnector{})
		defer pool.Close()
		pool.SetMaxOpenConns(1)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		facts, err := d.loadConversationFacts(ctx, pool, first, window, ids)
		require.NoError(t, err)
		require.Len(t, facts, 1)
		assert.Equal(t, "root", facts[0].row.SessionID)
	})
}

// rawUsageActivityBackend builds reports from raw archive usage rows, the
// path that predates reading Activity usage from the usage cache.
type rawUsageActivityBackend struct{ activityReportBackend }

func TestActivityReportCachedUsageSignedCosts(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, id := range []string{"a", "b"} {
		coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) {
			s.Agent = "copilot"
			s.StartedAt = new("2026-06-16T09:00:00Z")
			s.EndedAt = new("2026-06-16T11:00:00Z")
		})
	}
	negative := money.Money{Microdollars: -1}
	maximum := money.Money{Microdollars: math.MaxInt64}
	one := money.Money{Microdollars: 1}
	require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), "a", []db.UsageEvent{
		{Source: "request", Model: "model", Cost: &negative, OccurredAt: "2026-06-16T09:00:00Z", DedupKey: "a1"},
		{Source: "request", Model: "model", Cost: &maximum, OccurredAt: "2026-06-16T10:01:00Z", DedupKey: "a2"},
		{Source: "request", Model: "model", Cost: &one, OccurredAt: "2026-06-16T10:02:00Z", DedupKey: "a3"},
	}))
	require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), "b", []db.UsageEvent{
		{Source: "request", Model: "model", Cost: &negative, OccurredAt: "2026-06-16T10:00:00Z", DedupKey: "b1"},
	}))
	q := coretest.DayQuery(t, "2026-06-16", "UTC")
	q.Partial = true
	q.EffectiveEnd = time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)
	f := db.AnalyticsFilter{Timezone: "UTC", IncludeSubagents: true, IncludeForks: true}
	start, end := ActivityReportRangeBoundsUTC(q)
	sessions, ids, err := d.activityReportSessions(t.Context(), f, start, end)
	require.NoError(t, err)
	raw := rawUsageActivityBackend{activityReportBackend{
		Analytics: d, lowerBound: usagedb.PaddedUTCBound(q.RangeStart.UTC().Format(time.RFC3339), -14),
		upperBound: usagedb.PaddedUTCBound(q.RangeEnd.UTC().Format(time.RFC3339), 14), counted: &activityReportCounted{},
	}}
	want, _, err := activity.BuildReportArtifacts(t.Context(), raw, sessions, ids, q, nil, "raw activity report")
	require.NoError(t, err)
	assert.Equal(t, money.Money{Microdollars: math.MaxInt64 - 1}, want.Report.Totals.Cost)
	got, err := d.GetActivityReport(t.Context(), f, q)
	require.NoError(t, err)
	assert.Equal(t, activity.ReportWithSessions(want), got)
}

func TestSumActivityUsageRowsPreservesSessionTotals(t *testing.T) {
	t.Parallel()
	q := coretest.DayQuery(t, "2026-06-16", "UTC")
	reported := money.Money{Microdollars: 100}
	rows := []activity.UsageRow{
		{SessionID: "ordinary", Model: "model", Timestamp: "2026-06-16T10:00:00Z", InputTokens: 10, OutputTokens: 3, Cost: money.Money{Microdollars: 2}},
		{SessionID: "reported", Model: "model", Timestamp: "2026-06-16T10:00:00Z", InputTokens: 5},
		{SessionID: "ordinary", Model: "model", Timestamp: "2026-06-16T10:01:00Z", InputTokens: 20, OutputTokens: 7, Cost: money.Money{Microdollars: 4}},
		{SessionID: "reported", Model: "model", Timestamp: "2026-06-16T10:01:00Z", InputTokens: 6, SessionCost: &reported},
		{SessionID: "ordinary", Model: "model", Timestamp: "2026-06-16T11:00:00Z", InputTokens: 2},
	}
	got, err := sumActivityUsageRows(rows, q)
	require.NoError(t, err)
	assert.Equal(t, []activity.UsageRow{
		{SessionID: "ordinary", Model: "model", Timestamp: "2026-06-16T10:00:00Z", InputTokens: 30, OutputTokens: 10, Cost: money.Money{Microdollars: 6}},
		{SessionID: "reported", Model: "model", Timestamp: "2026-06-16T10:00:00Z", InputTokens: 5},
		{SessionID: "reported", Model: "model", Timestamp: "2026-06-16T10:01:00Z", InputTokens: 6, SessionCost: &reported},
		{SessionID: "ordinary", Model: "model", Timestamp: "2026-06-16T11:00:00Z", InputTokens: 2},
	}, got)

	negative := money.Money{Microdollars: -1}
	rows = []activity.UsageRow{
		{SessionID: "ordinary", Model: "model", Timestamp: "2026-06-16T10:00:00Z", InputTokens: 1},
		{SessionID: "ordinary", Model: "model", Timestamp: "2026-06-16T10:01:00Z", InputTokens: 2},
		{SessionID: "reported", Model: "model", Timestamp: "2026-06-16T10:02:00Z", SessionCost: &negative},
	}
	got, err = sumActivityUsageRows(rows, q)
	require.NoError(t, err)
	assert.Equal(t, rows, got)
}

func (b rawUsageActivityBackend) ActivityReportUsage(
	ctx context.Context, ids []string, q activity.Query,
) ([]activity.UsageRow, *export.PricingBlock, error) {
	rows, pricing, _, err := b.activityReportUsage(
		ctx, ids, b.lowerBound, b.upperBound, q, false)
	return rows, pricing, err
}

func seedActivityUsageParity(t *testing.T, d *Analytics) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: "claude-x", InputPerMTok: money.MustParseDollars("3"),
		OutputPerMTok: money.MustParseDollars("15"),
	}, {
		ModelPattern: "copilot-model", InputPerMTok: money.MustParseDollars("10"),
	}}))
	session := func(id, project, agent, started string) {
		coretest.InsertSession(t, d.DB, id, project, func(s *db.Session) {
			s.Agent = agent
			s.StartedAt = coretest.Ptr(started)
			s.EndedAt = coretest.Ptr("2026-06-16T12:00:00Z")
		})
	}
	usage := func(input, output int) jsontext.Value {
		return jsontext.Value(`{"input_tokens":` + strconv.Itoa(input) +
			`,"output_tokens":` + strconv.Itoa(output) + `}`)
	}
	message := func(id string, ordinal int, ts, model string, tokens jsontext.Value) db.Message {
		return db.Message{
			SessionID: id, Ordinal: ordinal, Role: "assistant", Content: "x",
			Timestamp: ts, Model: model, TokenUsage: tokens,
		}
	}
	claude := func(m db.Message, messageID, requestID string) db.Message {
		m.ClaudeMessageID, m.ClaudeRequestID = messageID, requestID
		return m
	}
	session("a", "proj-a", "claude", "2026-06-16T09:00:00Z")
	session("b", "proj-b", "claude", "2026-06-16T10:01:00Z")
	session("c", "proj-b", "claude", "2026-06-15T22:00:00Z")
	session("far", "proj-c", "claude", "2026-06-16T10:30:00Z")
	session("gone", "proj-a", "claude", "2026-06-16T10:00:00Z")
	session("copilot:s", "proj-a", "copilot", "2026-06-16T10:00:00Z")
	// Active in the range, but its session start precedes the padded bounds.
	session("early", "proj-a", "claude", "2026-06-15T05:00:00Z")
	sourceShared := message("a", 2, "", "claude-x", usage(11, 7))
	sourceShared.SourceUUID = "shared-source"
	sourceCopy := message("b", 1, "2026-06-16T10:03:00Z", "claude-x", usage(12, 8))
	sourceCopy.SourceUUID = "shared-source"
	coretest.InsertMessages(t, d.DB,
		// Snapshots of one request, completed later in another session.
		claude(message("a", 0, "2026-06-16T10:00:00Z", "claude-x", usage(100, 5)), "m1", "r1"),
		claude(message("a", 1, "2026-06-16T10:00:01.5Z", "claude-x", usage(100, 50)), "m1", "r1"),
		claude(message("b", 0, "2026-06-16T10:02:00Z", "claude-x", usage(100, 60)), "m1", "r1"),
		claude(message("gone", 0, "2026-06-16T10:04:00Z", "claude-x", usage(100, 99)), "m1", "r1"),
		// A blank timestamp uses the session start; the copy shares its source.
		sourceShared, sourceCopy,
		message("early", 0, "", "claude-x", usage(1, 21)),
		// An offset timestamp, web searches, 1-hour cache writes, reasoning.
		message("a", 3, "2026-06-16T15:30:00+05:30", "claude-x", jsontext.Value(
			`{"input_tokens":5,"output_tokens":9,"reasoning_tokens":4,`+
				`"cache_creation_input_tokens":20,"cache_creation":{"ephemeral_1h_input_tokens":8},`+
				`"server_tool_use":{"web_search_requests":2}}`)),
		message("a", 4, "2026-06-16T10:05:00Z", "claude-x", usage(1, 3_000_000)),
		message("a", 5, "2026-06-16T10:06:00Z", "<synthetic>", usage(1, 1)),
		// A peer outside the padded bounds.
		claude(message("a", 6, "2026-06-16T10:10:00Z", "claude-x", usage(1, 4)), "m2", "r2"),
		claude(message("b", 2, "2026-06-14T00:00:00Z", "claude-x", usage(1, 40)), "m2", "r2"),
		// A peer before the range but inside the padding.
		claude(message("a", 7, "2026-06-16T10:20:00Z", "claude-x", usage(1, 6)), "m3", "r3"),
		claude(message("c", 0, "2026-06-15T23:00:00Z", "claude-x", usage(1, 30)), "m3", "r3"),
		// A peer whose candidate copy lies outside the bounds.
		claude(message("a", 8, "2026-06-14T00:00:00Z", "claude-x", usage(1, 2)), "m4", "r4"),
		claude(message("far", 0, "2026-06-16T10:30:00Z", "claude-x", usage(1, 70)), "m4", "r4"),
	)
	require.NoError(t, d.SoftDeleteSession(ctx, "gone"))
	reported := money.MustParseDollars("0.03")
	direct := money.MustParseDollars("0.002")
	ordinal := 0
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "copilot:s", []db.UsageEvent{
		{
			Source: "shutdown", Model: "copilot-model", InputTokens: 1_000_000,
			OccurredAt: "2026-06-16T10:05:00Z", DedupKey: "first",
		},
		{
			Source: "shutdown", Model: "copilot-model", InputTokens: 2_000_000,
			Cost: &reported, CostStatus: "exact", CostSource: usagedb.CopilotReportedCostSource,
			OccurredAt: "2026-06-16T10:10:00Z", DedupKey: "final",
		},
		{Source: "session", Model: "copilot-model", InputTokens: -5, OutputTokens: 3_500_000},
		{
			Source: "request", Model: "claude-x", OutputTokens: 9, Cost: &direct,
			CostStatus: "exact", CostSource: "provider", MessageOrdinal: &ordinal,
			OccurredAt: "2026-06-16T10:07:00Z",
		},
	}))
}

// TestActivityReportCachedUsageMatchesRawUsage holds Activity reports read
// from the usage cache to the raw archive path: same pricing, sessions read
// for invalidation, and whole report, across filters and time zones.
func TestActivityReportCachedUsageMatchesRawUsage(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	seedActivityUsageParity(t, d)
	query := func(preset, date, tz string, now time.Time) activity.Query {
		q, err := activity.ResolveQuery(
			activity.QueryInput{Preset: preset, Date: date, Timezone: tz}, now)
		require.NoError(t, err)
		return q
	}
	later := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	queries := map[string]activity.Query{
		"utc day":        query("day", "2026-06-16", "UTC", later),
		"new york day":   query("day", "2026-06-16", "America/New_York", later),
		"kolkata day":    query("day", "2026-06-16", "Asia/Kolkata", later),
		"utc week":       query("week", "2026-06-16", "UTC", later),
		"new york month": query("month", "2026-06-16", "America/New_York", later),
		"partial day":    query("day", "2026-06-16", "UTC", time.Date(2026, 6, 16, 10, 4, 0, 0, time.UTC)),
	}
	filters := map[string]db.AnalyticsFilter{
		"all":       {},
		"project a": {Project: "proj-a"},
		"project b": {Project: "proj-b"},
	}
	compare := func(t *testing.T, filter db.AnalyticsFilter, q activity.Query) []string {
		t.Helper()
		filter.Timezone = q.Loc.String()
		filter.IncludeSubagents, filter.IncludeForks = true, true
		rangeStart, rangeEnd := ActivityReportRangeBoundsUTC(q)
		lower := usagedb.PaddedUTCBound(q.RangeStart.UTC().Format(time.RFC3339), -14)
		upper := usagedb.PaddedUTCBound(q.RangeEnd.UTC().Format(time.RFC3339), 14)
		sessions, ids, err := d.activityReportSessions(ctx, filter, rangeStart, rangeEnd)
		require.NoError(t, err)

		wantRows, wantPricing, wantRead, err := d.activityReportUsage(ctx, ids, lower, upper, q, true)
		require.NoError(t, err)
		window, err := d.prepareActivityUsageWindow(ctx, lower, upper)
		require.NoError(t, err)
		wantRead = append(wantRead, ids...)
		slices.Sort(wantRead)
		wantRead = slices.Compact(wantRead)
		gotRows, gotPricing, read, _, err := d.activityReportCachedUsage(
			ctx, window, ids, lower, upper, q, true, false)
		require.NoError(t, err)
		assert.Equal(t, wantRows, gotRows)
		assert.Equal(t, wantPricing, gotPricing)
		for _, id := range ids {
			assert.NotContains(t, read, id)
		}
		uniqueRead := slices.Clone(read)
		slices.Sort(uniqueRead)
		assert.Len(t, slices.Compact(uniqueRead), len(read))
		gotRead := append(slices.Clone(ids), read...)
		slices.Sort(gotRead)
		assert.Equal(t, wantRead, slices.Compact(gotRead))

		raw := rawUsageActivityBackend{activityReportBackend{
			Analytics: d, lowerBound: lower, upperBound: upper,
			counted: &activityReportCounted{},
		}}
		artifacts, _, err := activity.BuildReportArtifacts(
			ctx, raw, sessions, ids, q, nil, "raw activity report")
		require.NoError(t, err)
		got, err := d.GetActivityReport(ctx, filter, q)
		require.NoError(t, err)
		assert.Equal(t, activity.ReportWithSessions(artifacts), got)
		return gotRead
	}
	for queryName, q := range queries {
		for filterName, filter := range filters {
			t.Run(queryName+"/"+filterName, func(t *testing.T) {
				compare(t, filter, q)
			})
		}
	}

	// The fixture must exercise peers: a project-a day reads the snapshot
	// completed in project b's session, and the in-padding peer before the
	// range, but neither the deleted copy nor the out-of-bounds pairs.
	read := compare(t, db.AnalyticsFilter{Project: "proj-a"}, queries["utc day"])
	assert.Equal(t, []string{"a", "b", "c", "copilot:s", "early"}, read)

	// A session written after the cache filled is refilled before reading.
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "a", Ordinal: 9, Role: "assistant", Content: "x",
		Timestamp: "2026-06-16T10:40:00Z", Model: "claude-x",
		TokenUsage:      jsontext.Value(`{"input_tokens":1,"output_tokens":13}`),
		ClaudeMessageID: "m5", ClaudeRequestID: "r5",
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "b", Ordinal: 3, Role: "assistant", Content: "x",
		Timestamp: "2026-06-16T10:41:00Z", Model: "claude-x",
		TokenUsage:      jsontext.Value(`{"input_tokens":1,"output_tokens":17}`),
		ClaudeMessageID: "m5", ClaudeRequestID: "r5",
	})
	coretest.InsertSession(t, d.DB, "new", "proj-b", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T12:00:00Z")
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "new", Role: "assistant", Timestamp: "2026-06-16T10:42:00Z",
		Model: "claude-x", TokenUsage: jsontext.Value(`{"input_tokens":2,"output_tokens":19}`),
	})
	compare(t, db.AnalyticsFilter{}, queries["utc day"])
	report, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Project: "proj-a", Timezone: "UTC"}, queries["utc day"])
	require.NoError(t, err)
	output := make(map[string]int, len(report.BySession))
	for _, row := range report.BySession {
		output[row.SessionID] = row.OutputTokens
	}
	// a: completed snapshots 60 and 17 from b, the session-start row 7, the
	// offset row 9, the clamped row 2,000,000, and the two unpaired rows 4
	// and 6. copilot:s: the floored session total and the request row.
	assert.Equal(t, map[string]int{
		"a": 2_000_103, "copilot:s": 3_500_009, "early": 0,
	}, output)
}

// TestActivityReportWithoutCandidatesLeavesUsageCacheEmpty holds a report
// whose filter selects no sessions to the raw path's early return: it fills
// no usage facts, while a report with candidates does.
func TestActivityReportWithoutCandidatesLeavesUsageCacheEmpty(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedActivityUsageParity(t, d)
	q, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "day", Date: "2026-06-16", Timezone: "UTC",
	}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	databaseID, err := d.GetDatabaseID(ctx)
	require.NoError(t, err)
	cache, release, err := d.UsageCache.AcquireGeneration(ctx, databaseID)
	require.NoError(t, err)
	defer release()
	cachedSessions := func() int {
		var n int
		require.NoError(t, cache.DB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM usage_cached_sessions`).Scan(&n))
		return n
	}
	require.Zero(t, cachedSessions())

	report, err := d.GetActivityReport(ctx,
		db.AnalyticsFilter{Project: "no-such-project", Timezone: "UTC"}, q)
	require.NoError(t, err)
	assert.Empty(t, report.BySession)
	assert.Zero(t, cachedSessions())

	_, err = d.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, q)
	require.NoError(t, err)
	assert.NotZero(t, cachedSessions())
}

func fillSessionUsage(t *testing.T, d *Analytics, ids []string) {
	t.Helper()
	ctx := t.Context()
	snapshot, _, _, err := d.CaptureCachedUsageSessions(ctx, ids)
	require.NoError(t, err)
	cache, release, err := d.UsageCache.AcquireGeneration(ctx, snapshot.DatabaseID)
	require.NoError(t, err)
	defer release()
	_, err = cache.FillUsageWindow(ctx, &snapshot, usagedb.UsageFillShardMinSessions)
	require.NoError(t, err)
}

type pausedCacheOpen struct {
	context.Context
	once    sync.Once
	started chan struct{}
	resume  <-chan struct{}
}

func (c *pausedCacheOpen) Done() <-chan struct{} {
	c.once.Do(func() {
		close(c.started)
		<-c.resume
	})
	return c.Context.Done()
}

func TestGetSessionUsageRowsOrdersAndDeduplicatesUsage(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedActivityUsageParity(t, d)
	// Request b before a to break ties between equivalent timestamps.
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "a", Ordinal: 9, Role: "assistant", Model: "claude-x", Timestamp: "2026-06-16T10:15:00Z", TokenUsage: jsontext.Value(`{"output_tokens":13}`)},
		db.Message{SessionID: "b", Ordinal: 3, Role: "assistant", Model: "claude-x", Timestamp: "2026-06-16T05:15:00-05:00", TokenUsage: jsontext.Value(`{"output_tokens":17}`)},
		db.Message{SessionID: "b", Ordinal: 4, Role: "assistant", Model: "unknown", Timestamp: "invalid", TokenUsage: jsontext.Value(`{"output_tokens":11,"recorded_cost_microdollars":123}`)},
	)
	ids := []string{"b", "a", "early", "copilot:s", "gone"}
	message := func(id string, ordinal int64, ts string, input, output int, cost int64) activity.UsageRow {
		return activity.UsageRow{
			SessionID: id, SourceSessionID: id, Agent: "claude", Model: "claude-x",
			UsageSource: "message", MessageOrdinal: ordinal, Timestamp: ts,
			InputTokens: input, OutputTokens: output, Cost: money.Money{Microdollars: cost},
			CostSource: export.CostSourceComputed, Priced: true, Contributes: true,
		}
	}
	first := message("b", 2, "2026-06-14T00:00:00Z", 1, 40, 603)
	first.ClaudeMessageID, first.ClaudeRequestID = "m2", "r2"
	second := message("a", 8, "2026-06-14T00:00:00Z", 1, 2, 33)
	second.ClaudeMessageID, second.ClaudeRequestID = "m4", "r4"
	shared := message("a", 2, "2026-06-16T09:00:00Z", 11, 7, 138)
	shared.SourceUUID = "shared-source"
	search := message("a", 3, "2026-06-16T15:30:00+05:30", 5, 9, 20_150)
	search.CacheCreationTokens, search.WebSearchRequests = 20, 2
	completed := message("a", 0, "2026-06-16T10:02:00Z", 100, 60, 1200)
	completed.SourceSessionID, completed.ClaudeMessageID, completed.ClaudeRequestID = "b", "m1", "r1"
	unpaired := message("a", 7, "2026-06-16T10:20:00Z", 1, 6, 93)
	unpaired.ClaudeMessageID, unpaired.ClaudeRequestID = "m3", "r3"
	recorded := message("b", 4, "invalid", 0, 11, 123)
	recorded.Model, recorded.CostSource, recorded.RecordedCost = "unknown", export.CostSourceReported, &recorded.Cost

	want := &activity.SessionUsageRows{
		Rows: []activity.UsageRow{
			first, second, message("early", 0, "2026-06-15T05:00:00Z", 1, 21, 318), shared, search,
			{
				SessionID: "copilot:s", SourceSessionID: "copilot:s", Agent: "copilot", Model: "copilot-model",
				Timestamp: "2026-06-16T10:00:00Z", MessageOrdinal: -1, UsageSource: "session", UsageDedupKey: "copilot:s:session:id:3",
				OutputTokens: 3_500_000, CostSource: export.CostSourceComputed, Priced: true, Contributes: true,
			},
			completed, message("a", 4, "2026-06-16T10:05:00Z", 1, 2_000_000, 30_000_003),
			{
				SessionID: "copilot:s", SourceSessionID: "copilot:s", Agent: "copilot", Model: "copilot-model",
				Timestamp: "2026-06-16T10:05:00Z", MessageOrdinal: -1, UsageSource: "shutdown", UsageDedupKey: "copilot:s:shutdown:first",
				InputTokens: 1_000_000, Cost: money.Money{Microdollars: 10_000_000}, CostSource: export.CostSourceComputed, Priced: true, Contributes: true,
			},
			{
				SessionID: "copilot:s", SourceSessionID: "copilot:s", Agent: "copilot", Model: "claude-x",
				Timestamp: "2026-06-16T10:07:00Z", UsageSource: "request", UsageDedupKey: "copilot:s:request:id:4",
				OutputTokens: 9, Cost: money.Money{Microdollars: 2000}, CostSource: export.CostSourceReported, Priced: true, Contributes: true,
			},
			{
				SessionID: "copilot:s", SourceSessionID: "copilot:s", Agent: "copilot", Model: "copilot-model",
				Timestamp: "2026-06-16T10:10:00Z", MessageOrdinal: -1, UsageSource: "shutdown", UsageDedupKey: "copilot:s:shutdown:final",
				InputTokens: 2_000_000, Cost: money.Money{Microdollars: 20_000_000}, SessionCost: &money.Money{Microdollars: 30_000},
				CostSource: export.CostSourceComputed, Priced: true, Contributes: true,
			},
			message("b", 3, "2026-06-16T05:15:00-05:00", 0, 17, 255),
			message("a", 9, "2026-06-16T10:15:00Z", 0, 13, 195),
			unpaired, recorded,
		},
		RawOutputTokensBySession:      map[string]int{"a": 2_000_096, "b": 136, "copilot:s": 3_500_009, "early": 21},
		DeduplicatedOutputTokens:      map[string]int{"a": 59, "b": 68},
		CountedOutputTokensBySession:  map[string]int{"a": 2_000_091, "b": 136, "copilot:s": 3_500_009, "early": 21},
		DiscardedContributingSessions: map[string]struct{}{"a": {}, "b": {}},
		CanonicalTokenCoverageBySession: map[string]activity.SessionTokenCoverage{
			"a":         {OutputTokens: 2_000_137, PeakContextTokens: 100},
			"b":         {OutputTokens: 135, PeakContextTokens: 100},
			"copilot:s": {OutputTokens: 3_500_009, PeakContextTokens: 2_000_000},
			"early":     {OutputTokens: 21, PeakContextTokens: 1},
		},
	}
	check := func(ctx context.Context) {
		t.Helper()
		got, err := d.GetSessionUsageRows(ctx, ids)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	check(ctx)
	databaseID, err := d.GetDatabaseID(ctx)
	require.NoError(t, err)
	assert.NoFileExists(t, usagedb.UsageCacheGenerationPath(d.Path(), usagedb.UsageCacheFormatVersion, databaseID))
	checkWhileBlocked := func(resource string) {
		t.Helper()
		readCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		type result struct {
			rows *activity.SessionUsageRows
			err  error
		}
		read := make(chan result, 1)
		go func() {
			rows, err := d.GetSessionUsageRows(readCtx, ids)
			read <- result{rows, err}
		}()
		select {
		case got := <-read:
			require.NoError(t, got.err)
			assert.Equal(t, want, got.rows)
		case <-time.After(30 * time.Second):
			// Let the caller release the blocked resource before joining the reader.
			t.Cleanup(func() { <-read })
			require.Fail(t, "conversation cost waited for "+resource)
		}
	}
	// Pause the first report inside cache initialization while it owns the manager lock.
	func() {
		resume := make(chan struct{})
		open := &pausedCacheOpen{Context: ctx, started: make(chan struct{}), resume: resume}
		done := make(chan error, 1)
		go func() {
			_, err := d.UsageCache.Generation(open, databaseID)
			done <- err
		}()
		defer func() {
			close(resume)
			require.NoError(t, <-done)
		}()
		select {
		case <-open.started:
			checkWhileBlocked("cache initialization")
		case <-time.After(30 * time.Second):
			require.Fail(t, "cache initialization did not start")
		}
	}()
	// Split a shared snapshot across the cache and archive. Peers outside
	// the requested set must never contribute.
	fillSessionUsage(t, d, []string{"a", "far", "c"})
	check(ctx)
	fillSessionUsage(t, d, []string{"b", "early", "copilot:s"})

	// A warm rollup must not even read the JSON it used to parse per message.
	d.RawReader().SetMaxOpenConns(1)
	conn, err := d.RawReader().Conn(ctx)
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(interface {
			RegisterAuthorizer(func(int, string, string, string) int)
		}).RegisterAuthorizer(func(op int, table, column, _ string) int {
			if op == sqlite3.SQLITE_READ && table == "messages" && column == "token_usage" {
				return sqlite3.SQLITE_DENY
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	check(ctx)
	// Discard the connection with the read restriction before reading the archive again.
	d.RawReader().SetMaxIdleConns(0)
	d.RawReader().SetMaxIdleConns(1)

	// A large report can hold every cache reader for longer than a request.
	func() {
		cache, release, err := d.UsageCache.AcquireGeneration(ctx, databaseID)
		require.NoError(t, err)
		defer release()
		for range db.UsageCacheReaderConns {
			conn, err := cache.DB.Conn(ctx)
			require.NoError(t, err)
			defer conn.Close()
		}

		checkWhileBlocked("a cache reader")
	}()

	require.NoError(t, d.UsageCache.Close())
	check(ctx)
}

func TestGetSessionUsageRowsRefreshesAppendedMessages(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "root", "project")
	ids := []string{"root"}
	read := func(total int, outputs ...int) {
		t.Helper()
		got, err := d.GetSessionUsageRows(ctx, ids)
		require.NoError(t, err)
		require.Len(t, got.Rows, len(outputs))
		for i, output := range outputs {
			assert.Equal(t, output, got.Rows[i].OutputTokens)
		}
		assert.Equal(t, total, got.CountedOutputTokensBySession["root"])
	}
	message := db.Message{SessionID: "root", Role: "assistant", Model: "model", Timestamp: "2026-06-16T10:15:00Z", TokenUsage: jsontext.Value(`{"output_tokens":7}`)}
	coretest.InsertMessages(t, d.DB, message)
	fillSessionUsage(t, d, ids)
	read(7, 7)
	message.Ordinal++
	coretest.InsertMessages(t, d.DB, message)
	read(14, 7, 7)
}

func seedPlainCostSession(t *testing.T, d *Analytics, id, model string) {
	t.Helper()
	coretest.InsertSession(t, d.DB, id, "plain", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		if id != "root" {
			s.ParentSessionID = coretest.Ptr("root")
			s.RelationshipType = "subagent"
		}
	})
	for ordinal := range 2 {
		coretest.InsertMessages(t, d.DB, db.Message{
			SessionID: id, Ordinal: ordinal, Role: "assistant", Model: model, Timestamp: "2026-06-16T10:00:00Z",
			SourceUUID: id + strconv.Itoa(ordinal), TokenUsage: jsontext.Value(`{"output_tokens":7}`),
		})
	}
}

func TestGetSessionUsageCostRowsSkipsRequests(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{ModelPattern: "plain", OutputPerMTok: money.MustParseDollars("3")}}))
	ids := []string{"root", "child", "other"}
	for _, id := range ids {
		seedPlainCostSession(t, d, id, "plain")
	}
	_, err := d.GetDailyUsage(ctx, usagedb.UsageFilter{})
	require.NoError(t, err)
	databaseID, err := d.GetDatabaseID(ctx)
	require.NoError(t, err)
	cache, release, err := d.UsageCache.AcquireGeneration(ctx, databaseID)
	require.NoError(t, err)
	defer release()
	// Returning saved totals isn't enough if we still scan the requests first.
	watch := func(pool *sql.DB, target, column string) *atomic.Bool {
		t.Helper()
		pool.SetMaxOpenConns(1)
		conn, err := pool.Conn(ctx)
		require.NoError(t, err)
		attempted := new(atomic.Bool)
		require.NoError(t, conn.Raw(func(raw any) error {
			raw.(interface {
				RegisterAuthorizer(func(int, string, string, string) int)
			}).RegisterAuthorizer(func(op int, table, col, _ string) int {
				if op == sqlite3.SQLITE_READ && table == target && (column == "" || col == column) {
					attempted.Store(true)
				}
				return sqlite3.SQLITE_OK
			})
			return nil
		}))
		require.NoError(t, conn.Close())
		return attempted
	}
	readCache := watch(cache.DB, "usage_facts", "")
	readArchive := watch(d.RawReader(), "messages", "token_usage")
	got, err := d.GetSessionUsageCostRows(ctx, ids)
	require.NoError(t, err)
	require.Len(t, got.Rows, len(ids))
	assert.False(t, readCache.Load())
	assert.False(t, readArchive.Load())
}

func TestGetSessionUsageCostRowsMatchesRequests(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedActivityUsageParity(t, d)
	ids := []string{"root", "child", "a", "b", "early", "copilot:s", "unknown"}
	// Keep zero-dollar contributions and unpriced requests distinct, even
	// when another session already makes the whole conversation unpriced.
	type contribution struct {
		session string
		source  export.CostSource
		priced  bool
	}
	sum := func(rows []activity.UsageRow) map[contribution]int64 {
		out := make(map[contribution]int64)
		for i, c := range activity.AllocateUsageCosts(rows) {
			if c.Contributes {
				out[contribution{rows[i].SourceSessionID, c.CostSource, c.Priced}] += c.Cost.Microdollars
			}
		}
		return out
	}
	check := func(summed ...string) {
		t.Helper()
		want, err := d.GetSessionUsageRows(ctx, ids)
		require.NoError(t, err)
		got, err := d.GetSessionUsageCostRows(ctx, ids)
		require.NoError(t, err)
		if len(summed) == 0 {
			assert.Equal(t, want.Rows, got.Rows)
			return
		}
		assert.Equal(t, sum(want.Rows), sum(got.Rows))
		for _, id := range summed {
			assert.True(t, slices.ContainsFunc(got.Rows, func(row activity.UsageRow) bool {
				return row.SessionID == id && row.OutputTokens == 0 && row.Cost.Microdollars == 210
			}), id)
		}
	}
	warm := func() {
		t.Helper()
		_, err := d.GetDailyUsageUncached(ctx, usagedb.UsageFilter{})
		require.NoError(t, err)
	}
	seedPlainCostSession(t, d, "root", "claude-x")
	seedPlainCostSession(t, d, "unknown", "unpriced")
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "root", Ordinal: 2, Role: "assistant", Model: "recorded", Timestamp: "2026-06-16T10:01:00Z", TokenUsage: jsontext.Value(`{"output_tokens":4,"recorded_cost_microdollars":123}`)})
	check()
	fillSessionUsage(t, d, ids)
	check()
	warm()
	seedPlainCostSession(t, d, "child", "claude-x")
	check()
	warm()
	check("root", "child")
	message := db.Message{SessionID: "root", Ordinal: 3, Role: "assistant", Model: "claude-x", Timestamp: "2026-06-16T11:00:00Z", TokenUsage: jsontext.Value(`{"output_tokens":9}`)}
	coretest.InsertMessages(t, d.DB, message)
	check()
	message.Ordinal++
	message.SourceUUID = "child0"
	coretest.InsertMessages(t, d.DB, message)
	check()
	// Exclude the shared request so only repricing can invalidate the child total.
	ids = []string{"child"}
	check("child")
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{ModelPattern: "claude-x", OutputPerMTok: money.MustParseDollars("9")}}))
	check()
}

func TestGetSessionUsageRowsOneFreeReader(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{ModelPattern: "plain", OutputPerMTok: money.MustParseDollars("3")}}))
	seedPlainCostSession(t, d, "root", "plain")
	_, err := d.GetDailyUsage(ctx, usagedb.UsageFilter{})
	require.NoError(t, err)
	databaseID, err := d.GetDatabaseID(ctx)
	require.NoError(t, err)
	cache, release, err := d.UsageCache.AcquireGeneration(ctx, databaseID)
	require.NoError(t, err)
	defer release()
	for range db.BulkReadSlots {
		release, err := d.AcquireBulkRead(ctx)
		require.NoError(t, err)
		defer release()
	}
	for range db.UsageCacheReaderConns - 1 {
		conn, err := cache.DB.Conn(ctx)
		require.NoError(t, err)
		defer conn.Close()
	}
	before := cache.DB.Stats().WaitCount
	got, err := d.GetSessionUsageRows(ctx, []string{"root"})
	require.NoError(t, err)
	require.Len(t, got.Rows, 2)
	assert.Equal(t, before, cache.DB.Stats().WaitCount)
}
