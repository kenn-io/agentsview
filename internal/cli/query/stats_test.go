package query

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"go.kenn.io/agentsview/internal/db/analyticsdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
)

// renderStatsHuman renders stats through printStatsHuman and returns the
// captured output, asserting the render itself does not error.
func renderStatsHuman(t *testing.T, stats *analyticsdb.SessionStats) string {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, printStatsHuman(&buf, stats), "printStatsHuman")
	return buf.String()
}

// assertContainsAll asserts every want substring is present in out.
func assertContainsAll(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		assert.Contains(t, out, w, "missing %q in output", w)
	}
}

// assertContainsNone asserts none of the banned substrings appear in out.
func assertContainsNone(t *testing.T, out string, banned ...string) {
	t.Helper()
	for _, b := range banned {
		assert.NotContains(t, out, b, "unexpected %q in output", b)
	}
}

// runDefaultStatsJSON runs the `report stats --format json` CLI path over the
// golden fixture window and returns the raw JSON output. Callers
// unmarshal into whichever shape they need.
func runDefaultStatsJSON(t *testing.T) string {
	t.Helper()
	daemontest.RegisterSQLiteDaemonRuntime(t, os.Getenv("AGENTSVIEW_DATA_DIR"))
	out, err := clitest.ExecuteCommand(newRootCommand(),
		"report", "stats",
		"--format", "json",
		"--since", "2026-04-01",
		"--until", "2026-04-15",
		"--timezone", "UTC",
	)
	require.NoError(t, err, "stats output:\n%s", out)
	return out
}

// TestPrintStatsHuman_Populated exercises the happy path with
// every optional section present. It does not pin exact text — the
// golden-file test in Task 20 owns that — but it guards the sections
// and nil-pointer branches that are hardest to eyeball in the stub.
func TestPrintStatsHuman_Populated(t *testing.T) {
	t.Parallel()
	prsOpened := 12
	prsMerged := 9
	stats := &analyticsdb.SessionStats{
		SchemaVersion: 1,
		Window: analyticsdb.StatsWindow{
			Since: "2026-03-21T00:00:00Z",
			Until: "2026-04-18T00:00:00Z",
			Days:  28,
		},
		Filters: analyticsdb.StatsFilters{
			Agent:            "all",
			ProjectsExcluded: []string{},
			Timezone:         "America/New_York",
		},
		Totals: analyticsdb.StatsTotals{
			SessionsAll:        11905,
			SessionsHuman:      322,
			SessionsAutomation: 11583,
			MessagesTotal:      109324,
			UserMessagesTotal:  3012,
		},
		Archetypes: analyticsdb.StatsArchetypes{
			Automation:   11583,
			Quick:        125,
			Standard:     101,
			Deep:         79,
			Marathon:     17,
			Primary:      "automation",
			PrimaryHuman: "quick",
		},
		Distributions: analyticsdb.StatsDistributions{
			DurationMinutes: analyticsdb.ScopedDistributionPair{
				ScopeAll:   analyticsdb.ScopedDistribution{Mean: 14.7},
				ScopeHuman: analyticsdb.ScopedDistribution{Mean: 22.0},
			},
			UserMessages: analyticsdb.ScopedDistributionPair{
				ScopeAll:   analyticsdb.ScopedDistribution{Mean: 11.2},
				ScopeHuman: analyticsdb.ScopedDistribution{Mean: 7.2},
			},
			PeakContextTokens: analyticsdb.PeakContextDistribution{
				ScopeAll:  analyticsdb.ScopedDistribution{Mean: 48000},
				NullCount: 0,
			},
			ToolsPerTurn: analyticsdb.ScopedDistributionPair{
				ScopeAll: analyticsdb.ScopedDistribution{Mean: 2.3},
			},
		},
		Velocity: analyticsdb.StatsVelocity{
			TurnCycleSeconds: analyticsdb.StatsPercentiles{
				P50: 20, P90: 90, Mean: 45,
			},
			FirstResponseSeconds: analyticsdb.StatsPercentiles{
				P50: 5, P90: 15, Mean: 8,
			},
			MessagesPerActiveHour: 120.0,
		},
		ToolMix: analyticsdb.StatsToolMix{
			ByCategory: map[string]int{
				"Bash": 1234, "Edit": 876, "Read": 543,
				"Grep": 321, "Glob": 210, "Write": 50,
			},
			TotalCalls: 3234,
		},
		ModelMix: analyticsdb.StatsModelMix{
			ByTokens: map[string]int64{
				"claude-opus-4-7":   5600000,
				"claude-sonnet-4-6": 1200000,
			},
		},
		AgentPortfolio: analyticsdb.StatsAgentPortfolio{
			BySessions: map[string]int{"claude": 11905, "codex": 234},
			ByTokens:   map[string]int64{"claude": 6800000, "codex": 120000},
			ByMessages: map[string]int{"claude": 109000, "codex": 2100},
			Primary:    "claude",
		},
		CacheEconomics: &analyticsdb.StatsCacheEconomics{
			CacheHitRatio: analyticsdb.CacheHitRatioDistribution{
				Overall: 0.78,
			},
			DollarsSavedVsUncached: money.MustParseDollars("88.54"),
			DollarsSpent:           money.MustParseDollars("42.13"),
		},
		Adoption: &analyticsdb.StatsAdoption{
			ClaudeOnly:          true,
			PlanModeRate:        0.12,
			SubagentsPerSession: 0.3,
			DistinctSkills:      8,
		},
		Temporal: analyticsdb.StatsTemporal{
			HourlyUTC: []analyticsdb.TemporalHourlyUTCEntry{
				{TS: "2026-04-01T00:00:00Z", Sessions: 3, UserMessages: 12},
				{TS: "2026-04-01T01:00:00Z", Sessions: 2, UserMessages: 8},
			},
			ReporterTimezone: "America/New_York",
		},
		OutcomeStats: &analyticsdb.StatsOutcomeStats{
			ReposActive:  3,
			Commits:      84,
			LOCAdded:     5421,
			LOCRemoved:   1823,
			FilesChanged: 127,
			PRsOpened:    &prsOpened,
			PRsMerged:    &prsMerged,
		},
		Outcomes: &analyticsdb.StatsOutcomes{
			Success:               280,
			Failure:               14,
			Unknown:               28,
			GradeDistribution:     map[string]int{"A": 120, "B": 95, "C": 52, "D": 13, "F": 0},
			ToolRetryRate:         0.064,
			CompactionsPerSession: 0.1,
			AvgEditChurn:          1.2,
		},
		CodeAttribution: &analyticsdb.CodeAttribution{
			Sources: []analyticsdb.CodeAttributionSource{
				{
					Provider: "cursor",
					Scope:    "machine_local",
					Status:   "available",
					Metrics: &analyticsdb.CursorAttributionMetrics{
						ScoredCommits:        2,
						LinesAdded:           30,
						LinesDeleted:         12,
						TabLinesAdded:        8,
						TabLinesDeleted:      2,
						ComposerLinesAdded:   3,
						ComposerLinesDeleted: 1,
						HumanLinesAdded:      19,
						HumanLinesDeleted:    9,
						BlankLinesAdded:      4,
						BlankLinesDeleted:    0,
						AIAuthoredPct:        11.0 / 30.0,
						ConversationCounts: []analyticsdb.CursorConversationCount{
							{Model: "claude-3.5-sonnet", Mode: "composer", Count: 2},
							{Model: "claude-3.5-sonnet", Mode: "tab", Count: 1},
						},
					},
				},
			},
		},
		GeneratedAt: "2026-04-18T00:00:00Z",
	}

	out := renderStatsHuman(t, stats)
	require.GreaterOrEqual(t, len(out), 200,
		"output suspiciously short (%d bytes):\n%s", len(out), out)

	// Guard every major section header so accidental drops are caught.
	assertContainsAll(t, out,
		"Session window:",
		"Totals",
		"Archetypes",
		"Session shape",
		"Velocity",
		"Tool mix",
		"Model mix",
		"Agent portfolio",
		"Cache economics",
		"Adoption",
		"Temporal",
		"Outcome stats",
		"Outcomes",
		"Code attribution",
	)

	// Thousands separators must be applied to large counts.
	assert.Contains(t, out, "11,905",
		"expected thousands separator for 11,905")
	assert.Contains(t, out, "claude-3.5-sonnet / composer",
		"expected cursor conversation row")
}

// TestPrintStatsHuman_Empty guards the zero-session short
// circuit: no optional sections, just the header + "no sessions".
func TestPrintStatsHuman_Empty(t *testing.T) {
	t.Parallel()
	stats := &analyticsdb.SessionStats{
		SchemaVersion: 1,
		Window: analyticsdb.StatsWindow{
			Since: "2026-04-11T00:00:00Z",
			Until: "2026-04-18T00:00:00Z",
			Days:  7,
		},
		Filters: analyticsdb.StatsFilters{
			Agent:            "all",
			ProjectsExcluded: []string{},
			Timezone:         "UTC",
		},
	}

	out := renderStatsHuman(t, stats)
	assert.Contains(t, out, "no sessions",
		"expected zero-session placeholder in output")
	// No optional section headers should appear.
	assertContainsNone(t, out,
		"Archetypes", "Velocity", "Cache economics", "Outcomes",
		"Code attribution")
}

// TestFmtInt64 covers the thousands-separator helper.
func TestFmtInt64(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{5, "5"},
		{999, "999"},
		{1000, "1,000"},
		{12345, "12,345"},
		{123456, "123,456"},
		{1234567, "1,234,567"},
		{-1234, "-1,234"},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, fmtInt64(c.in),
			"fmtInt64(%d)", c.in)
	}
}

func TestStatsCommandUsesDiscoveredDaemon(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)

	var gotQuery url.Values
	ts := runtimetest.DaemonRouteTestServer(t, map[string]http.HandlerFunc{
		"/api/v1/session-stats": func(w http.ResponseWriter, r *http.Request) {
			gotQuery = r.URL.Query()
			clitest.WriteJSONResponse(w, `{
				"schema_version": 2,
				"window": {
					"since": "2026-04-01T00:00:00Z",
					"until": "2026-04-15T00:00:00Z",
					"days": 14
				},
				"filters": {
					"agent": "codex",
					"projects_excluded": [],
					"timezone": "UTC"
				},
				"totals": {"sessions_all": 5}
			}`)
		},
	})
	runtimetest.RegisterSyncRouteTestRuntime(t, dataDir, ts.URL)

	out, err := clitest.ExecuteCommand(newRootCommand(),
		"report", "stats",
		"--format", "json",
		"--since", "2026-04-01",
		"--until", "2026-04-15",
		"--agent", "codex",
		"--timezone", "UTC",
	)

	require.NoError(t, err, "stats output:\n%s", out)
	assert.Equal(t, "2026-04-01", gotQuery.Get("since"))
	assert.Equal(t, "2026-04-15", gotQuery.Get("until"))
	assert.Equal(t, "codex", gotQuery.Get("agent"))
	assert.Equal(t, "UTC", gotQuery.Get("timezone"))

	var got analyticsdb.SessionStats
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, 5, got.Totals.SessionsAll)
}

func TestStatsCommandValidatesTimezoneBeforeTransport(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)

	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(ts.Close)
	runtimetest.RegisterTestRuntime(t, dataDir, ts.URL, false)

	out, err := clitest.ExecuteCommand(newRootCommand(),
		"report", "stats",
		"--format", "json",
		"--timezone", "Fake/Zone",
	)

	require.Error(t, err, "stats output:\n%s", out)
	assert.Contains(t, err.Error(), "invalid --timezone")
	assert.Zero(t, requests.Load(), "invalid timezone must be rejected before transport, including /api/ping")
}

func TestStatsCommandUsesReadOnlyDaemon(t *testing.T) {
	dataDir := clitest.SetupGoldenStatsDataDir(t)

	var called bool
	ts := runtimetest.DaemonRouteTestServer(t, map[string]http.HandlerFunc{
		"/api/v1/session-stats": func(w http.ResponseWriter, r *http.Request) {
			called = true
			http.Error(w, "pg session stats unavailable", http.StatusNotImplemented)
		},
	})
	runtimetest.RegisterTestRuntime(t, dataDir, ts.URL, true)

	out, err := clitest.ExecuteCommand(newRootCommand(),
		"report", "stats",
		"--format", "json",
		"--since", "2026-04-01",
		"--until", "2026-04-15",
		"--timezone", "UTC",
	)

	require.ErrorIs(t, err, db.ErrReadOnly, "stats output:\n%s", out)
	assert.True(t, called, "stats should use the discovered read-only daemon")
}

// TestStatsGolden is the end-to-end guard for the v1 JSON schema: it
// seeds a deterministic fixture DB, runs the full `stats --format
// json` CLI path through the root command, and compares the parsed
// output to testdata/stats_golden.json.
//
// Determinism comes from four levers:
//  1. Absolute --since/--until dates so windowBounds never reads
//     time.Now for the window boundary.
//  2. --timezone=UTC so Temporal.ReporterTimezone is a fixed string
//     independent of the host's TZ env.
//  3. Session and message timestamps are absolute RFC3339 strings
//     inside that window, so temporal.hourly_utc keys are stable.
//  4. GeneratedAt is stripped from both sides before comparison
//     because GetSessionStats stamps it from time.Now().
//
// Regenerate after an intentional change with:
//
//	go test ./internal/cli/query -run TestStatsGolden -update
func TestStatsGolden(t *testing.T) {
	clitest.SetupGoldenStatsDataDir(t)

	out := runDefaultStatsJSON(t)

	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got),
		"unmarshal stats output, output:\n%s", out)
	delete(got, "generated_at")

	goldenPath := filepath.Join(
		"testdata", "stats_golden.json",
	)
	if *clitest.UpdateGolden {
		buf, err := json.Marshal(got, jsontext.WithIndent("  "))
		require.NoError(t, err, "marshal golden")
		buf = append(buf, '\n')
		require.NoError(t, os.MkdirAll(
			filepath.Dir(goldenPath), 0o755,
		), "mkdir testdata")
		require.NoError(t, os.WriteFile(
			goldenPath, buf, 0o644,
		), "write golden")
		t.Logf("rewrote %s (%d bytes)", goldenPath, len(buf))
		return
	}

	raw, err := os.ReadFile(goldenPath)
	require.NoError(t, err, "read golden (run with -update to generate)")
	var want map[string]any
	require.NoError(t, json.Unmarshal(raw, &want), "unmarshal golden")
	delete(want, "generated_at")

	if !assert.Equal(t, want, got) {
		gotBuf, err := json.Marshal(got, jsontext.WithIndent("  "))
		require.NoError(t, err)
		wantBuf, err := json.Marshal(want, jsontext.WithIndent("  "))
		require.NoError(t, err)
		require.FailNowf(t, "stats JSON mismatch", "regenerate with `go test ./internal/cli/query -run TestStatsGolden -update` if intentional.\n--- got ---\n%s\n--- want ---\n%s", gotBuf, wantBuf)
	}
}

func TestStatsReadOnlyOpenAppliesCustomPricing(t *testing.T) {
	dataDir := clitest.SetupGoldenStatsDataDir(t)
	clitest.WriteCustomModelPricingConfig(t, dataDir)

	out := runDefaultStatsJSON(t)
	var got analyticsdb.SessionStats
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.NotNil(t, got.CacheEconomics)
	assert.Greater(t, got.CacheEconomics.DollarsSpent.Microdollars,
		int64(600_000_000),
		"custom pricing should be applied to the read-only stats DB handle")
}

// TestStatsHumanNamesSkippedRepos pins that the command tells the reader when
// the totals are short. A failed PR lookup leaves commit counts intact, and
// multiline errors must stay indented within the affected repository's entry.
func TestStatsHumanNamesSkippedRepos(t *testing.T) {
	t.Parallel()
	prsOpened := 25
	out := renderStatsHuman(t, &analyticsdb.SessionStats{
		Totals: analyticsdb.StatsTotals{SessionsAll: 1},
		OutcomeStats: &analyticsdb.StatsOutcomeStats{
			ReposActive: 2,
			Commits:     84,
			PRsOpened:   &prsOpened,
			Skipped: []analyticsdb.StatsOutcomeSkippedRepo{
				{Repo: "/repos/first", Op: "pr", Reason: "no git remotes found"},
				{Repo: "/repos/second", Op: "log", Reason: "git log in /repos/second: exit status 128:\nfatal: repository unavailable\ncheck repository permissions"},
			},
		},
	})

	assert.Contains(t, out, "Incomplete:")
	assert.Contains(t, out, "/repos/first (pr): no git remotes found")
	assert.Contains(t, out, "    /repos/second (log): git log in /repos/second: exit status 128:\n      fatal: repository unavailable\n      check repository permissions\n")
}

// TestStatsHumanSilentWhenNothingSkipped pins that the new lines appear only
// when something really was missed.
func TestStatsHumanSilentWhenNothingSkipped(t *testing.T) {
	t.Parallel()
	out := renderStatsHuman(t, &analyticsdb.SessionStats{
		Totals:       analyticsdb.StatsTotals{SessionsAll: 1},
		OutcomeStats: &analyticsdb.StatsOutcomeStats{ReposActive: 2, Commits: 84},
	})
	assert.NotContains(t, out, "Incomplete:")
}
