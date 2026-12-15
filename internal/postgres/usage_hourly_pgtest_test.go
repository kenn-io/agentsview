//go:build pgtest

package postgres

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/storage"
)

func seedHourlyParityFixture(t *testing.T, local *db.DB) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, local.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern:         "claude-hourly",
			InputPerMTok:         money.Money{Microdollars: 3_000_000},
			OutputPerMTok:        money.Money{Microdollars: 15_000_000},
			CacheCreationPerMTok: money.Money{Microdollars: 3_750_000},
			CacheReadPerMTok:     money.Money{Microdollars: 300_000},
		},
		{
			ModelPattern:  "copilot-hourly",
			InputPerMTok:  money.Money{Microdollars: 1_000_000},
			OutputPerMTok: money.Money{Microdollars: 3_000_000},
		},
		{
			ModelPattern:  "cursor-hourly",
			InputPerMTok:  money.Money{Microdollars: 2_000_000},
			OutputPerMTok: money.Money{Microdollars: 6_000_000},
		},
	}))

	// Claude session spanning two hours on 2026-08-10 with duplicated streaming snapshots.
	claudeStart := "2026-08-10T10:00:00Z"
	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: "pg-hourly-claude", Project: "proj-alpha", Machine: "local",
		Agent: "claude", StartedAt: &claudeStart, UserMessageCount: 2, MessageCount: 3,
	}))
	require.NoError(t, local.InsertMessages(ctx, []db.Message{
		{
			SessionID: "pg-hourly-claude", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T10:15:00Z", Model: "claude-hourly",
			ClaudeMessageID: "snap-1", ClaudeRequestID: "req-1",
			TokenUsage: json.RawMessage(`{"input_tokens":1000,"output_tokens":100,"cache_read_input_tokens":500}`),
		},
		{
			SessionID: "pg-hourly-claude", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-08-10T10:16:00Z", Model: "claude-hourly",
			ClaudeMessageID: "snap-1", ClaudeRequestID: "req-1",
			TokenUsage: json.RawMessage(`{"input_tokens":1000,"output_tokens":300,"cache_read_input_tokens":500}`),
		},
		{
			SessionID: "pg-hourly-claude", Ordinal: 2, Role: "assistant",
			Timestamp: "2026-08-10T11:20:00Z", Model: "claude-hourly",
			ClaudeMessageID: "snap-2", ClaudeRequestID: "req-2",
			TokenUsage: json.RawMessage(`{"input_tokens":500,"output_tokens":200,"cache_creation_input_tokens":400}`),
		},
	}))

	// Multi-day Copilot authoritative cost (100,004 microdollars) whose daily-first
	// split (57,578 / 42,426) differs from flat hourly allocation (57,577 / 42,427).
	copilotStart := "2026-08-10T21:00:00Z"
	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: "pg-hourly-copilot", Project: "proj-beta", Machine: "local",
		Agent: "copilot", StartedAt: &copilotStart, UserMessageCount: 3, MessageCount: 3,
	}))
	authCost := money.Money{Microdollars: 100_004}
	require.NoError(t, local.ReplaceSessionUsageEvents(ctx, "pg-hourly-copilot", []db.UsageEvent{
		{
			Source: "turn", Model: "copilot-hourly",
			InputTokens: 333, OutputTokens: 111,
			OccurredAt: "2026-08-10T21:10:00Z", DedupKey: "pg-c-1",
		},
		{
			Source: "turn", Model: "copilot-hourly",
			InputTokens: 777, OutputTokens: 222,
			OccurredAt: "2026-08-10T22:20:00Z", DedupKey: "pg-c-2",
		},
		{
			Source: "shutdown", Model: "copilot-hourly",
			InputTokens: 555, OutputTokens: 333,
			Cost: &authCost, CostStatus: "exact", CostSource: db.CopilotReportedCostSource,
			OccurredAt: "2026-08-11T01:30:00Z", DedupKey: "pg-c-3",
		},
	}))

	// Cursor account-level usage rows across two hours.
	require.NoError(t, local.InsertCursorUsageEvents(ctx, []db.CursorUsageEvent{
		{
			Agent: "cursor", OccurredAt: "2026-08-10T10:40:00Z", Model: "cursor-hourly",
			InputTokens: 400, OutputTokens: 80, Charged: money.Money{Microdollars: 25_000},
			DedupKey: "pg-cursor-1",
		},
		{
			Agent: "cursor", OccurredAt: "2026-08-11T01:45:00Z", Model: "cursor-hourly",
			InputTokens: 600, OutputTokens: 120, Charged: money.Money{Microdollars: 35_000},
			DedupKey: "pg-cursor-2",
		},
	}))

	// America/New_York fall-back DST repeated 01:00 hours on 2026-11-01.
	nyStart := "2026-11-01T05:00:00Z"
	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: "pg-hourly-dst-ny", Project: "proj-dst", Machine: "local",
		Agent: "codex", StartedAt: &nyStart, UserMessageCount: 2, MessageCount: 2,
	}))
	require.NoError(t, local.InsertMessages(ctx, []db.Message{
		{
			SessionID: "pg-hourly-dst-ny", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-11-01T05:15:00Z", Model: "claude-hourly",
			TokenUsage: json.RawMessage(`{"input_tokens":1000,"output_tokens":50}`),
		},
		{
			SessionID: "pg-hourly-dst-ny", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-11-01T06:15:00Z", Model: "claude-hourly",
			TokenUsage: json.RawMessage(`{"input_tokens":2000,"output_tokens":75}`),
		},
	}))

	// Australia/Lord_Howe 30-minute fall-back DST transition on 2026-04-05.
	lhStart := "2026-04-04T14:30:00Z"
	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: "pg-hourly-dst-lh", Project: "proj-dst", Machine: "local",
		Agent: "codex", StartedAt: &lhStart, UserMessageCount: 2, MessageCount: 2,
	}))
	require.NoError(t, local.InsertMessages(ctx, []db.Message{
		{
			SessionID: "pg-hourly-dst-lh", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-04-04T14:45:00Z", Model: "claude-hourly",
			TokenUsage: json.RawMessage(`{"input_tokens":800,"output_tokens":40}`),
		},
		{
			SessionID: "pg-hourly-dst-lh", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-04-04T15:15:00Z", Model: "claude-hourly",
			TokenUsage: json.RawMessage(`{"input_tokens":1200,"output_tokens":60}`),
		},
	}))
}

func assertHourlyMatchesDailyResult(t *testing.T, daily db.DailyUsageResult, hourly db.HourlyUsageResult) {
	t.Helper()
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

func TestPostgresHourlyUsageMatchesSQLiteAndDaily(t *testing.T) {
	t.Parallel()
	const schema = usageTestSchema
	pgURL := testPGSchemaURL(t, schema)

	local := testDB(t)
	seedHourlyParityFixture(t, local)

	syncer, err := New(t.Context(), pgURL, schema, local, "parity-machine", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	_, err = syncer.Push(t.Context(), false, nil)
	require.NoError(t, err)

	// NewStore leaves usageCache nil so GetHourlyUsage exercises the direct
	// PostgreSQL query path without falling back to the SQLite mirror cache.
	remote, err := NewStore(t.Context(), pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, remote.Close()) })
	require.Nil(t, remote.usageCache, "direct PostgreSQL parity check must bypass the SQLite cache")

	cases := []struct {
		name       string
		filter     db.UsageFilter
		wantStarts []string
	}{
		{
			name: "multi-day UTC with authoritative copilot cost and cursor rows",
			filter: db.UsageFilter{
				From: "2026-08-10", To: "2026-08-11", Timezone: "UTC", Breakdowns: true,
			},
			wantStarts: []string{
				"2026-08-10T10:00:00Z",
				"2026-08-10T11:00:00Z",
				"2026-08-10T21:00:00Z",
				"2026-08-10T22:00:00Z",
				"2026-08-11T01:00:00Z",
			},
		},
		{
			name: "model filter disables authoritative override",
			filter: db.UsageFilter{
				From: "2026-08-10", To: "2026-08-11", Timezone: "UTC",
				Model: "copilot-hourly", Breakdowns: true,
			},
			wantStarts: []string{
				"2026-08-10T21:00:00Z",
				"2026-08-10T22:00:00Z",
				"2026-08-11T01:00:00Z",
			},
		},
		{
			name: "America/New_York fall-back DST keeps both 01:00 hours distinct",
			filter: db.UsageFilter{
				From: "2026-11-01", To: "2026-11-01", Timezone: "America/New_York", Breakdowns: true,
			},
			wantStarts: []string{
				"2026-11-01T01:00:00-04:00",
				"2026-11-01T01:00:00-05:00",
			},
		},
		{
			name: "Australia/Lord_Howe 30-minute fall-back DST clips at offset transition",
			filter: db.UsageFilter{
				From: "2026-04-05", To: "2026-04-05", Timezone: "Australia/Lord_Howe", Breakdowns: true,
			},
			wantStarts: []string{
				"2026-04-05T01:00:00+11:00",
				"2026-04-05T01:30:00+10:30",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wantHourly, err := local.GetHourlyUsage(t.Context(), tc.filter)
			require.NoError(t, err)
			gotHourly, err := remote.GetHourlyUsage(t.Context(), tc.filter)
			require.NoError(t, err)

			assert.Equal(t, wantHourly.Hourly, gotHourly.Hourly)
			assert.Equal(t, wantHourly.Totals, gotHourly.Totals)

			starts := make([]string, len(gotHourly.Hourly))
			for i, h := range gotHourly.Hourly {
				starts[i] = h.Start
			}
			assert.Equal(t, tc.wantStarts, starts)

			gotDaily, err := remote.GetDailyUsage(t.Context(), tc.filter)
			require.NoError(t, err)
			assertHourlyMatchesDailyResult(t, gotDaily, gotHourly)
		})
	}
}
