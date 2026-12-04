//go:build fts5

package db

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/money"
	pricingpkg "go.kenn.io/agentsview/internal/pricing"
)

// Compare persisted totals with an independent GROUP BY, including dimensions
// and provenance counts. Removing either trigger breaks this invariant.
func assertUsageDayTotals(t *testing.T, cache *usageCache) {
	t.Helper()
	var columns []string
	for _, column := range usageDayTotalsColumns {
		if column.key || column.sum {
			columns = append(columns, column.name)
		}
	}
	query := fmt.Sprintf(`WITH expected AS (
        SELECT i.timezone_id AS timezone_id, r.local_date AS local_date, i.project AS project, i.baked_agent AS agent, i.machine AS machine, i.git_branch AS git_branch, i.is_automated AS is_automated, i.user_message_count AS user_message_count, r.reported_model AS reported_model, r.provider_id AS provider_id, r.rate_hash AS rate_hash, r.band_threshold AS band_threshold, COUNT(*) AS row_count, SUM(r.input_tokens) AS input_tokens, SUM(r.output_tokens) AS output_tokens, SUM(r.cache_creation_tokens) AS cache_creation_tokens, SUM(r.cache_read_tokens) AS cache_read_tokens, SUM(r.estimated_cost_microdollars) AS estimated_cost_microdollars, SUM(r.savings_microdollars) AS savings_microdollars, SUM(r.computed_request_count) AS computed_request_count, SUM(r.computed_aggregate_count) AS computed_aggregate_count, SUM(r.reported_count) AS reported_count, SUM(r.base_request_count) AS base_request_count
        FROM usage_daily_rollups r JOIN usage_rollup_installs i ON i.id=r.rollup_install_id
        WHERE i.has_authoritative=0 GROUP BY 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12
    ), missing AS (SELECT %[1]s FROM expected EXCEPT SELECT %[1]s FROM usage_day_totals),
    extra AS (SELECT %[1]s FROM usage_day_totals EXCEPT SELECT %[1]s FROM expected)
    SELECT (SELECT COUNT(*) FROM missing)+(SELECT COUNT(*) FROM extra)+(SELECT COUNT(*) FROM usage_day_totals WHERE row_count<=0)`, strings.Join(columns, ", "))
	var differences int
	require.NoError(t, cache.db.QueryRowContext(t.Context(), query).Scan(&differences))
	assert.Zero(t, differences)
}

func TestUsageDayTotalsNotificationDuringReadStaysJournaled(t *testing.T) {
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Breakdowns: true}
	cache := warmJournaledUsage(t, database, filter)
	captured, err := database.captureUsageSessions(t.Context(), []string{"session"})
	require.NoError(t, err)
	fills, err := cache.fill.Ensure(t.Context(), captured.Versions, 0)
	require.NoError(t, err)
	var reads []bool
	database.usageCache.usageWindowObserver.afterRead = func(journaled bool) {
		reads = append(reads, journaled)
	}
	installed := false
	filter.Progress = func(phase string) {
		if phase != "Reading cached daily totals" || installed {
			return
		}
		installed = true
		session, err := database.GetSession(t.Context(), "session")
		require.NoError(t, err)
		require.NotNil(t, session)
		session.Agent = "claude"
		require.NoError(t, database.UpsertSession(t.Context(), *session))
		// Resume a notification's captured facts after the archive metadata
		// changes, just before the foreground read verifies its snapshot.
		database.usageBackfillMu.Lock()
		database.usageBackfillEnabled = true
		database.usageBackfillMu.Unlock()
		database.refreshUsageRollups(t.Context(), cache, fills)
		database.usageBackfillMu.Lock()
		database.usageBackfillEnabled = false
		database.usageBackfillMu.Unlock()
		var agent string
		require.NoError(t, cache.db.QueryRowContext(t.Context(), `SELECT baked_agent FROM usage_rollup_installs WHERE session_id='session'`).Scan(&agent))
		require.Equal(t, "claude", agent)
	}
	got, err := database.getDailyUsageUncached(t.Context(), filter)
	require.NoError(t, err)
	require.True(t, installed)
	assert.Equal(t, []bool{true}, reads, "a notification conflict must retry without a full-window preparation")
	want, err := database.getDailyUsageLegacy(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, 100, got.Totals.InputTokens)
	assert.Equal(t, mustUsageJSON(t, want), mustUsageJSON(t, got))
}

// CheckUsageDayTotalsFiltersMatchLegacy checks private cache state for the external fixture test.
func CheckUsageDayTotalsFiltersMatchLegacy(t *testing.T, database *DB) {
	t.Helper()
	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []CursorUsageEvent{
		{OccurredAt: "2026-08-04T09:00:00Z", Model: "journal-model", InputTokens: 11, Charged: money.MustParseDollars("0.10"), DedupKey: "interactive"},
		{OccurredAt: "2026-08-04T10:00:00Z", Model: "journal-model", InputTokens: 23, Charged: money.MustParseDollars("0.20"), DedupKey: "headless", IsHeadless: true},
	}))
	filter := UsageFilter{From: "2026-08-03", To: "2026-08-10", Timezone: "UTC"}
	cache := warmJournaledUsage(t, database, filter)
	for _, tc := range usageDayTotalsFilterCases() {
		t.Run(tc.name, func(t *testing.T) {
			f := filter
			tc.change(&f)
			want, err := database.getDailyUsageLegacy(t.Context(), f)
			require.NoError(t, err)
			got, err := database.GetDailyUsage(t.Context(), f)
			require.NoError(t, err)
			assert.Equal(t, mustUsageJSON(t, want), mustUsageJSON(t, got))
			if f.Agent == "cursor" {
				wantInput := 11
				if f.AutomatedScope == "automated" {
					wantInput = 23
				}
				assert.Equal(t, wantInput, got.Totals.InputTokens)
			}
		})
	}
	assertUsageDayTotals(t, cache)
	prepared, err := database.prepareUsageWindow(t.Context(), filter, usageQueryKindDayTotals, true, true, nil)
	require.NoError(t, err)
	require.True(t, prepared.journaled)
	assert.Empty(t, prepared.snapshot.Sessions, "a warm totals read must skip archive window metadata")
	assert.Empty(t, prepared.snapshot.Versions)
	for _, tc := range []struct {
		filter UsageFilter
		owners []string
	}{
		{UsageFilter{From: "2026-08-05", To: "2026-08-05", Timezone: "UTC"}, nil},
		{UsageFilter{From: "2026-08-03", To: "2026-08-03", Timezone: "UTC", Agent: "codex"}, []string{"duplicate-a", "duplicate-b"}},
	} {
		prepared, err := database.prepareUsageWindow(t.Context(), tc.filter, usageQueryKindDayTotals, true, true, nil)
		require.NoError(t, err)
		conn, err := cache.db.Conn(t.Context())
		require.NoError(t, err)
		identity := usageTimezoneIdentityFor(prepared.snapshot.location, prepared.snapshot.Intervals)
		timezoneID, err := verifyPreparedUsageRollup(t.Context(), conn, identity.Key, prepared)
		require.NoError(t, err)
		_, err = readUsageDayTotals(t.Context(), conn, timezoneID, &prepared.snapshot, tc.filter)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		var owners []string
		for _, session := range prepared.snapshot.Sessions {
			owners = append(owners, session.ID)
		}
		assert.ElementsMatch(t, tc.owners, owners, "load window exception owners, leaving unrelated authoritative sessions unloaded")
	}
}

func TestUsageDayTotalsInstallDelete(t *testing.T) {
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	filter := UsageFilter{Timezone: "UTC", Breakdowns: true}
	cache := warmJournaledUsage(t, database, filter)
	assertUsageDayTotals(t, cache)
	_, err := cache.db.ExecContext(t.Context(), `DELETE FROM usage_rollup_installs WHERE session_id='session'`)
	require.NoError(t, err)
	assertUsageDayTotals(t, cache)
	got, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	want, err := database.getDailyUsageLegacy(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, mustUsageJSON(t, want), mustUsageJSON(t, got))
	assertUsageDayTotals(t, cache)
}

func TestUsageDayTotalsDeleteFirstPricingTimestamp(t *testing.T) {
	database := testDB(t)
	// Equal rates across adjacent periods share a hash. Both UTC dates fall
	// on one New York day, so deleting the first leaves its pricing timestamp.
	data := []byte(`[{"id":"test","name":"Test","api_pattern":"https://example.invalid","model_match":{"starts_with":"dated-"},
			"models":[{"id":"dated-model","match":{"equals":"dated-model"},"prices":[
				{"prices":{"input_mtok":1}},
				{"constraint":{"start_date":"2026-08-11"},"prices":{"input_mtok":1}},
				{"constraint":{"start_date":"2026-08-12"},"prices":{"input_mtok":2}}
			]}]}]`)
	prices, err := pricingpkg.ParseGenAIPrices(data)
	require.NoError(t, err)
	require.NoError(t, database.UpsertGenAIPricing(t.Context(), GenAIPricingDocument{
		Version: prices.Version(), Source: GenAIPricingSourceFetched, Data: data,
	}))
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "America/New_York", Breakdowns: true}
	insertSession(t, database, "first", "project-a", func(s *Session) { s.Agent = "codex"; s.StartedAt = new("2026-08-10T23:30:00Z") })
	require.NoError(t, database.InsertMessages(t.Context(), []Message{{SessionID: "first", Ordinal: 0, Role: "assistant", Timestamp: "2026-08-10T23:30:00Z", Model: "dated-model", TokenUsage: []byte(`{"input_tokens":100}`)}}))
	cache := warmJournaledUsage(t, database, filter)
	insertSession(t, database, "second", "project-a", func(s *Session) { s.Agent = "codex"; s.StartedAt = new("2026-08-11T01:30:00Z") })
	require.NoError(t, database.InsertMessages(t.Context(), []Message{{SessionID: "second", Ordinal: 0, Role: "assistant", Timestamp: "2026-08-11T01:30:00Z", Model: "dated-model", TokenUsage: []byte(`{"input_tokens":200}`)}}))
	_, err = database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	var hashes, timestamps int
	require.NoError(t, cache.db.QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT rate_hash), COUNT(DISTINCT pricing_timestamp) FROM usage_daily_rollups`).Scan(&hashes, &timestamps))
	require.Equal(t, 1, hashes, "both effective periods must contribute to the same totals key")
	require.Equal(t, 2, timestamps)
	var firstTimestamp string
	require.NoError(t, cache.db.QueryRowContext(t.Context(), `SELECT pricing_timestamp FROM usage_day_totals`).Scan(&firstTimestamp))
	require.Equal(t, "2026-08-10T23:30:00Z", firstTimestamp)

	require.NoError(t, database.DeleteSession(t.Context(), "first"))
	got, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	want, err := database.getDailyUsageLegacy(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, 200, got.Totals.InputTokens)
	assert.Equal(t, int64(200), got.Totals.TotalCost.Microdollars)
	assert.Equal(t, mustUsageJSON(t, want), mustUsageJSON(t, got))
	assertUsageDayTotals(t, cache)
}

func TestUsageDayTotalsHistoricalRateCollisionMatchesLegacy(t *testing.T) {
	for _, sameSession := range []bool{false, true} {
		name := "separate sessions"
		if sameSession {
			name = "same session"
		}
		t.Run(name, func(t *testing.T) {
			database := testDB(t)
			// A computed $1 base rate bills at $1.10, equal to the next
			// period's reported base rate. Both periods fall on one local day.
			data := []byte(`[{"id":"test","name":"Test","api_pattern":"https://example.invalid","model_match":{"starts_with":"dated-"},
				"models":[{"id":"dated-model","match":{"equals":"dated-model"},"prices":[
					{"prices":{"input_mtok":1}},
					{"constraint":{"start_date":"2026-08-11"},"prices":{"input_mtok":1.1}}
				]}]}]`)
			prices, err := pricingpkg.ParseGenAIPrices(data)
			require.NoError(t, err)
			require.NoError(t, database.UpsertGenAIPricing(t.Context(), GenAIPricingDocument{Version: prices.Version(), Source: GenAIPricingSourceFetched, Data: data}))
			insertSession(t, database, "computed", "project-a", func(s *Session) { s.Agent = "posit-assistant"; s.StartedAt = new("2026-08-10T23:30:00Z") })
			require.NoError(t, database.InsertMessages(t.Context(), []Message{{SessionID: "computed", Ordinal: 0, Role: "assistant", Timestamp: "2026-08-10T23:30:00Z", Model: "dated-model", ProviderID: "positai", TokenUsage: []byte(`{"input_tokens":1000000}`)}}))
			reportedSession := "computed"
			if !sameSession {
				reportedSession = "reported"
				insertSession(t, database, reportedSession, "project-a", func(s *Session) { s.Agent = "posit-assistant"; s.StartedAt = new("2026-08-11T01:30:00Z") })
			}
			cost := money.MustParseDollars("2")
			require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), reportedSession, []UsageEvent{{Source: "request", Model: "dated-model", ProviderID: "positai", InputTokens: 1_000_000, Cost: &cost, CostStatus: "exact", CostSource: "provider-reported", OccurredAt: "2026-08-11T01:30:00Z", DedupKey: "reported"}}))
			filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "America/New_York", Breakdowns: true}
			warmJournaledUsage(t, database, filter)
			got, err := database.GetDailyUsage(t.Context(), filter)
			require.NoError(t, err)
			want, err := database.getDailyUsageLegacy(t.Context(), filter)
			require.NoError(t, err)
			assert.Equal(t, 2_000_000, got.Totals.InputTokens)
			assert.Equal(t, money.MustParseDollars("3.1"), got.Totals.TotalCost)
			assert.Equal(t, mustUsageJSON(t, want), mustUsageJSON(t, got))
		})
	}
}

func mustUsageJSON(tb testing.TB, result DailyUsageResult) string {
	tb.Helper()
	raw, err := json.Marshal(result)
	require.NoError(tb, err)
	return string(raw)
}

func usageDayTotalsFilterCases() []struct {
	name   string
	change func(*UsageFilter)
} {
	return []struct {
		name   string
		change func(*UsageFilter)
	}{
		{"unfiltered", func(f *UsageFilter) {}},
		{"breakdowns", func(f *UsageFilter) { f.Breakdowns = true }},
		{"project", func(f *UsageFilter) { f.Project = "project-0" }},
		{"project labels", func(f *UsageFilter) { f.ProjectLabels = []string{"project-0", "project-1"} }},
		{"agent", func(f *UsageFilter) { f.Agent = "claude" }},
		{"cursor human model", func(f *UsageFilter) { f.Agent = "cursor"; f.Model = "journal-model"; f.AutomatedScope = "human" }},
		{"cursor automated model", func(f *UsageFilter) { f.Agent = "cursor"; f.Model = "journal-model"; f.AutomatedScope = "automated" }},
		{"exclude cursor", func(f *UsageFilter) { f.ExcludeAgent = "cursor" }},
		{"machine", func(f *UsageFilter) { f.Machine = "machine-1" }},
		{"branch", func(f *UsageFilter) { f.GitBranch = EncodeBranchFilterToken("project-0", "branch-0") }},
		{"model", func(f *UsageFilter) { f.Model = "journal-model" }},
		{"exclude project", func(f *UsageFilter) { f.ExcludeProject = "project-0" }},
		{"exclude labels", func(f *UsageFilter) { f.ExcludeProjectLabels = []string{"project-0"} }},
		{"exclude agent", func(f *UsageFilter) { f.ExcludeAgent = "claude" }},
		{"exclude model", func(f *UsageFilter) { f.ExcludeModel = "journal-model" }},
		{"human", func(f *UsageFilter) { f.AutomatedScope = "human" }},
		{"automated", func(f *UsageFilter) { f.AutomatedScope = "automated" }},
		{"exclude automated", func(f *UsageFilter) { f.ExcludeAutomated = true }},
		{"exclude one shot", func(f *UsageFilter) { f.ExcludeOneShot = true }},
		{"human multiple messages", func(f *UsageFilter) { f.ExcludeOneShot = true; f.AutomatedScope = "human" }},
		{"minimum messages", func(f *UsageFilter) { f.MinUserMessages = 3 }},
		{"skip counts", func(f *UsageFilter) { f.SkipSessionCounts = true }},
		{"all history", func(f *UsageFilter) { f.From = ""; f.To = "" }},
		{"active since", func(f *UsageFilter) { f.ActiveSince = "2026-08-06T00:00:00Z" }},
	}
}

func TestUsageDayTotalsPartialCatchesUp(t *testing.T) {
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Breakdowns: true}
	warmJournaledUsage(t, database, filter)
	filter.Partial = true
	warm, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.False(t, warm.CatchingUp)
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{SessionID: "session", Ordinal: 0, Role: "assistant", Model: "journal-model", Timestamp: "2026-08-10T23:30:00Z", TokenUsage: []byte(`{"input_tokens":900}`)}}))
	partial, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.True(t, partial.CatchingUp)
	assert.Equal(t, warm.Totals, partial.Totals)
	filter.Partial = false
	exact, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.False(t, exact.CatchingUp)
	assert.Equal(t, 900, exact.Totals.InputTokens)
	filter.Partial = true
	current, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.False(t, current.CatchingUp)
	assert.Equal(t, exact.Totals, current.Totals)
}

func TestUsageDayTotalsPartialCursorGap(t *testing.T) {
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	filter := UsageFilter{From: "2026-08-03", To: "2026-08-10", Timezone: "UTC", Partial: true}
	warmJournaledUsage(t, database, filter)
	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []CursorUsageEvent{{OccurredAt: "2026-08-04T09:00:00Z", Model: "journal-model", InputTokens: 11, Charged: money.MustParseDollars("0.10"), DedupKey: "interactive"}}))
	partial, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.True(t, partial.CatchingUp)
	filter.Partial = false
	exact, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, partial.Totals.InputTokens+11, exact.Totals.InputTokens)
}

func TestUsageDayTotalsPartialLostInstall(t *testing.T) {
	database := testDB(t)
	for _, id := range []string{"session", "second", "third"} {
		seedJournaledUsage(t, database, id)
	}
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Partial: true}
	cache := warmJournaledUsage(t, database, filter)
	_, err := cache.db.ExecContext(t.Context(), `DELETE FROM usage_rollup_installs WHERE session_id IN ('session', 'second', 'third')`)
	require.NoError(t, err)
	identity := usageTimezoneIdentityFor(filter.Location(), nil)
	_, lost, _, err := cache.captureUsageZoneWindow(t.Context(), identity, filter, usageQueryKindDayTotals, true)
	require.NoError(t, err)
	require.Len(t, lost, 1)
	partial, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.True(t, partial.CatchingUp)
	assert.Zero(t, partial.Totals.InputTokens)
	filter.Partial = false
	exact, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, 300, exact.Totals.InputTokens)
}

func TestUsageDayTotalsPartialFallsBack(t *testing.T) {
	for _, name := range []string{"uncovered timezone", "changed pricing"} {
		t.Run(name, func(t *testing.T) {
			database := testDB(t)
			seedJournaledUsage(t, database, "session")
			filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Partial: true}
			warmJournaledUsage(t, database, filter)
			require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{SessionID: "session", Ordinal: 0, Role: "assistant", Model: "journal-model", Timestamp: "2026-08-10T23:30:00Z", TokenUsage: []byte(`{"input_tokens":900}`)}}))
			if name == "uncovered timezone" {
				filter.Timezone = "America/New_York"
			} else {
				require.NoError(t, database.UpsertModelPricing([]ModelPricing{{ModelPattern: "journal-model", InputPerMTok: money.Money{Microdollars: 2_000_000}}}))
			}
			result, err := database.GetDailyUsage(t.Context(), filter)
			require.NoError(t, err)
			assert.False(t, result.CatchingUp)
			assert.Equal(t, 900, result.Totals.InputTokens)
		})
	}
}

func TestUsageDayTotalsPartialFilters(t *testing.T) {
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Project: "project", Model: "journal-model", Breakdowns: true, Partial: true}
	warmJournaledUsage(t, database, filter)
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{SessionID: "session", Ordinal: 0, Role: "assistant", Model: "journal-model", Timestamp: "2026-08-10T23:30:00Z", TokenUsage: []byte(`{"input_tokens":900}`)}}))
	result, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.True(t, result.CatchingUp)
	assert.Equal(t, 100, result.Totals.InputTokens)
	filter.Model = "other-model"
	result, err = database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.True(t, result.CatchingUp)
	assert.Zero(t, result.Totals.InputTokens)
}

func TestUsageDayTotalsPartialConcurrentInstall(t *testing.T) {
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Partial: true}
	warmJournaledUsage(t, database, filter)
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []Message{{SessionID: "session", Ordinal: 0, Role: "assistant", Model: "journal-model", Timestamp: "2026-08-10T23:30:00Z", TokenUsage: []byte(`{"input_tokens":900}`)}}))
	preparations := 0
	database.usageCache.usageWindowObserver.beforePrepare = func(context.Context) { preparations++ }
	installed := false
	filter.Progress = func(phase string) {
		if phase != "Reading cached daily totals" || installed {
			return
		}
		installed = true
		exactFilter := filter
		exactFilter.Partial, exactFilter.Progress = false, nil
		exact, err := database.GetDailyUsage(t.Context(), exactFilter)
		require.NoError(t, err)
		assert.Equal(t, 900, exact.Totals.InputTokens)
	}
	partial, err := database.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.True(t, installed)
	assert.True(t, partial.CatchingUp)
	assert.Equal(t, 900, partial.Totals.InputTokens)
	assert.Equal(t, 2, preparations)
}
