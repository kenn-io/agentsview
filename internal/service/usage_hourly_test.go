//go:build fts5

package service_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

func TestBuildHourlyUsageFilterValidation(t *testing.T) {
	t.Parallel()

	t.Run("defaults omitted bounds to today in timezone", func(t *testing.T) {
		t.Parallel()
		loc, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		wantToday := time.Now().In(loc).Format(time.DateOnly)
		f, err := service.BuildHourlyUsageFilter(service.UsageRequest{Timezone: "America/New_York"}, service.ModelGroups{})
		require.NoError(t, err)
		assert.Equal(t, wantToday, f.From)
		assert.Equal(t, wantToday, f.To)
		assert.Equal(t, "America/New_York", f.Timezone)
	})

	t.Run("single bound fills its peer", func(t *testing.T) {
		t.Parallel()
		f, err := service.BuildHourlyUsageFilter(service.UsageRequest{From: "2026-08-10"}, service.ModelGroups{})
		require.NoError(t, err)
		assert.Equal(t, "2026-08-10", f.From)
		assert.Equal(t, "2026-08-10", f.To)

		f, err = service.BuildHourlyUsageFilter(service.UsageRequest{To: "2026-08-12"}, service.ModelGroups{})
		require.NoError(t, err)
		assert.Equal(t, "2026-08-12", f.From)
		assert.Equal(t, "2026-08-12", f.To)
	})

	t.Run("31 days allowed and 32 days rejected", func(t *testing.T) {
		t.Parallel()
		_, err := service.BuildHourlyUsageFilter(service.UsageRequest{From: "2026-08-01", To: "2026-08-31"}, service.ModelGroups{})
		require.NoError(t, err)

		_, err = service.BuildHourlyUsageFilter(service.UsageRequest{From: "2026-08-01", To: "2026-09-01"}, service.ModelGroups{})
		var inputErr *service.UsageInputError
		require.ErrorAs(t, err, &inputErr)
		assert.Contains(t, inputErr.Error(), "31 days")
	})
}

func TestHTTPBackend_UsageHourly_RoundtripAndVersionGate(t *testing.T) {
	t.Parallel()
	env := newHTTPBackendEnv(t)
	ctx := t.Context()

	require.NoError(t, env.DB.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern:  "http-hourly-model",
			InputPerMTok:  money.Money{Microdollars: 2_000_000},
			OutputPerMTok: money.Money{Microdollars: 10_000_000},
		},
	}))
	s1Start := "2024-06-01T10:00:00Z"
	s2Start := "2024-06-01T11:00:00Z"
	require.NoError(t, env.DB.UpsertSession(ctx, db.Session{
		ID: "http-hr-claude", Project: "proj-a", Machine: "local",
		Agent: "claude", StartedAt: &s1Start, UserMessageCount: 2, MessageCount: 2,
	}))
	require.NoError(t, env.DB.UpsertSession(ctx, db.Session{
		ID: "http-hr-codex", Project: "proj-a", Machine: "local",
		Agent: "codex", StartedAt: &s2Start, UserMessageCount: 2, MessageCount: 1,
	}))
	require.NoError(t, env.DB.InsertMessages(ctx, []db.Message{
		{
			SessionID: "http-hr-claude", Ordinal: 0, Role: "assistant",
			Timestamp: "2024-06-01T10:15:00Z", Model: "http-hourly-model",
			TokenUsage: []byte(`{"input_tokens":1000,"output_tokens":200}`),
		},
		{
			SessionID: "http-hr-claude", Ordinal: 1, Role: "assistant",
			Timestamp: "2024-06-01T11:10:00Z", Model: "http-hourly-model",
			TokenUsage: []byte(`{"input_tokens":500,"output_tokens":100}`),
		},
		{
			SessionID: "http-hr-codex", Ordinal: 0, Role: "assistant",
			Timestamp: "2024-06-01T11:25:00Z", Model: "http-hourly-model",
			TokenUsage: []byte(`{"input_tokens":2000,"output_tokens":300}`),
		},
	}))

	svc := env.Backend("", false)

	res, err := svc.UsageHourly(ctx, service.UsageRequest{
		From: "2024-06-01", To: "2024-06-03", Timezone: "UTC",
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, "2024-06-01", res.From)
	assert.Equal(t, "2024-06-03", res.To)
	assert.Equal(t, "UTC", res.Timezone)

	// Independent expectations:
	// Hour 10:00 (claude): 1000*2 + 200*10 = 4,000 microdollars.
	// Hour 11:00 (claude: 500*2 + 100*10 = 2,000; codex: 2000*2 + 300*10 = 7,000) = 9,000 microdollars.
	// Totals: 3500 input, 600 output, 13,000 microdollars.
	assert.Equal(t, 3500, res.Totals.InputTokens)
	assert.Equal(t, 600, res.Totals.OutputTokens)
	assert.Equal(t, int64(13_000), res.Totals.TotalCost.Microdollars)

	require.Len(t, res.Hourly, 2)
	h0 := res.Hourly[0]
	assert.Equal(t, "2024-06-01T10:00:00Z", h0.Start)
	assert.Equal(t, "2024-06-01T11:00:00Z", h0.End)
	assert.Equal(t, "2024-06-01", h0.Date)
	assert.Equal(t, 1000, h0.InputTokens)
	assert.Equal(t, 200, h0.OutputTokens)
	assert.Equal(t, int64(4_000), h0.TotalCost.Microdollars)
	require.Len(t, h0.AgentBreakdowns, 1)
	assert.Equal(t, "claude", h0.AgentBreakdowns[0].Agent)
	assert.Equal(t, int64(4_000), h0.AgentBreakdowns[0].Cost.Microdollars)

	h1 := res.Hourly[1]
	assert.Equal(t, "2024-06-01T11:00:00Z", h1.Start)
	assert.Equal(t, "2024-06-01T12:00:00Z", h1.End)
	assert.Equal(t, "2024-06-01", h1.Date)
	assert.Equal(t, 2500, h1.InputTokens)
	assert.Equal(t, 400, h1.OutputTokens)
	assert.Equal(t, int64(9_000), h1.TotalCost.Microdollars)
	require.Len(t, h1.AgentBreakdowns, 2)
	byAgent := make(map[string]usagedb.AgentBreakdown, len(h1.AgentBreakdowns))
	for _, ab := range h1.AgentBreakdowns {
		byAgent[ab.Agent] = ab
	}
	assert.Equal(t, int64(2_000), byAgent["claude"].Cost.Microdollars)
	assert.Equal(t, 500, byAgent["claude"].InputTokens)
	assert.Equal(t, int64(7_000), byAgent["codex"].Cost.Microdollars)
	assert.Equal(t, 2000, byAgent["codex"].InputTokens)

	// Independent range-wide per-agent summaries:
	// claude: 1500 input, 300 output, 6,000 microdollars; codex: 2000 input, 300 output, 7,000 microdollars.
	require.Len(t, res.AgentTotals, 2)
	totalsByAgent := make(map[string]service.AgentTotal, len(res.AgentTotals))
	for _, at := range res.AgentTotals {
		totalsByAgent[at.Agent] = at
	}
	assert.Equal(t, service.AgentTotal{
		Agent: "claude", InputTokens: 1500, OutputTokens: 300,
		Cost: money.Money{Microdollars: 6_000},
	}, totalsByAgent["claude"])
	assert.Equal(t, service.AgentTotal{
		Agent: "codex", InputTokens: 2000, OutputTokens: 300,
		Cost: money.Money{Microdollars: 7_000},
	}, totalsByAgent["codex"])

	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	older := servicehttp.NewHTTPBackendForServer(srv.URL, "", servicehttp.HTTPServerCapabilities{
		APIVersion: service.UsageHourlyAPIVersion - 1,
	})
	_, err = older.UsageHourly(ctx, service.UsageRequest{From: "2024-06-01", To: "2024-06-01"})
	require.ErrorContains(t, err, "does not support hourly usage")
	assert.Zero(t, requests)
}
