package activity

import (
	"encoding/json/v2"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

func mustLoad(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	require.NoError(t, err)
	return loc
}

// fixedNow is a far-future instant so test ranges are never "partial".
func fixedNow(t *testing.T) time.Time {
	t.Helper()
	n, err := time.Parse(time.RFC3339, "2030-01-01T00:00:00Z")
	require.NoError(t, err)
	return n
}

// baseParams resolves a one-day "day" Query for date/tz against a far-future
// now (so the day is complete) and copies it into aggregator Params.
func baseParams(t *testing.T, date, tz string) Params {
	t.Helper()
	q, err := ResolveQuery(QueryInput{Preset: "day", Date: date, Timezone: tz}, fixedNow(t))
	require.NoError(t, err)
	return paramsFromQuery(q)
}

func mustAggregate(
	t *testing.T, p Params, sessions []SessionMeta, activity []ActivityEvent,
	usage []UsageRow,
) Report {
	t.Helper()
	report, err := Aggregate(p, sessions, activity, usage)
	require.NoError(t, err)
	return report
}

// paramsFromQuery copies a resolved Query into the aggregator Params it feeds.
func paramsFromQuery(q Query) Params {
	return Params{
		RangeStart:    q.RangeStart,
		RangeEnd:      q.RangeEnd,
		Loc:           q.Loc,
		EffectiveEnd:  q.EffectiveEnd,
		Partial:       q.Partial,
		GapCapSeconds: q.GapCapSeconds,
		Bucket:        q.Bucket,
	}
}

func TestReportOmitsUnsetPricingMetadata(t *testing.T) {
	b, err := json.Marshal(Report{})
	require.NoError(t, err)

	assert.NotContains(t, string(b), `"pricing"`)
}

func TestReportEmitsEmptyProjectsMap(t *testing.T) {
	b, err := json.Marshal(Report{
		SchemaVersion: export.ActivityReportSchemaVersion,
		Projects:      map[string]export.ProjectMapEntry{},
	})
	require.NoError(t, err)

	assert.Contains(t, string(b), `"projects":{}`)
}

func TestAllocateUsageCostsDistributesSessionTotalByEstimatedCost(t *testing.T) {
	total := money.MustParseDollars("0.03")
	usage := []UsageRow{
		{SessionID: "s1", Model: "model-a", Cost: money.MustParseDollars("0.01"), Priced: true, Contributes: true},
		{SessionID: "s1", Model: "model-b", Cost: money.MustParseDollars("0.02"), SessionCost: &total, Priced: true, Contributes: true},
	}

	allocated := AllocateUsageCosts(usage)

	require.Len(t, allocated, 2)
	assert.Equal(t, money.MustParseDollars("0.01"), allocated[0].Cost)
	assert.Equal(t, money.MustParseDollars("0.02"), allocated[1].Cost)
	assert.Equal(t, export.CostSourceReported, allocated[0].CostSource)
	assert.Equal(t, export.CostSourceReported, allocated[1].CostSource)
	assert.Equal(t, total, money.MustAdd(allocated[0].Cost, allocated[1].Cost))
}

func TestAggregate_ReturnsCostOverflow(t *testing.T) {
	p := baseParams(t, "2026-06-16", "UTC")
	usage := []UsageRow{
		{
			SessionID: "s1", Timestamp: "2026-06-16T10:00:00Z",
			Cost: money.Money{Microdollars: 1 << 62}, Contributes: true,
		},
		{
			SessionID: "s1", Timestamp: "2026-06-16T10:01:00Z",
			Cost: money.Money{Microdollars: 1 << 62}, Contributes: true,
		},
	}

	_, err := Aggregate(p, nil, nil, usage)

	require.ErrorIs(t, err, money.ErrOverflow)
}

func TestAggregate_DayWindowUTC(t *testing.T) {
	r := mustAggregate(t, baseParams(t, "2026-06-16", "UTC"), nil, nil, nil)
	assert.Equal(t, "2026-06-16T00:00:00Z", r.RangeStart)
	assert.Equal(t, "2026-06-17T00:00:00Z", r.RangeEnd)
	assert.Equal(t, "minute", r.BucketUnit)
	assert.Equal(t, 300, r.BucketSeconds)
	assert.Equal(t, 288, r.BucketCount)
	assert.False(t, r.Partial)
	assert.Equal(t, 288, r.ElapsedBucketCount)
	assert.Len(t, r.Buckets, 288)
	assert.Equal(t, "2026-06-16T00:00:00Z", r.Buckets[0].Start)
	assert.Equal(t, "2026-06-16T00:05:00Z", r.Buckets[0].End)
}

func TestAggregate_HourlyBucketRange(t *testing.T) {
	q, err := ResolveQuery(QueryInput{
		Preset: "custom", Timezone: "UTC",
		From: "2026-06-16T00:00:00Z", To: "2026-06-19T00:00:00Z", // 3 days -> hourly
	}, fixedNow(t))
	require.NoError(t, err)
	p := paramsFromQuery(q)
	act := []ActivityEvent{
		{SessionID: "a", Ordinal: 1, Timestamp: "2026-06-16T10:00:00Z", Role: "user"},
		{SessionID: "a", Ordinal: 2, Timestamp: "2026-06-16T10:30:00Z", Role: "assistant", Model: "m1"},
	}
	r := mustAggregate(t, p, nil, act, nil)
	assert.Equal(t, "hour", r.BucketUnit)
	assert.Equal(t, 72, r.BucketCount, "3 days of hourly buckets")
	assert.Equal(t, "2026-06-16T10:00:00Z", r.Buckets[10].Start)
	assert.Equal(t, "2026-06-16T11:00:00Z", r.Buckets[10].End)
	// The 30-min gap caps to 5 min; that activity lands in the 10:00 bucket.
	assert.InDelta(t, 5.0, r.Buckets[10].AgentMinutes, 1e-9)
}

func TestAggregate_DailyCalendarBucketRange(t *testing.T) {
	q, err := ResolveQuery(QueryInput{Preset: "month", Date: "2026-06-10", Timezone: "UTC"}, fixedNow(t))
	require.NoError(t, err)
	p := paramsFromQuery(q)
	r := mustAggregate(t, p, nil, nil, nil)
	assert.Equal(t, "day", r.BucketUnit)
	assert.Equal(t, 86400, r.BucketSeconds, "nominal day seconds")
	assert.Equal(t, 30, r.BucketCount, "June has 30 calendar-day buckets")
	assert.Equal(t, "2026-06-01T00:00:00Z", r.Buckets[0].Start)
	assert.Equal(t, "2026-06-02T00:00:00Z", r.Buckets[0].End)
}

func TestAggregate_ArbitraryRangeIntervalClip(t *testing.T) {
	// Range starts mid-day at 10:30, not midnight.
	q, err := ResolveQuery(QueryInput{
		Preset: "custom", Timezone: "UTC",
		From: "2026-06-16T10:30:00Z", To: "2026-06-16T12:00:00Z",
	}, fixedNow(t))
	require.NoError(t, err)
	p := paramsFromQuery(q)
	// Anchor at 10:28 (before range_start), successor at 10:40: interval
	// [10:28,10:33) clips to [10:30,10:33) = 3 min inside the range.
	act := []ActivityEvent{
		{SessionID: "a", Ordinal: 1, Timestamp: "2026-06-16T10:28:00Z", Role: "user"},
		{SessionID: "a", Ordinal: 2, Timestamp: "2026-06-16T10:40:00Z", Role: "assistant", Model: "m1"},
	}
	r := mustAggregate(t, p, nil, act, nil)
	assert.InDelta(t, 3.0, r.Totals.AgentMinutes, 1e-9)
}

func TestAggregate_FutureRangeNoActivity(t *testing.T) {
	now, err := time.Parse(time.RFC3339, "2026-06-16T00:00:00Z")
	require.NoError(t, err)
	q, err := ResolveQuery(QueryInput{Preset: "day", Date: "2026-06-20", Timezone: "UTC"}, now)
	require.NoError(t, err)
	p := paramsFromQuery(q)
	r := mustAggregate(t, p, nil, nil, nil)
	assert.True(t, r.Partial)
	assert.Equal(t, 0, r.ElapsedBucketCount, "fully future range elapses no buckets")
	assert.Equal(t, 288, r.BucketCount, "but the full day's buckets are still listed")
	assert.InDelta(t, 0.0, r.Totals.AgentMinutes, 1e-9)
}

func TestAggregate_DSTSpringForward23Hours(t *testing.T) {
	// America/New_York springs forward 2026-03-08 (23-hour local day).
	r := mustAggregate(t, baseParams(t, "2026-03-08", "America/New_York"), nil, nil, nil)
	assert.Equal(t, 276, r.BucketCount) // 23h * 12
}

func TestAggregate_DSTFallBack25Hours(t *testing.T) {
	// America/New_York falls back 2026-11-01 (25-hour local day).
	r := mustAggregate(t, baseParams(t, "2026-11-01", "America/New_York"), nil, nil, nil)
	assert.Equal(t, 300, r.BucketCount) // 25h * 12
}

func TestAggregate_SweepLineNonOverlapVsOverlap(t *testing.T) {
	p := baseParams(t, "2026-06-16", "UTC")
	// Two sessions each with two messages 1 min apart, in the SAME 5-min
	// bucket but never overlapping in time.
	act := []ActivityEvent{
		{SessionID: "a", Ordinal: 1, Timestamp: "2026-06-16T10:00:00Z", Role: "user"},
		{SessionID: "a", Ordinal: 2, Timestamp: "2026-06-16T10:01:00Z", Role: "assistant", Model: "m1"},
		{SessionID: "b", Ordinal: 1, Timestamp: "2026-06-16T10:03:00Z", Role: "user"},
		{SessionID: "b", Ordinal: 2, Timestamp: "2026-06-16T10:03:30Z", Role: "assistant", Model: "m1"},
	}
	r := mustAggregate(t, p, nil, act, nil)
	assert.Equal(t, 1, r.Peak.Agents, "non-overlapping must peak at 1")

	// Now make them overlap: b starts inside a's interval.
	act[2].Timestamp = "2026-06-16T10:00:30Z"
	act[3].Timestamp = "2026-06-16T10:01:30Z"
	r = mustAggregate(t, p, nil, act, nil)
	assert.Equal(t, 2, r.Peak.Agents, "overlapping must peak at 2")
}

func TestAggregate_AdjacentIntervalsOneSessionNotConcurrent(t *testing.T) {
	p := baseParams(t, "2026-06-16", "UTC")
	// A SINGLE session with three adjacent messages yields two abutting
	// half-open intervals [10:00,10:02) and [10:02,10:05). They share the
	// boundary 10:02 but must NOT be counted as overlapping there.
	act := []ActivityEvent{
		{SessionID: "a", Ordinal: 1, Timestamp: "2026-06-16T10:00:00Z", Role: "user"},
		{SessionID: "a", Ordinal: 2, Timestamp: "2026-06-16T10:02:00Z", Role: "assistant", Model: "m1"},
		{SessionID: "a", Ordinal: 3, Timestamp: "2026-06-16T10:05:00Z", Role: "assistant", Model: "m1"},
	}
	r := mustAggregate(t, p, nil, act, nil)
	assert.Equal(t, 1, r.Peak.Agents, "abutting intervals from one session never overlap")
	for i, b := range r.Buckets {
		assert.LessOrEqualf(t, b.MaxAgents, 1, "bucket %d max_agents", i)
	}
}

func TestAggregate_PartialDayClipsUsage(t *testing.T) {
	loc := mustLoad(t, "UTC")
	start, err := time.Parse(time.RFC3339, "2026-06-16T00:00:00Z")
	require.NoError(t, err)
	end := start.AddDate(0, 0, 1)
	effEnd, err := time.Parse(time.RFC3339, "2026-06-16T12:00:00Z")
	require.NoError(t, err)
	p := Params{
		RangeStart: start, RangeEnd: end, Loc: loc,
		EffectiveEnd: effEnd, Partial: true,
		GapCapSeconds: 300, Bucket: BucketSpec{BucketMinute, 300},
	}
	usage := []UsageRow{
		{
			SessionID: "s1", Model: "m1", Timestamp: "2026-06-16T10:00:00Z",
			OutputTokens: 100, Cost: money.MustParseDollars("1.0"), ClaudeMessageID: "a", ClaudeRequestID: "x",
		},
		{
			SessionID: "s1", Model: "m1", Timestamp: "2026-06-16T14:00:00Z",
			OutputTokens: 200, Cost: money.MustParseDollars("2.0"), ClaudeMessageID: "b", ClaudeRequestID: "y",
		},
	}
	sessions := []SessionMeta{{SessionID: "s1", Project: "p", Agent: "claude"}}
	r := mustAggregate(t, p, sessions, nil, usage)
	assert.True(t, r.Partial, "mid-day report must be partial")
	assert.Equal(t, 100, r.Totals.OutputTokens, "row at/after effEnd excluded from totals")
	assert.Equal(t, money.MustParseDollars("1.0"), r.Totals.Cost)
	require.Len(t, r.BySession, 1)
	assert.Equal(t, 100, r.BySession[0].OutputTokens, "session row clipped to as_of")
	assert.Equal(t, money.MustParseDollars("1.0"), r.BySession[0].Cost)
}

func TestAggregate_OverlapUnionVsSumAndPeakAt(t *testing.T) {
	p := baseParams(t, "2026-06-16", "UTC")
	// Two OVERLAPPING sessions on a full past day:
	//   a = [10:00, 10:03)  (3 min)
	//   b = [10:01, 10:05)  (4 min)
	// Active minutes are the UNION (10:00-10:05 = 5), agent-minutes are the
	// SUM (3+4 = 7). Asserting both proves union != sum here, so a regression
	// that dropped the `live > 0` guard in sweepLine (making active accumulate
	// the SUM) would be caught.
	act := []ActivityEvent{
		{SessionID: "a", Ordinal: 1, Timestamp: "2026-06-16T10:00:00Z", Role: "user"},
		{SessionID: "a", Ordinal: 2, Timestamp: "2026-06-16T10:03:00Z", Role: "assistant", Model: "m1"},
		{SessionID: "b", Ordinal: 1, Timestamp: "2026-06-16T10:01:00Z", Role: "user"},
		{SessionID: "b", Ordinal: 2, Timestamp: "2026-06-16T10:05:00Z", Role: "assistant", Model: "m1"},
	}
	r := mustAggregate(t, p, nil, act, nil)
	assert.InDelta(t, 5.0, r.Totals.ActiveMinutes, 1e-9,
		"active minutes are the union 10:00-10:05, not the sum")
	assert.InDelta(t, 7.0, r.Totals.AgentMinutes, 1e-9,
		"agent minutes are the sum 3+4, proving union != sum")
	assert.Equal(t, 2, r.Peak.Agents, "both sessions live in [10:01,10:03)")
	require.NotNil(t, r.Peak.At, "peak instant must be reported")
	assert.Equal(t, "2026-06-16T10:01:00Z", *r.Peak.At,
		"peak first occurs when b opens at 10:01")
	// Full-day denominator: 1440 minutes minus the 5 active union minutes.
	assert.InDelta(t, 1435.0, r.Totals.IdleMinutes, 1e-9,
		"idle is the full-day 1440 minus active 5")
}

func TestAggregate_PartialDayClipsActivityAndBuckets(t *testing.T) {
	loc := mustLoad(t, "UTC")
	// "Today" with effEnd mid-day at 12:00 makes the report partial.
	start, err := time.Parse(time.RFC3339, "2026-06-16T00:00:00Z")
	require.NoError(t, err)
	end := start.AddDate(0, 0, 1)
	effEnd, err := time.Parse(time.RFC3339, "2026-06-16T12:00:00Z")
	require.NoError(t, err)
	p := Params{
		RangeStart: start, RangeEnd: end, Loc: loc,
		EffectiveEnd: effEnd, Partial: true,
		GapCapSeconds: 300, Bucket: BucketSpec{BucketMinute, 300},
	}
	// One session whose activity interval STRADDLES effEnd: messages at 11:58
	// and 12:10. The 12-minute gap caps to 5 min, so the natural interval is
	// [11:58, 12:03) -- it crosses 12:00. The clip to effEnd is the binding
	// constraint here (the cap alone would leave 5 min past 11:58), so only
	// 11:58->12:00 = 2 minutes are counted, proving the straddle is clipped.
	act := []ActivityEvent{
		{SessionID: "s1", Ordinal: 1, Timestamp: "2026-06-16T11:58:00Z", Role: "user"},
		{SessionID: "s1", Ordinal: 2, Timestamp: "2026-06-16T12:10:00Z", Role: "assistant", Model: "m1"},
	}
	sessions := []SessionMeta{{SessionID: "s1", Project: "p", Agent: "claude"}}
	r := mustAggregate(t, p, sessions, act, nil)

	assert.True(t, r.Partial, "mid-day report must be partial")
	// All windows are emitted regardless of how much of the range has elapsed.
	assert.Equal(t, 288, r.BucketCount, "full local day has 288 five-minute buckets")
	assert.Len(t, r.Buckets, r.BucketCount,
		"buckets slice lists every window, not just the elapsed ones")
	assert.Less(t, r.ElapsedBucketCount, r.BucketCount,
		"a partial day elapses fewer buckets than the full day")
	assert.Equal(t, 144, r.ElapsedBucketCount, "12h elapsed yields 144 buckets")
	// Straddling interval clipped to effEnd: 11:58->12:00 = 2 minutes.
	assert.InDelta(t, 2.0, r.Totals.AgentMinutes, 1e-9,
		"interval clipped to effEnd, not the full capped span")
	assert.InDelta(t, 2.0, r.Totals.ActiveMinutes, 1e-9,
		"single clipped interval contributes 2 active minutes")
	require.Len(t, r.BySession, 1)
	require.NotNil(t, r.BySession[0].AgentMinutes)
	assert.InDelta(t, 2.0, *r.BySession[0].AgentMinutes, 1e-9,
		"per-session minutes also clipped to effEnd")
	// Idle is measured against the ELAPSED denominator (720 min), not the
	// full-day 1440: 720 - 2 = 718.
	assert.InDelta(t, 718.0, r.Totals.IdleMinutes, 1e-9,
		"partial idle uses the elapsed denominator, not full day")
}

func TestAggregate_GapCapAndActiveMinutes(t *testing.T) {
	p := baseParams(t, "2026-06-16", "UTC")
	// One session: 3 messages. Gap 1 -> 2 is 2 min, gap 2 -> 3 is 40 min
	// (capped to 5). Active = 2 + 5 = 7 minutes.
	act := []ActivityEvent{
		{SessionID: "a", Ordinal: 1, Timestamp: "2026-06-16T10:00:00Z", Role: "user"},
		{SessionID: "a", Ordinal: 2, Timestamp: "2026-06-16T10:02:00Z", Role: "assistant", Model: "m1"},
		{SessionID: "a", Ordinal: 3, Timestamp: "2026-06-16T10:42:00Z", Role: "assistant", Model: "m1"},
	}
	r := mustAggregate(t, p, nil, act, nil)
	assert.InDelta(t, 7.0, r.Totals.AgentMinutes, 1e-9)
	assert.InDelta(t, 7.0, r.Totals.ActiveMinutes, 1e-9)
}

func TestAggregate_NonMonotonicGapIgnored(t *testing.T) {
	p := baseParams(t, "2026-06-16", "UTC")
	act := []ActivityEvent{
		{SessionID: "a", Ordinal: 1, Timestamp: "2026-06-16T10:05:00Z", Role: "user"},
		{SessionID: "a", Ordinal: 2, Timestamp: "2026-06-16T10:04:00Z", Role: "assistant", Model: "m1"},
	}
	r := mustAggregate(t, p, nil, act, nil)
	assert.InDelta(t, 0.0, r.Totals.AgentMinutes, 1e-9)
}

func TestAggregate_MidnightClipWithFarSuccessor(t *testing.T) {
	p := baseParams(t, "2026-06-16", "UTC")
	// Anchor at 23:59 on the day, successor at 00:20 next day (gap capped to
	// 5 min). Interval [23:59, 00:04) clipped to the day end 00:00 leaves
	// [23:59, 00:00) = 1 minute in-range.
	act := []ActivityEvent{
		{SessionID: "a", Ordinal: 1, Timestamp: "2026-06-16T23:59:00Z", Role: "user"},
		{SessionID: "a", Ordinal: 2, Timestamp: "2026-06-17T00:20:00Z", Role: "assistant", Model: "m1"},
	}
	r := mustAggregate(t, p, nil, act, nil)
	assert.InDelta(t, 1.0, r.Totals.AgentMinutes, 1e-9)
}

func TestAggregate_BucketPeakSplitAtTotalPeakInstant(t *testing.T) {
	p := baseParams(t, "2026-06-16", "UTC")
	// All activity falls in the single 5-min bucket [10:00,10:05). Two AUTOMATED
	// sessions are both live [10:00,10:01); two INTERACTIVE sessions are both
	// live [10:02,10:04). Each class independently peaks at 2, but at DIFFERENT
	// instants, so naively stacking the two independent peaks (2+2=4) would
	// overstate the true peak of 2. The split is taken at the instant the total
	// peak first occurs (10:00), where only the two automated sessions are live:
	// AutomatedAtPeak=2, InteractiveAtPeak=0, summing to MaxAgents=2.
	act := []ActivityEvent{
		{SessionID: "a1", Ordinal: 1, Timestamp: "2026-06-16T10:00:00Z", Role: "user"},
		{SessionID: "a1", Ordinal: 2, Timestamp: "2026-06-16T10:01:00Z", Role: "assistant", Model: "m1"},
		{SessionID: "a2", Ordinal: 1, Timestamp: "2026-06-16T10:00:00Z", Role: "user"},
		{SessionID: "a2", Ordinal: 2, Timestamp: "2026-06-16T10:01:00Z", Role: "assistant", Model: "m1"},
		{SessionID: "i1", Ordinal: 1, Timestamp: "2026-06-16T10:02:00Z", Role: "user"},
		{SessionID: "i1", Ordinal: 2, Timestamp: "2026-06-16T10:04:00Z", Role: "assistant", Model: "m1"},
		{SessionID: "i2", Ordinal: 1, Timestamp: "2026-06-16T10:02:00Z", Role: "user"},
		{SessionID: "i2", Ordinal: 2, Timestamp: "2026-06-16T10:04:00Z", Role: "assistant", Model: "m1"},
	}
	sessions := []SessionMeta{
		{SessionID: "a1", Project: "P", Agent: "claude", IsAutomated: true},
		{SessionID: "a2", Project: "P", Agent: "claude", IsAutomated: true},
		{SessionID: "i1", Project: "P", Agent: "claude", IsAutomated: false},
		{SessionID: "i2", Project: "P", Agent: "claude", IsAutomated: false},
	}
	r := mustAggregate(t, p, sessions, act, nil)

	b := r.Buckets[120] // [10:00,10:05)
	assert.Equal(t, 2, b.MaxAgents, "true peak is 2, never the 2+2 independent stack")
	assert.Equal(t, 2, b.AutomatedAtPeak, "both automated sessions live at the peak instant")
	assert.Equal(t, 0, b.InteractiveAtPeak, "no interactive session live at the peak instant")

	// Invariant across every bucket: the split sums to the true peak.
	for i, bk := range r.Buckets {
		assert.Equalf(t, bk.MaxAgents, bk.AutomatedAtPeak+bk.InteractiveAtPeak,
			"bucket %d: automated+interactive at-peak must equal max_agents", i)
	}
}

func TestAggregate_BreakdownCostAndAutomatedSegments(t *testing.T) {
	loc := mustLoad(t, "UTC")
	start := mustStart(t, "2026-06-16T00:00:00Z")
	end := start.AddDate(0, 0, 1)
	p := Params{
		RangeStart: start, RangeEnd: end, Loc: loc,
		EffectiveEnd: end, Partial: false,
		GapCapSeconds: 300, Bucket: BucketSpec{BucketMinute, 300},
	}
	// ta: timed automated (2 min, cost 1). ti: timed interactive (3 min, cost 2).
	// ua: untimed automated subagent (no activity, cost 4). All project "P", model "m1".
	act := []ActivityEvent{
		{SessionID: "ta", Ordinal: 1, Timestamp: "2026-06-16T10:00:00Z", Role: "user"},
		{SessionID: "ta", Ordinal: 2, Timestamp: "2026-06-16T10:02:00Z", Role: "assistant", Model: "m1"},
		{SessionID: "ti", Ordinal: 1, Timestamp: "2026-06-16T10:00:00Z", Role: "user"},
		{SessionID: "ti", Ordinal: 2, Timestamp: "2026-06-16T10:03:00Z", Role: "assistant", Model: "m1"},
	}
	usage := []UsageRow{
		{SessionID: "ta", Model: "m1", Timestamp: "2026-06-16T10:00:00Z", OutputTokens: 10, Cost: money.MustParseDollars("1.0"), ClaudeMessageID: "ta", ClaudeRequestID: "r"},
		{SessionID: "ti", Model: "m1", Timestamp: "2026-06-16T10:00:00Z", OutputTokens: 20, Cost: money.MustParseDollars("2.0"), ClaudeMessageID: "ti", ClaudeRequestID: "r"},
		{SessionID: "ua", Model: "m1", Timestamp: "2026-06-16T10:00:00Z", OutputTokens: 40, Cost: money.MustParseDollars("4.0"), ClaudeMessageID: "ua", ClaudeRequestID: "r"},
	}
	sessions := []SessionMeta{
		{SessionID: "ta", Project: "P", Agent: "claude", IsAutomated: true},
		{SessionID: "ti", Project: "P", Agent: "claude", IsAutomated: false},
		{SessionID: "ua", Project: "P", Agent: "claude", IsAutomated: true, IsSubagent: true},
	}
	r := mustAggregate(t, p, sessions, act, usage)
	assert.Equal(t, 3, r.Totals.Sessions)
	assert.Equal(t, 1, r.Totals.InteractiveSessions)
	assert.Equal(t, 1, r.Totals.AutomatedSessions)
	assert.Equal(t, 1, r.Totals.SubagentSessions, "even automated and untimed subagents count separately")

	require.Len(t, r.ByProject, 1)
	proj := r.ByProject[0]
	assert.Equal(t, "P", proj.Key)
	assert.InDelta(t, 5.0, proj.AgentMinutes, 1e-9, "2+3 timed minutes")
	assert.Equal(t, money.MustParseDollars("7"), proj.Cost, "1+2+4 includes the untimed session")
	assert.InDelta(t, 2.0, proj.AutomatedAgentMinutes, 1e-9)
	assert.InDelta(t, 3.0, proj.InteractiveAgentMinutes, 1e-9)
	assert.Equal(t, money.MustParseDollars("1"), proj.AutomatedCost, "automated subagent cost is separate")
	assert.Equal(t, money.MustParseDollars("2"), proj.InteractiveCost, "ti 2")
	assert.InDelta(t, proj.AgentMinutes,
		proj.AutomatedAgentMinutes+proj.InteractiveAgentMinutes+proj.SubagentAgentMinutes, 1e-9)
	assert.Equal(t, proj.Cost, money.MustAdd(money.MustAdd(proj.AutomatedCost, proj.InteractiveCost), proj.SubagentCost))
	assert.Equal(t, r.Totals.Cost, proj.Cost,
		"cost breakdown sums to total cost; untimed cost is not dropped")

	assert.InDelta(t, 5.0, r.Totals.AgentMinutes, 1e-9)
	assert.InDelta(t, 2.0, r.Totals.AutomatedAgentMinutes, 1e-9)
	assert.InDelta(t, 3.0, r.Totals.InteractiveAgentMinutes, 1e-9)
	assert.Equal(t, money.MustParseDollars("1.0"), r.Totals.AutomatedCost)
	assert.Equal(t, money.MustParseDollars("2.0"), r.Totals.InteractiveCost)
	assert.Equal(t, money.MustParseDollars("4.0"), r.Totals.SubagentCost)

	autoByID := map[string]bool{}
	for _, row := range r.BySession {
		autoByID[row.SessionID] = row.IsAutomated
	}
	assert.True(t, autoByID["ta"])
	assert.False(t, autoByID["ti"])
	assert.True(t, autoByID["ua"], "untimed automated session keeps its class")

	require.Len(t, r.ByModel, 1)
	assert.Equal(t, "m1", r.ByModel[0].Key)
	assert.InDelta(t, 5.0, r.ByModel[0].AgentMinutes, 1e-9)
	assert.Equal(t, money.MustParseDollars("7.0"), r.ByModel[0].Cost)
	assert.Equal(t, money.MustParseDollars("1.0"), r.ByModel[0].AutomatedCost)
	assert.Equal(t, money.MustParseDollars("2.0"), r.ByModel[0].InteractiveCost)
	assert.Equal(t, money.MustParseDollars("4.0"), r.ByModel[0].SubagentCost)
	assert.Equal(t, money.MustParseDollars("4.0"), proj.SubagentCost)
	assert.Equal(t, money.MustParseDollars("4.0"), r.ByAgent[0].SubagentCost)
}

// TestAggregate_UsageOnlySessionZeroCostKeepsPrimaryModel confirms a session
// whose only signal is zero-cost or unpriced usage still reports its known
// model as the primary. Model weight for usage-only sessions comes from cost,
// so a zero cost left primary_model blank while models listed the model,
// showing a known-model session with no model in the table.
func TestAggregate_UsageOnlySessionZeroCostKeepsPrimaryModel(t *testing.T) {
	loc := mustLoad(t, "UTC")
	start := mustStart(t, "2026-06-16T00:00:00Z")
	end := start.AddDate(0, 0, 1)
	p := Params{
		RangeStart: start, RangeEnd: end, Loc: loc,
		EffectiveEnd: end, Partial: false,
		GapCapSeconds: 300, Bucket: BucketSpec{BucketMinute, 300},
	}
	// One untimed session (no activity events) whose single usage row has a
	// known model but ZERO cost.
	usage := []UsageRow{
		{
			SessionID: "u", Model: "m1", Timestamp: "2026-06-16T10:00:00Z",
			OutputTokens: 0, Cost: money.MustParseDollars("0"), ClaudeMessageID: "u", ClaudeRequestID: "r",
		},
	}
	sessions := []SessionMeta{
		{SessionID: "u", Project: "P", Agent: "claude"},
	}
	r := mustAggregate(t, p, sessions, nil, usage)

	require.Len(t, r.BySession, 1)
	row := r.BySession[0]
	assert.Equal(t, "m1", row.PrimaryModel,
		"zero-cost usage must still report its known model as primary")
	assert.Equal(t, []string{"m1"}, row.Models)
}

// A usage-only session whose models cost the same reports the first model by
// name as its primary, so the report does not change between reads.
func TestAggregate_UsageOnlySessionTiedCostPrimaryModel(t *testing.T) {
	loc := mustLoad(t, "UTC")
	start := mustStart(t, "2026-06-16T00:00:00Z")
	end := start.AddDate(0, 0, 1)
	p := Params{
		RangeStart: start, RangeEnd: end, Loc: loc,
		EffectiveEnd: end, Partial: false,
		GapCapSeconds: 300, Bucket: BucketSpec{BucketMinute, 300},
	}
	var usage []UsageRow
	for i, model := range []string{"m-d", "m-b", "m-a", "m-c"} {
		usage = append(usage, UsageRow{
			SessionID: "u", Model: model, Timestamp: "2026-06-16T10:00:00Z",
			Cost: money.MustParseDollars("1"), ClaudeMessageID: model, ClaudeRequestID: strconv.Itoa(i),
		})
	}
	sessions := []SessionMeta{{SessionID: "u", Project: "P", Agent: "claude"}}
	for range 20 {
		r := mustAggregate(t, p, sessions, nil, usage)
		require.Len(t, r.BySession, 1)
		require.Equal(t, "m-a", r.BySession[0].PrimaryModel)
	}
}

// TestAggregate_BreakdownCostDeterministicAcrossSessionOrder pins that the
// per-key cost rollup does not depend on the order sessions arrive in. The
// activityReportSessions queries impose no ORDER BY, so SQLite, PostgreSQL, and
// ClickHouse can return the same sessions in different orders. addKey sums float64
// costs across sessions and float addition is not associative -- (0.1+0.2)+0.3
// rounds to a different last bit than (0.3+0.2)+0.1 -- so without a
// deterministic session order the three backends produced 1-ULP-different
// breakdown costs for identical data. Aggregate sorts sessions by ID, so any
// input order yields byte-identical breakdowns.
func TestAggregate_BreakdownCostDeterministicAcrossSessionOrder(t *testing.T) {
	loc := mustLoad(t, "UTC")
	start := mustStart(t, "2026-06-16T00:00:00Z")
	end := start.AddDate(0, 0, 1)
	p := Params{
		RangeStart: start, RangeEnd: end, Loc: loc,
		EffectiveEnd: end, Partial: false,
		GapCapSeconds: 300, Bucket: BucketSpec{BucketMinute, 300},
	}
	// Three usage-only sessions sharing one project, agent, and model so all
	// their costs roll into a single by-project/agent/model key. Costs
	// 0.1/0.2/0.3 are chosen because (0.1+0.2)+0.3 != (0.3+0.2)+0.1 in float64,
	// so reversing the session order shifts the rolled-up cost by one ULP unless
	// the order is normalized.
	usage := []UsageRow{
		{
			SessionID: "s1", Model: "m1", Timestamp: "2026-06-16T10:00:00Z",
			OutputTokens: 10, Cost: money.MustParseDollars("0.1"), ClaudeMessageID: "s1", ClaudeRequestID: "r",
		},
		{
			SessionID: "s2", Model: "m1", Timestamp: "2026-06-16T11:00:00Z",
			OutputTokens: 20, Cost: money.MustParseDollars("0.2"), ClaudeMessageID: "s2", ClaudeRequestID: "r",
		},
		{
			SessionID: "s3", Model: "m1", Timestamp: "2026-06-16T12:00:00Z",
			OutputTokens: 30, Cost: money.MustParseDollars("0.3"), ClaudeMessageID: "s3", ClaudeRequestID: "r",
		},
	}
	meta := func(id string) SessionMeta {
		return SessionMeta{SessionID: id, Project: "P", Agent: "claude"}
	}
	ascending := []SessionMeta{meta("s1"), meta("s2"), meta("s3")}
	descending := []SessionMeta{meta("s3"), meta("s2"), meta("s1")}

	rAsc := mustAggregate(t, p, ascending, nil, usage)
	rDesc := mustAggregate(t, p, descending, nil, usage)

	require.Len(t, rAsc.ByModel, 1)
	require.Len(t, rDesc.ByModel, 1)
	require.Len(t, rAsc.ByAgent, 1)
	require.Len(t, rAsc.ByProject, 1)
	// Exact float equality (not InDelta): byte-for-byte parity is the point.
	require.Equal(t, rAsc.ByModel[0].Cost, rDesc.ByModel[0].Cost,
		"by-model cost must not depend on session arrival order")
	require.Equal(t, rAsc.ByAgent[0].Cost, rDesc.ByAgent[0].Cost,
		"by-agent cost must not depend on session arrival order")
	require.Equal(t, rAsc.ByProject[0].Cost, rDesc.ByProject[0].Cost,
		"by-project cost must not depend on session arrival order")
}

// Category peaks need not coincide with the combined peak: a burst of
// delegated work must not hide a later increase in human-facing sessions.
func TestAggregate_IndependentSessionKindPeaks(t *testing.T) {
	p := baseParams(t, "2026-06-16", "UTC")
	sessions := []SessionMeta{
		{SessionID: "human-1", Project: "P", Agent: "claude"},
		{SessionID: "human-2", Project: "P", Agent: "claude"},
		{SessionID: "child-1", Project: "P", Agent: "claude", IsSubagent: true},
		{SessionID: "child-2", Project: "P", Agent: "claude", IsSubagent: true, IsAutomated: true},
		{SessionID: "automated", Project: "P", Agent: "claude", IsAutomated: true},
	}
	var events []ActivityEvent
	for _, span := range []struct{ id, start, end string }{
		{"human-1", "10:00", "10:04"},
		{"human-2", "10:03", "10:04"},
		{"child-1", "10:01", "10:03"},
		{"child-2", "10:01", "10:03"},
		{"automated", "10:00", "10:02"},
	} {
		events = append(events,
			ActivityEvent{SessionID: span.id, Ordinal: 1, Timestamp: "2026-06-16T" + span.start + ":00Z", Role: "user"},
			ActivityEvent{SessionID: span.id, Ordinal: 2, Timestamp: "2026-06-16T" + span.end + ":00Z", Role: "assistant", Model: "m1"},
		)
	}
	r := mustAggregate(t, p, sessions, events, nil)
	for _, tc := range []struct {
		name  string
		peak  Peak
		count int
		at    string
	}{
		{"combined", r.Peak, 4, "2026-06-16T10:01:00Z"},
		{"interactive", r.InteractivePeak, 2, "2026-06-16T10:03:00Z"},
		{"subagent", r.SubagentPeak, 2, "2026-06-16T10:01:00Z"},
		{"automated", r.AutomatedPeak, 1, "2026-06-16T10:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.count, tc.peak.Agents)
			require.NotNil(t, tc.peak.At)
			assert.Equal(t, tc.at, *tc.peak.At)
		})
	}
	bucket := r.Buckets[120]
	assert.Equal(t, 4, bucket.MaxAgents)
	assert.Equal(t, 2, bucket.MaxInteractiveAgents)
	assert.Equal(t, 2, bucket.MaxSubagentAgents)
	assert.Equal(t, 1, bucket.MaxAutomatedAgents)
	assert.Equal(t, 1, bucket.InteractiveAtPeak)
	assert.Equal(t, 2, bucket.SubagentAtPeak)
	assert.Equal(t, 1, bucket.AutomatedAtPeak)
	assert.InDelta(t, 4.0, r.Totals.ActiveMinutes, 0)
	assert.InDelta(t, 11.0, r.Totals.AgentMinutes, 0)
	assert.InDelta(t, 5.0, r.Totals.InteractiveAgentMinutes, 0)
	assert.InDelta(t, 4.0, r.Totals.SubagentAgentMinutes, 0)
	assert.InDelta(t, 2.0, r.Totals.AutomatedAgentMinutes, 0)
	for _, rows := range [][]KeyMinutes{r.ByProject, r.ByAgent, r.ByModel} {
		require.Len(t, rows, 1)
		assert.InDelta(t, 4.0, rows[0].SubagentAgentMinutes, 0)
		assert.InDelta(t, 5.0, rows[0].InteractiveAgentMinutes, 0)
		assert.InDelta(t, 2.0, rows[0].AutomatedAgentMinutes, 0)
	}
	for _, row := range r.BySession {
		if row.SessionID == "child-2" {
			assert.True(t, row.IsSubagent)
			assert.True(t, row.IsAutomated)
		}
	}
}

func TestWithExplicitTitleTimestampIDs(t *testing.T) {
	t.Parallel()
	for _, agent := range []string{"codebuff", "freebuff"} {
		a := SessionMeta{SessionID: agent + ":webshop:2026-07-15T20-01-32.065Z"}
		b := SessionMeta{SessionID: agent + ":webshop:2026-07-16T20-01-32.065Z"}
		first, second := a.WithExplicitTitle("").Title, b.WithExplicitTitle("").Title
		assert.NotEqual(t, first, second, agent)
		assert.Len(t, first, 8)
		assert.Len(t, second, 8)
	}
}
