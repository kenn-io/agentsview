//go:build fts5

package db

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/money"
)

func seedHourlyUsageArchive(t *testing.T, database *DB) {
	t.Helper()
	require.NoError(t, database.UpsertModelPricing([]ModelPricing{
		{
			ModelPattern:           "hourly-model-a",
			InputPerMTok:           money.Money{Microdollars: 3_000_000},
			OutputPerMTok:          money.Money{Microdollars: 15_000_000},
			CacheCreationPerMTok:   money.Money{Microdollars: 3_750_000},
			CacheCreation1hPerMTok: money.Money{Microdollars: 6_000_000},
			CacheReadPerMTok:       money.Money{Microdollars: 300_000},
		},
		{
			ModelPattern:  "hourly-model-b",
			InputPerMTok:  money.Money{Microdollars: 1_000_000},
			OutputPerMTok: money.Money{Microdollars: 4_000_000},
		},
	}))

	s1Start := "2026-08-10T09:00:00Z"
	s2Start := "2026-08-10T09:30:00Z"
	s3Start := "2026-08-10T10:00:00Z"
	s4Start := "2026-08-10T11:00:00Z"
	s5Start := "2026-08-11T08:00:00Z"
	sAutoStart := "2026-08-10T12:00:00Z"

	insertSession(t, database, "claude-primary", "proj-alpha", func(s *Session) {
		s.Agent = "claude"
		s.Machine = "machine-a"
		s.StartedAt = &s1Start
		s.UserMessageCount = 3
	})
	insertSession(t, database, "claude-fork", "proj-beta", func(s *Session) {
		s.Agent = "claude"
		s.Machine = "machine-a"
		s.StartedAt = &s2Start
		s.UserMessageCount = 2
	})
	insertSession(t, database, "codex-main", "proj-alpha", func(s *Session) {
		s.Agent = "codex"
		s.Machine = "machine-b"
		s.StartedAt = &s3Start
		s.UserMessageCount = 4
	})
	insertSession(t, database, "copilot-auth", "proj-alpha", func(s *Session) {
		s.Agent = "copilot"
		s.Machine = "machine-a"
		s.StartedAt = &s4Start
		s.UserMessageCount = 2
	})
	insertSession(t, database, "codex-day2", "proj-beta", func(s *Session) {
		s.Agent = "codex"
		s.Machine = "machine-b"
		s.StartedAt = &s5Start
		s.UserMessageCount = 1
	})
	insertSession(t, database, "claude-auto", "proj-alpha", func(s *Session) {
		s.Agent = "claude"
		s.Machine = "machine-a"
		s.StartedAt = &sAutoStart
		s.IsAutomated = true
		s.UserMessageCount = 2
	})

	require.NoError(t, database.InsertMessages(t.Context(), []Message{
		// Hour 09:00Z: claude-primary message with 5m + 1h cache write and web search.
		{
			SessionID: "claude-primary", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T09:15:00Z", Model: "hourly-model-a",
			TokenUsage:      []byte(`{"input_tokens":1000,"output_tokens":500,"cache_creation_input_tokens":400,"cache_creation":{"ephemeral_1h_input_tokens":100},"cache_read_input_tokens":2000,"server_tool_use":{"web_search_requests":1}}`),
			ClaudeMessageID: "msg-1", ClaudeRequestID: "req-1",
		},
		// Cross-session Claude snapshot duplicate: claude-primary has earlier timestamp
		// (wins attribution), claude-fork has larger output_tokens (wins token payload).
		{
			SessionID: "claude-primary", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-08-10T09:40:00Z", Model: "hourly-model-a",
			TokenUsage:      []byte(`{"input_tokens":500,"output_tokens":100}`),
			ClaudeMessageID: "msg-shared", ClaudeRequestID: "req-shared",
		},
		{
			SessionID: "claude-fork", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T09:41:00Z", Model: "hourly-model-a",
			TokenUsage:      []byte(`{"input_tokens":500,"output_tokens":250}`),
			ClaudeMessageID: "msg-shared", ClaudeRequestID: "req-shared",
		},
		// Hour 10:00Z: codex-main.
		{
			SessionID: "codex-main", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T10:20:00Z", Model: "hourly-model-b",
			TokenUsage: []byte(`{"input_tokens":2000,"output_tokens":800}`),
		},
		// Day 2 hour 08:00Z: one-shot codex session.
		{
			SessionID: "codex-day2", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-11T08:10:00Z", Model: "hourly-model-b",
			TokenUsage: []byte(`{"input_tokens":1500,"output_tokens":300}`),
		},
		// Hour 12:00Z: automated session.
		{
			SessionID: "claude-auto", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T12:05:00Z", Model: "hourly-model-a",
			TokenUsage: []byte(`{"input_tokens":800,"output_tokens":200}`),
		},
	}))

	// Copilot session with authoritative shutdown cost spanning two hours (11:00Z & 12:00Z).
	authCost := money.Money{Microdollars: 90_000}
	require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "copilot-auth", []UsageEvent{
		{
			Source: "turn", Model: "hourly-model-b",
			InputTokens: 1000, OutputTokens: 200,
			OccurredAt: "2026-08-10T11:15:00Z", DedupKey: "copilot-turn-1",
		},
		{
			Source: "shutdown", Model: "hourly-model-b",
			InputTokens: 2000, OutputTokens: 400,
			Cost: &authCost, CostStatus: "exact", CostSource: CopilotReportedCostSource,
			OccurredAt: "2026-08-10T12:30:00Z", DedupKey: "copilot-shutdown-1",
		},
	}))

	// Cursor account usage events (interactive + headless).
	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []CursorUsageEvent{
		{
			OccurredAt: "2026-08-10T10:45:00Z", Model: "hourly-model-b",
			InputTokens: 300, OutputTokens: 100,
			Charged: money.MustParseDollars("0.15"), DedupKey: "cursor-interactive-1",
		},
		{
			OccurredAt: "2026-08-10T12:45:00Z", Model: "hourly-model-b",
			InputTokens: 400, OutputTokens: 150,
			Charged: money.MustParseDollars("0.25"), DedupKey: "cursor-headless-1",
			IsHeadless: true,
		},
	}))
}

func assertHourlyMatchesDaily(t *testing.T, daily DailyUsageResult, hourly HourlyUsageResult) {
	t.Helper()
	assert.Equal(t, daily.Totals.InputTokens, hourly.Totals.InputTokens)
	assert.Equal(t, daily.Totals.OutputTokens, hourly.Totals.OutputTokens)
	assert.Equal(t, daily.Totals.CacheCreationTokens, hourly.Totals.CacheCreationTokens)
	assert.Equal(t, daily.Totals.CacheReadTokens, hourly.Totals.CacheReadTokens)
	assert.Equal(t, daily.Totals.TotalCost, hourly.Totals.TotalCost)
	assert.Equal(t, daily.Totals.CacheSavings, hourly.Totals.CacheSavings)
	assert.InDelta(t, daily.Totals.CopilotAICredits, hourly.Totals.CopilotAICredits, 1e-12)

	type dayAgentKey struct{ date, agent string }
	dailyTotals := make(map[string]UsageTotals)
	dailyByAgent := make(map[dayAgentKey]money.Money)
	for _, d := range daily.Daily {
		dailyTotals[d.Date] = UsageTotals{
			InputTokens:         d.InputTokens,
			OutputTokens:        d.OutputTokens,
			CacheCreationTokens: d.CacheCreationTokens,
			CacheReadTokens:     d.CacheReadTokens,
			TotalCost:           d.TotalCost,
		}
		for _, ab := range d.AgentBreakdowns {
			dailyByAgent[dayAgentKey{d.Date, ab.Agent}] = ab.Cost
		}
	}

	hourlyTotals := make(map[string]UsageTotals)
	hourlyByAgent := make(map[dayAgentKey]money.Money)
	for _, h := range hourly.Hourly {
		cur := hourlyTotals[h.Date]
		cur.InputTokens += h.InputTokens
		cur.OutputTokens += h.OutputTokens
		cur.CacheCreationTokens += h.CacheCreationTokens
		cur.CacheReadTokens += h.CacheReadTokens
		var err error
		cur.TotalCost, err = money.Add(cur.TotalCost, h.TotalCost)
		require.NoError(t, err)
		hourlyTotals[h.Date] = cur
		for _, ab := range h.AgentBreakdowns {
			k := dayAgentKey{h.Date, ab.Agent}
			hourlyByAgent[k], err = money.Add(hourlyByAgent[k], ab.Cost)
			require.NoError(t, err)
		}
	}
	assert.Equal(t, dailyTotals, hourlyTotals)
	assert.Equal(t, dailyByAgent, hourlyByAgent)
}

func TestGetHourlyUsageMatchesDailyUsage(t *testing.T) {
	database := testDB(t)
	seedHourlyUsageArchive(t, database)

	cases := []struct {
		name   string
		filter UsageFilter
	}{
		{
			name:   "single day all agents",
			filter: UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Breakdowns: true},
		},
		{
			name:   "multi day all agents",
			filter: UsageFilter{From: "2026-08-10", To: "2026-08-11", Timezone: "UTC", Breakdowns: true},
		},
		{
			name:   "exclude automated",
			filter: UsageFilter{From: "2026-08-10", To: "2026-08-11", Timezone: "UTC", ExcludeAutomated: true, Breakdowns: true},
		},
		{
			name:   "automated only",
			filter: UsageFilter{From: "2026-08-10", To: "2026-08-11", Timezone: "UTC", AutomatedScope: "automated", Breakdowns: true},
		},
		{
			name:   "exclude one shot",
			filter: UsageFilter{From: "2026-08-10", To: "2026-08-11", Timezone: "UTC", ExcludeOneShot: true, Breakdowns: true},
		},
		{
			name:   "agent filter claude",
			filter: UsageFilter{From: "2026-08-10", To: "2026-08-11", Timezone: "UTC", Agent: "claude", Breakdowns: true},
		},
		{
			name:   "agent filter cursor",
			filter: UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Agent: "cursor", Breakdowns: true},
		},
		{
			name:   "project filter drops cursor",
			filter: UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Project: "proj-alpha", Breakdowns: true},
		},
		{
			name:   "model filter disables authoritative override",
			filter: UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Model: "hourly-model-b", Breakdowns: true},
		},
		{
			name:   "non-journaled active_since path",
			filter: UsageFilter{From: "2026-08-10", To: "2026-08-11", Timezone: "UTC", ActiveSince: "2026-08-10T09:50:00Z", Breakdowns: true},
		},
		{
			name:   "empty day",
			filter: UsageFilter{From: "2026-08-15", To: "2026-08-15", Timezone: "UTC", Breakdowns: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			daily, err := database.GetDailyUsage(t.Context(), tc.filter)
			require.NoError(t, err)
			hourly, err := database.GetHourlyUsage(t.Context(), tc.filter)
			require.NoError(t, err)
			require.NotNil(t, hourly.Hourly)
			assertHourlyMatchesDaily(t, daily, hourly)
		})
	}
}

func TestGetHourlyUsageDSTAndHalfHourTimezones(t *testing.T) {
	database := testDB(t)
	require.NoError(t, database.UpsertModelPricing([]ModelPricing{
		{
			ModelPattern:  "dst-model",
			InputPerMTok:  money.Money{Microdollars: 1_000_000},
			OutputPerMTok: money.Money{Microdollars: 2_000_000},
		},
	}))
	start := "2026-03-08T00:00:00Z"
	insertSession(t, database, "dst-session", "proj-dst", func(s *Session) {
		s.Agent = "claude"
		s.StartedAt = &start
		s.UserMessageCount = 4
	})
	require.NoError(t, database.InsertMessages(t.Context(), []Message{
		// Fall-back day in America/New_York (2026-11-01):
		// 05:30Z = 01:30 EDT (-04:00), 06:30Z = 01:30 EST (-05:00).
		{
			SessionID: "dst-session", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-11-01T05:30:00Z", Model: "dst-model",
			TokenUsage: []byte(`{"input_tokens":1000,"output_tokens":100}`),
		},
		{
			SessionID: "dst-session", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-11-01T06:30:00Z", Model: "dst-model",
			TokenUsage: []byte(`{"input_tokens":2000,"output_tokens":200}`),
		},
		// Spring-forward day in America/New_York (2026-03-08):
		// 06:30Z = 01:30 EST (-05:00), 07:30Z = 03:30 EDT (-04:00); 02:00 is skipped.
		{
			SessionID: "dst-session", Ordinal: 2, Role: "assistant",
			Timestamp: "2026-03-08T06:30:00Z", Model: "dst-model",
			TokenUsage: []byte(`{"input_tokens":3000,"output_tokens":300}`),
		},
		{
			SessionID: "dst-session", Ordinal: 3, Role: "assistant",
			Timestamp: "2026-03-08T07:30:00Z", Model: "dst-model",
			TokenUsage: []byte(`{"input_tokens":4000,"output_tokens":400}`),
		},
		// Half-hour offset Asia/Kolkata (+05:30):
		// 2026-08-10T04:15:00Z = 2026-08-10T09:45:00+05:30.
		{
			SessionID: "dst-session", Ordinal: 4, Role: "assistant",
			Timestamp: "2026-08-10T04:15:00Z", Model: "dst-model",
			TokenUsage: []byte(`{"input_tokens":5000,"output_tokens":500}`),
		},
	}))

	t.Run("fall-back keeps both 01:00 hours distinct", func(t *testing.T) {
		f := UsageFilter{From: "2026-11-01", To: "2026-11-01", Timezone: "America/New_York", Breakdowns: true}
		daily, err := database.GetDailyUsage(t.Context(), f)
		require.NoError(t, err)
		hourly, err := database.GetHourlyUsage(t.Context(), f)
		require.NoError(t, err)
		require.Len(t, hourly.Hourly, 2)
		assert.Equal(t, "2026-11-01T01:00:00-04:00", hourly.Hourly[0].Start)
		assert.Equal(t, "2026-11-01T01:00:00-05:00", hourly.Hourly[0].End)
		assert.Equal(t, "2026-11-01", hourly.Hourly[0].Date)
		assert.Equal(t, 1000, hourly.Hourly[0].InputTokens)
		assert.Equal(t, "2026-11-01T01:00:00-05:00", hourly.Hourly[1].Start)
		assert.Equal(t, "2026-11-01T02:00:00-05:00", hourly.Hourly[1].End)
		assert.Equal(t, "2026-11-01", hourly.Hourly[1].Date)
		assert.Equal(t, 2000, hourly.Hourly[1].InputTokens)
		assertHourlyMatchesDaily(t, daily, hourly)
	})

	t.Run("spring-forward skips nonexistent 02:00 hour", func(t *testing.T) {
		f := UsageFilter{From: "2026-03-08", To: "2026-03-08", Timezone: "America/New_York", Breakdowns: true}
		daily, err := database.GetDailyUsage(t.Context(), f)
		require.NoError(t, err)
		hourly, err := database.GetHourlyUsage(t.Context(), f)
		require.NoError(t, err)
		require.Len(t, hourly.Hourly, 2)
		assert.Equal(t, "2026-03-08T01:00:00-05:00", hourly.Hourly[0].Start)
		assert.Equal(t, "2026-03-08T03:00:00-04:00", hourly.Hourly[0].End)
		assert.Equal(t, "2026-03-08T03:00:00-04:00", hourly.Hourly[1].Start)
		assert.Equal(t, "2026-03-08T04:00:00-04:00", hourly.Hourly[1].End)
		assertHourlyMatchesDaily(t, daily, hourly)
	})

	t.Run("half-hour timezone aligns to local clock hour", func(t *testing.T) {
		f := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "Asia/Kolkata", Breakdowns: true}
		daily, err := database.GetDailyUsage(t.Context(), f)
		require.NoError(t, err)
		hourly, err := database.GetHourlyUsage(t.Context(), f)
		require.NoError(t, err)
		require.Len(t, hourly.Hourly, 1)
		assert.Equal(t, "2026-08-10T09:00:00+05:30", hourly.Hourly[0].Start)
		assert.Equal(t, "2026-08-10T10:00:00+05:30", hourly.Hourly[0].End)
		assert.Equal(t, "2026-08-10", hourly.Hourly[0].Date)
		assertHourlyMatchesDaily(t, daily, hourly)
	})

	t.Run("30-minute DST fall-back clips at offset transition (Australia/Lord_Howe)", func(t *testing.T) {
		// On 2026-04-05 in Australia/Lord_Howe, 02:00+11:00 falls back to 01:30+10:30.
		// 2026-04-04T14:15:00Z = 2026-04-05T01:15:00+11:00
		// 2026-04-04T15:15:00Z = 2026-04-05T01:45:00+10:30
		require.NoError(t, database.InsertMessages(t.Context(), []Message{
			{
				SessionID: "dst-session", Ordinal: 5, Role: "assistant",
				Timestamp: "2026-04-04T14:15:00Z", Model: "dst-model",
				TokenUsage: []byte(`{"input_tokens":1100,"output_tokens":110}`),
			},
			{
				SessionID: "dst-session", Ordinal: 6, Role: "assistant",
				Timestamp: "2026-04-04T15:15:00Z", Model: "dst-model",
				TokenUsage: []byte(`{"input_tokens":2200,"output_tokens":220}`),
			},
		}))
		f := UsageFilter{From: "2026-04-05", To: "2026-04-05", Timezone: "Australia/Lord_Howe", Breakdowns: true}
		daily, err := database.GetDailyUsage(t.Context(), f)
		require.NoError(t, err)
		hourly, err := database.GetHourlyUsage(t.Context(), f)
		require.NoError(t, err)
		require.Len(t, hourly.Hourly, 2)
		assert.Equal(t, "2026-04-05T01:00:00+11:00", hourly.Hourly[0].Start)
		assert.Equal(t, "2026-04-05T01:30:00+10:30", hourly.Hourly[0].End)
		assert.Equal(t, "2026-04-05T01:30:00+10:30", hourly.Hourly[1].Start)
		assert.Equal(t, "2026-04-05T02:00:00+10:30", hourly.Hourly[1].End)
		assertHourlyMatchesDaily(t, daily, hourly)
	})

	t.Run("30-minute DST spring-forward clips at offset transition (Australia/Lord_Howe)", func(t *testing.T) {
		// On 2026-10-04 in Australia/Lord_Howe, 02:00+10:30 springs forward to 02:30+11:00.
		// 2026-10-03T15:15:00Z = 2026-10-04T01:45:00+10:30
		// 2026-10-03T15:45:00Z = 2026-10-04T02:45:00+11:00
		require.NoError(t, database.InsertMessages(t.Context(), []Message{
			{
				SessionID: "dst-session", Ordinal: 7, Role: "assistant",
				Timestamp: "2026-10-03T15:15:00Z", Model: "dst-model",
				TokenUsage: []byte(`{"input_tokens":3300,"output_tokens":330}`),
			},
			{
				SessionID: "dst-session", Ordinal: 8, Role: "assistant",
				Timestamp: "2026-10-03T15:45:00Z", Model: "dst-model",
				TokenUsage: []byte(`{"input_tokens":4400,"output_tokens":440}`),
			},
		}))
		f := UsageFilter{From: "2026-10-04", To: "2026-10-04", Timezone: "Australia/Lord_Howe", Breakdowns: true}
		daily, err := database.GetDailyUsage(t.Context(), f)
		require.NoError(t, err)
		hourly, err := database.GetHourlyUsage(t.Context(), f)
		require.NoError(t, err)
		require.Len(t, hourly.Hourly, 2)
		assert.Equal(t, "2026-10-04T01:00:00+10:30", hourly.Hourly[0].Start)
		assert.Equal(t, "2026-10-04T02:30:00+11:00", hourly.Hourly[0].End)
		assert.Equal(t, "2026-10-04T02:30:00+11:00", hourly.Hourly[1].Start)
		assert.Equal(t, "2026-10-04T03:00:00+11:00", hourly.Hourly[1].End)
		assertHourlyMatchesDaily(t, daily, hourly)
	})
}

func TestGetHourlyUsageCrossMidnightClaudeSnapshotsMatchDaily(t *testing.T) {
	database := testDB(t)
	require.NoError(t, database.UpsertModelPricing([]ModelPricing{
		{
			ModelPattern:  "midnight-model",
			InputPerMTok:  money.Money{Microdollars: 3_000_000},
			OutputPerMTok: money.Money{Microdollars: 15_000_000},
		},
	}))
	start := "2026-08-10T23:50:00Z"
	insertSession(t, database, "midnight-session", "proj-midnight", func(s *Session) {
		s.Agent = "claude"
		s.StartedAt = &start
		s.UserMessageCount = 2
	})
	require.NoError(t, database.InsertMessages(t.Context(), []Message{
		{
			SessionID: "midnight-session", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T23:59:59Z", Model: "midnight-model",
			TokenUsage:      []byte(`{"input_tokens":500,"output_tokens":100}`),
			ClaudeMessageID: "msg-midnight", ClaudeRequestID: "req-midnight",
		},
		{
			SessionID: "midnight-session", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-08-11T00:00:01Z", Model: "midnight-model",
			TokenUsage:      []byte(`{"input_tokens":500,"output_tokens":250}`),
			ClaudeMessageID: "msg-midnight", ClaudeRequestID: "req-midnight",
		},
	}))

	for _, tc := range []struct {
		name     string
		from, to string
	}{
		{"day 1 only retains earlier snapshot", "2026-08-10", "2026-08-10"},
		{"day 2 only retains later snapshot", "2026-08-11", "2026-08-11"},
		{"two-day span deduplicates across midnight", "2026-08-10", "2026-08-11"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := UsageFilter{From: tc.from, To: tc.to, Timezone: "UTC", Breakdowns: true}
			daily, err := database.GetDailyUsage(t.Context(), f)
			require.NoError(t, err)
			hourly, err := database.GetHourlyUsage(t.Context(), f)
			require.NoError(t, err)
			assert.NotEmpty(t, hourly.Hourly)
			assertHourlyMatchesDaily(t, daily, hourly)
		})
	}
}

func TestGetHourlyUsageMultiDayAuthoritativeCostParity(t *testing.T) {
	database := testDB(t)
	require.NoError(t, database.UpsertModelPricing([]ModelPricing{
		{
			ModelPattern:  "copilot-model",
			InputPerMTok:  money.Money{Microdollars: 1_000_000},
			OutputPerMTok: money.Money{Microdollars: 3_000_000},
		},
	}))
	start := "2026-08-10T21:00:00Z"
	insertSession(t, database, "copilot-multi-day", "proj-copilot", func(s *Session) {
		s.Agent = "copilot"
		s.StartedAt = &start
		s.UserMessageCount = 3
	})
	// Non-divisible authoritative total spanning 2 days and 3 hours with
	// different positive estimated weights: daily-first allocation yields
	// 57,578 / 42,426 microdollars across the two days whereas naive flat
	// hourly allocation yields 57,577 / 42,427.
	authCost := money.Money{Microdollars: 100_004}
	require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "copilot-multi-day", []UsageEvent{
		{
			Source: "turn", Model: "copilot-model",
			InputTokens: 333, OutputTokens: 111,
			OccurredAt: "2026-08-10T21:10:00Z", DedupKey: "c-1",
		},
		{
			Source: "turn", Model: "copilot-model",
			InputTokens: 777, OutputTokens: 222,
			OccurredAt: "2026-08-10T22:20:00Z", DedupKey: "c-2",
		},
		{
			Source: "shutdown", Model: "copilot-model",
			InputTokens: 555, OutputTokens: 333,
			Cost: &authCost, CostStatus: "exact", CostSource: CopilotReportedCostSource,
			OccurredAt: "2026-08-11T01:30:00Z", DedupKey: "c-3",
		},
	}))

	f := UsageFilter{From: "2026-08-10", To: "2026-08-11", Timezone: "UTC", Breakdowns: true}
	daily, err := database.GetDailyUsage(t.Context(), f)
	require.NoError(t, err)
	hourly, err := database.GetHourlyUsage(t.Context(), f)
	require.NoError(t, err)
	require.Len(t, hourly.Hourly, 3)
	assert.Equal(t, int64(57_578), hourly.Hourly[0].TotalCost.Microdollars+hourly.Hourly[1].TotalCost.Microdollars)
	assert.Equal(t, int64(42_426), hourly.Hourly[2].TotalCost.Microdollars)
	assertHourlyMatchesDaily(t, daily, hourly)
}

func TestHourlyCursorFactsQuerySeeksTimestampIndex(t *testing.T) {
	database := testDB(t)
	seedHourlyUsageArchive(t, database)
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Breakdowns: true}
	cache := warmJournaledUsage(t, database, filter)

	// Populate sqlite_stat1 with realistic multi-month account-usage row counts
	// so SQLite does not short-circuit to a full scan on the 2-row unit fixture.
	_, err := cache.writeDB().ExecContext(t.Context(), `
		UPDATE sqlite_stat1 SET stat = '50000 1 1' WHERE tbl = 'cursor_usage_facts' AND idx = 'cursor_usage_facts_timestamp';
		UPDATE sqlite_stat1 SET stat = '50000 1' WHERE tbl = 'cursor_usage_facts' AND idx = 'cursor_usage_facts_dedup_key';
		UPDATE sqlite_stat1 SET stat = '50000' WHERE tbl = 'cursor_usage_facts' AND idx IS NULL;
		ANALYZE sqlite_master;`)
	require.NoError(t, err)
	// Refresh reader connection schema/stat cache.
	_, err = cache.db.ExecContext(t.Context(), `ANALYZE sqlite_master`)
	require.NoError(t, err)

	minPadMs, maxPadMs, ok := hourlyPaddedMillisBounds("2026-08-10", "2026-08-10", time.UTC)
	require.True(t, ok)
	for _, exact := range []bool{true, false} {
		func() {
			query, args := buildHourlyCursorFactsSQL(
				usageQuerySnapshot{CursorHighWater: 100, exactAccountRevision: exact},
				minPadMs, maxPadMs, true,
			)
			rows, err := cache.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
			require.NoError(t, err)
			defer rows.Close()
			plan := strings.Join(explainQueryPlanDetails(t, rows), "\n")
			assert.Contains(t, plan, "SEARCH cursor_usage_facts USING INDEX cursor_usage_facts_timestamp")
			assert.NotContains(t, plan, "SCAN cursor_usage_facts")
		}()
	}
}

func TestVerifyHourlyCandidateFactRevisionsDetectsStaleFacts(t *testing.T) {
	database := testDB(t)
	seedHourlyUsageArchive(t, database)
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Breakdowns: true}
	cache := warmJournaledUsage(t, database, filter)

	conn, err := cache.db.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()

	var currentRev int64
	require.NoError(t, conn.QueryRowContext(t.Context(),
		`SELECT install_revision FROM usage_cached_sessions WHERE session_id = 'claude-primary'`,
	).Scan(&currentRev))

	require.NoError(t, verifyHourlyCandidateFactRevisions(
		t.Context(), conn, `["claude-primary"]`, map[string]int64{"claude-primary": currentRev},
	))
	err = verifyHourlyCandidateFactRevisions(
		t.Context(), conn, `["claude-primary"]`, map[string]int64{"claude-primary": currentRev - 1},
	)
	require.ErrorIs(t, err, errUsageCacheSourceChanged)
}

func TestGetHourlyUsageWarmCacheActiveSinceAndTerminationFilters(t *testing.T) {
	database := testDB(t)
	require.NoError(t, database.UpsertModelPricing([]ModelPricing{
		{
			ModelPattern:  "hourly-filter-model",
			InputPerMTok:  money.Money{Microdollars: 1_000_000},
			OutputPerMTok: money.Money{Microdollars: 2_000_000},
		},
	}))

	// Session 1: active early (09:00..09:30), clean termination.
	earlyStart := "2026-08-10T09:00:00Z"
	earlyEnd := "2026-08-10T09:30:00Z"
	insertSession(t, database, "sess-early-clean", "proj-a", func(s *Session) {
		s.Agent = "claude"
		s.StartedAt = &earlyStart
		s.EndedAt = &earlyEnd
		s.TerminationStatus = new("clean")
		s.UserMessageCount = 2
	})
	insertMessages(t, database,
		Message{
			SessionID: "sess-early-clean", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T09:15:00Z", Model: "hourly-filter-model",
			TokenUsage: []byte(`{"input_tokens":1000,"output_tokens":100}`),
		},
	)

	// Session 2: active later (14:00..14:30), unclean termination.
	lateStart := "2026-08-10T14:00:00Z"
	insertSession(t, database, "sess-late-open", "proj-a", func(s *Session) {
		s.Agent = "codex"
		s.StartedAt = &lateStart
		s.TerminationStatus = new("tool_call_pending")
		s.UserMessageCount = 2
	})
	insertMessages(t, database,
		Message{
			SessionID: "sess-late-open", Ordinal: 0, Role: "assistant",
			Timestamp: "2026-08-10T14:15:00Z", Model: "hourly-filter-model",
			TokenUsage: []byte(`{"input_tokens":2000,"output_tokens":300}`),
		},
	)

	// Explicitly warm journaled usage cache coverage before issuing token-kind
	// filters (active_since, termination) that rely on archive-only session columns.
	warmJournaledUsage(t, database, UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Breakdowns: true,
	})

	t.Run("active_since excludes earlier session on warm cache", func(t *testing.T) {
		f := UsageFilter{
			From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
			ActiveSince: "2026-08-10T12:00:00Z", Breakdowns: true,
		}
		daily, err := database.GetDailyUsage(t.Context(), f)
		require.NoError(t, err)
		hourly, err := database.GetHourlyUsage(t.Context(), f)
		require.NoError(t, err)
		require.Len(t, hourly.Hourly, 1)
		assert.Equal(t, "2026-08-10T14:00:00Z", hourly.Hourly[0].Start)
		assert.Equal(t, 2000, hourly.Totals.InputTokens)
		assertHourlyMatchesDaily(t, daily, hourly)
	})

	t.Run("termination=clean excludes open session on warm cache", func(t *testing.T) {
		f := UsageFilter{
			From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
			Termination: "clean", Breakdowns: true,
		}
		daily, err := database.GetDailyUsage(t.Context(), f)
		require.NoError(t, err)
		hourly, err := database.GetHourlyUsage(t.Context(), f)
		require.NoError(t, err)
		require.Len(t, hourly.Hourly, 1)
		assert.Equal(t, "2026-08-10T09:00:00Z", hourly.Hourly[0].Start)
		assert.Equal(t, 1000, hourly.Totals.InputTokens)
		assertHourlyMatchesDaily(t, daily, hourly)
	})
}

func TestGetHourlyUsageWarmReadUsesCacheWithoutExtracting(t *testing.T) {
	database := testDB(t)
	seedHourlyUsageArchive(t, database)
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Breakdowns: true}
	cache := warmJournaledUsage(t, database, filter)

	var extracted []usageSourceVersion
	cache.fill.observer.beforeExtract = func(versions []usageSourceVersion) {
		extracted = append(extracted, versions...)
	}

	got, err := database.GetHourlyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.NotEmpty(t, got.Hourly)
	assert.Empty(t, extracted, "warm hourly read must use cached facts without re-extracting from messages")
}
