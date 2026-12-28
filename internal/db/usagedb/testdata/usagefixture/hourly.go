//go:build fts5

package usagefixture

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/money"
)

// SeedHourlyParity populates local with multi-hour Claude snapshots, a
// multi-day authoritative Copilot session (100,004 microdollars whose
// daily-first split 57,578 / 42,426 differs from flat allocation), Cursor
// rows, an America/New_York DST fall-back, and an Australia/Lord_Howe
// 30-minute DST fall-back.
func SeedHourlyParity(t *testing.T, local *usagedb.Usage, prefix string) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, local.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern: "claude-hourly", InputPerMTok: money.Money{Microdollars: 3_000_000},
			OutputPerMTok:        money.Money{Microdollars: 15_000_000},
			CacheCreationPerMTok: money.Money{Microdollars: 3_750_000},
			CacheReadPerMTok:     money.Money{Microdollars: 300_000},
		},
		{ModelPattern: "copilot-hourly", InputPerMTok: money.Money{Microdollars: 1_000_000}, OutputPerMTok: money.Money{Microdollars: 3_000_000}},
		{ModelPattern: "cursor-hourly", InputPerMTok: money.Money{Microdollars: 2_000_000}, OutputPerMTok: money.Money{Microdollars: 6_000_000}},
	}))

	claudeID := prefix + "-hourly-claude"
	claudeStart := "2026-08-10T10:00:00Z"
	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: claudeID, Project: "proj-alpha", Machine: "local",
		Agent: "claude", StartedAt: &claudeStart, UserMessageCount: 2, MessageCount: 3,
	}))
	require.NoError(t, local.InsertMessages(ctx, []db.Message{
		{SessionID: claudeID, Ordinal: 0, Role: "assistant", Timestamp: "2026-08-10T10:15:00Z", Model: "claude-hourly", ClaudeMessageID: "snap-1", ClaudeRequestID: "req-1", TokenUsage: json.RawMessage(`{"input_tokens":1000,"output_tokens":100,"cache_read_input_tokens":500}`)},
		{SessionID: claudeID, Ordinal: 1, Role: "assistant", Timestamp: "2026-08-10T10:16:00Z", Model: "claude-hourly", ClaudeMessageID: "snap-1", ClaudeRequestID: "req-1", TokenUsage: json.RawMessage(`{"input_tokens":1000,"output_tokens":300,"cache_read_input_tokens":500}`)},
		{SessionID: claudeID, Ordinal: 2, Role: "assistant", Timestamp: "2026-08-10T11:20:00Z", Model: "claude-hourly", ClaudeMessageID: "snap-2", ClaudeRequestID: "req-2", TokenUsage: json.RawMessage(`{"input_tokens":500,"output_tokens":200,"cache_creation_input_tokens":400}`)},
	}))

	copilotID := prefix + "-hourly-copilot"
	copilotStart := "2026-08-10T21:00:00Z"
	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: copilotID, Project: "proj-beta", Machine: "local",
		Agent: "copilot", StartedAt: &copilotStart, UserMessageCount: 3, MessageCount: 3,
	}))
	partialID := prefix + "-partial"
	require.NoError(t, local.UpsertSession(ctx, db.Session{ID: partialID, Project: "proj-beta", Machine: "local", Agent: "copilot", StartedAt: &copilotStart, UserMessageCount: 1, MessageCount: 1}))
	require.NoError(t, local.ReplaceSessionUsageEvents(ctx, partialID, []db.UsageEvent{{Source: "turn", Model: "demo-preview", InputTokens: 100, OccurredAt: "2026-08-10T21:15:00Z", DedupKey: prefix + "-partial"}}))
	authCost := money.Money{Microdollars: 100_004}
	require.NoError(t, local.ReplaceSessionUsageEvents(ctx, copilotID, []db.UsageEvent{
		{Source: "turn", Model: "copilot-hourly", InputTokens: 333, OutputTokens: 111, OccurredAt: "2026-08-10T21:10:00Z", DedupKey: prefix + "-c-1"},
		{Source: "turn", Model: "copilot-hourly", InputTokens: 777, OutputTokens: 222, OccurredAt: "2026-08-10T22:20:00Z", DedupKey: prefix + "-c-2"},
		{Source: "shutdown", Model: "copilot-hourly", InputTokens: 555, OutputTokens: 333, Cost: &authCost, CostStatus: "exact", CostSource: usagedb.CopilotReportedCostSource, OccurredAt: "2026-08-11T01:30:00Z", DedupKey: prefix + "-c-3"},
	}))

	require.NoError(t, local.InsertCursorUsageEvents(ctx, []db.CursorUsageEvent{
		{Agent: "cursor", OccurredAt: "2026-08-10T10:40:00Z", Model: "cursor-hourly", InputTokens: 400, OutputTokens: 80, Charged: money.Money{Microdollars: 25_000}, DedupKey: prefix + "-cursor-1"},
		{Agent: "cursor", OccurredAt: "2026-08-11T01:45:00Z", Model: "cursor-hourly", InputTokens: 600, OutputTokens: 120, Charged: money.Money{Microdollars: 35_000}, DedupKey: prefix + "-cursor-2"},
	}))

	nyID := prefix + "-hourly-dst-ny"
	nyStart := "2026-11-01T05:00:00Z"
	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: nyID, Project: "proj-dst", Machine: "local",
		Agent: "codex", StartedAt: &nyStart, UserMessageCount: 2, MessageCount: 2,
	}))
	require.NoError(t, local.InsertMessages(ctx, []db.Message{
		{SessionID: nyID, Ordinal: 0, Role: "assistant", Timestamp: "2026-11-01T05:15:00Z", Model: "claude-hourly", TokenUsage: json.RawMessage(`{"input_tokens":1000,"output_tokens":50}`)},
		{SessionID: nyID, Ordinal: 1, Role: "assistant", Timestamp: "2026-11-01T06:15:00Z", Model: "claude-hourly", TokenUsage: json.RawMessage(`{"input_tokens":2000,"output_tokens":75}`)},
	}))

	lhID := prefix + "-hourly-dst-lh"
	lhStart := "2026-04-04T14:30:00Z"
	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: lhID, Project: "proj-dst", Machine: "local",
		Agent: "codex", StartedAt: &lhStart, UserMessageCount: 2, MessageCount: 2,
	}))
	require.NoError(t, local.InsertMessages(ctx, []db.Message{
		{SessionID: lhID, Ordinal: 0, Role: "assistant", Timestamp: "2026-04-04T14:45:00Z", Model: "claude-hourly", TokenUsage: json.RawMessage(`{"input_tokens":800,"output_tokens":40}`)},
		{SessionID: lhID, Ordinal: 1, Role: "assistant", Timestamp: "2026-04-04T15:15:00Z", Model: "claude-hourly", TokenUsage: json.RawMessage(`{"input_tokens":1200,"output_tokens":60}`)},
	}))
}

type usageReader interface {
	GetDailyUsage(ctx context.Context, f usagedb.UsageFilter) (usagedb.DailyUsageResult, error)
	GetHourlyUsage(ctx context.Context, f usagedb.UsageFilter) (usagedb.HourlyUsageResult, error)
}

// CheckHourlyParity asserts that remote matches SQLite on hourly buckets and
// totals and agrees with its own GetDailyUsage across all seeded scenarios.
func CheckHourlyParity(t *testing.T, local, remote usageReader) {
	t.Helper()
	cases := []struct {
		name       string
		filter     usagedb.UsageFilter
		wantStarts []string
	}{
		{
			name:   "multi-day UTC with authoritative copilot cost and cursor rows",
			filter: usagedb.UsageFilter{From: "2026-08-10", To: "2026-08-11", Timezone: "UTC", Breakdowns: true},
			wantStarts: []string{
				"2026-08-10T10:00:00Z", "2026-08-10T11:00:00Z",
				"2026-08-10T21:00:00Z", "2026-08-10T22:00:00Z", "2026-08-11T01:00:00Z",
			},
		},
		{
			name:       "model filter disables authoritative override",
			filter:     usagedb.UsageFilter{From: "2026-08-10", To: "2026-08-11", Timezone: "UTC", Model: "copilot-hourly", Breakdowns: true},
			wantStarts: []string{"2026-08-10T21:00:00Z", "2026-08-10T22:00:00Z", "2026-08-11T01:00:00Z"},
		},
		{
			name:       "America/New_York fall-back DST keeps both 01:00 hours distinct",
			filter:     usagedb.UsageFilter{From: "2026-11-01", To: "2026-11-01", Timezone: "America/New_York", Breakdowns: true},
			wantStarts: []string{"2026-11-01T01:00:00-04:00", "2026-11-01T01:00:00-05:00"},
		},
		{
			name:       "Australia/Lord_Howe 30-minute fall-back DST clips at offset transition",
			filter:     usagedb.UsageFilter{From: "2026-04-05", To: "2026-04-05", Timezone: "Australia/Lord_Howe", Breakdowns: true},
			wantStarts: []string{"2026-04-05T01:00:00+11:00", "2026-04-05T01:30:00+10:30"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			wantHourly, err := local.GetHourlyUsage(ctx, tc.filter)
			require.NoError(t, err)
			gotHourly, err := remote.GetHourlyUsage(ctx, tc.filter)
			require.NoError(t, err)

			assert.Equal(t, wantHourly.Hourly, gotHourly.Hourly)
			assert.Equal(t, wantHourly.Totals, gotHourly.Totals)
			starts := make([]string, len(gotHourly.Hourly))
			for i, h := range gotHourly.Hourly {
				starts[i] = h.Start
			}
			assert.Equal(t, tc.wantStarts, starts)

			gotDaily, err := remote.GetDailyUsage(ctx, tc.filter)
			require.NoError(t, err)
			assertHourlyMatchesDaily(t, gotDaily, gotHourly)
		})
	}
}

func assertHourlyMatchesDaily(t *testing.T, daily usagedb.DailyUsageResult, hourly usagedb.HourlyUsageResult) {
	t.Helper()
	assert.Equal(t, daily.Totals.CopilotUnpricedModels, hourly.Totals.CopilotUnpricedModels)
	assert.Equal(t, daily.Totals.InputTokens, hourly.Totals.InputTokens)
	assert.Equal(t, daily.Totals.OutputTokens, hourly.Totals.OutputTokens)
	assert.Equal(t, daily.Totals.CacheCreationTokens, hourly.Totals.CacheCreationTokens)
	assert.Equal(t, daily.Totals.CacheReadTokens, hourly.Totals.CacheReadTokens)
	assert.Equal(t, daily.Totals.TotalCost, hourly.Totals.TotalCost)

	type dayAgg struct {
		in, out, cc, cr int
		cost            int64
	}
	byDate := make(map[string]*dayAgg)
	for _, h := range hourly.Hourly {
		agg := byDate[h.Date]
		if agg == nil {
			agg = &dayAgg{}
			byDate[h.Date] = agg
		}
		agg.in += h.InputTokens
		agg.out += h.OutputTokens
		agg.cc += h.CacheCreationTokens
		agg.cr += h.CacheReadTokens
		agg.cost += h.TotalCost.Microdollars
	}
	require.Len(t, byDate, len(daily.Daily))
	for _, d := range daily.Daily {
		agg := byDate[d.Date]
		require.NotNil(t, agg, "missing hourly buckets for %s", d.Date)
		assert.Equal(t, d.InputTokens, agg.in, "date %s input tokens", d.Date)
		assert.Equal(t, d.OutputTokens, agg.out, "date %s output tokens", d.Date)
		assert.Equal(t, d.CacheCreationTokens, agg.cc, "date %s cache creation", d.Date)
		assert.Equal(t, d.CacheReadTokens, agg.cr, "date %s cache read", d.Date)
		assert.Equal(t, d.TotalCost.Microdollars, agg.cost, "date %s total cost", d.Date)
	}
}
