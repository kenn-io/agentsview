package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/server"
	agentsync "go.kenn.io/agentsview/internal/sync"
)

func TestUsageCommandsDeferStartupSync(t *testing.T) {
	for _, command := range []string{"daily", "statusline", "session usage", "token-use"} {
		t.Run(command, func(t *testing.T) {
			clitest.NewAgentDataDir(t)
			var ts *httptest.Server
			if command == "daily" || command == "statusline" {
				ts = runtimetest.SessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
					if command == "daily" {
						clitest.WriteUsageStreamResponse(t, w, r, clitest.SampleDailyUsageJSON)
					} else {
						clitest.WriteJSONResponse(w, clitest.SampleDailyUsageJSON)
					}
				})
			} else {
				ts, _ = clitest.NewRemoteUsageServer(t, clitest.RemoteUsageSpec{CanonicalID: "codex:session-a"})
			}
			started := false
			daemontest.StubStartBackgroundServeForTransport(t, func(ctx context.Context, cfg *config.Config, _ time.Duration, _ bool) (*runtimestate.DaemonRuntime, error) {
				started = true
				if command == "statusline" {
					_, ok := ctx.Deadline()
					assert.True(t, ok, "prompt refresh must have a deadline")
				}
				assert.True(t, cfg.SkipInitialSync)
				assert.False(t, cfg.NoSync)
				return runtimetest.DaemonRuntimeFromTestURL(t, ts.URL), nil
			})
			clitest.CaptureStdout(t, func() {
				switch command {
				case "daily":
					runUsageDaily(t.Context(), UsageDailyConfig{JSON: true, Timezone: "UTC"})
				case "statusline":
					runUsageStatusline(t.Context(), UsageStatuslineConfig{JSON: true})
				case "session usage":
					cmd := sessionUsageCommand(t, "session", "usage", "codex:session-a")
					_, _, err := sessionUsageDataForCommand(cmd, "codex:session-a")
					require.NoError(t, err)
				case "token-use":
					_, _, err := sessionUsageData(t.Context(), "codex:session-a")
					require.NoError(t, err)
				}
			})
			assert.True(t, started, "exercise daemon startup rather than an existing daemon")
		})
	}
}

func TestStatuslineReturnsSavedTotalsDuringStartupSync(t *testing.T) {
	clitest.NewAgentDataDir(t)
	cfg, err := config.LoadMinimalFor(config.ScopeLocal)
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	loc, err := time.LoadLocation(cli.LocalTimezone())
	require.NoError(t, err)
	today := time.Now().In(loc)
	noon := time.Date(today.Year(), today.Month(), today.Day(), 12, 0, 0, 0, loc).UTC().Format(time.RFC3339)
	clitest.SeedGoldenExportSession(t, database, clitest.GoldenExportSessionSpec{
		ID: "saved", Project: "project-a", Agent: "claude", Model: "model-a",
		StartedAt: noon, EndedAt: noon, CostUSD: dbtest.Ptr(money.MustParseDollars("0.42")),
	})
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{DeferStartupMaintenance: true})
	t.Cleanup(engine.Close)
	ingestion := newDaemonIngestionDeferred(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
	t.Cleanup(ingestion.Stop)
	ts := serveIngestionArchive(t, cfg, database, engine, ingestion)
	held, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		_ = engine.RunExclusive(func() error { close(held); <-release; return nil })
	}()
	<-held
	defer func() { close(release); <-finished }()
	daemontest.StubStartBackgroundServeForTransport(t, func(_ context.Context, _ *config.Config, _ time.Duration, _ bool) (*runtimestate.DaemonRuntime, error) {
		return runtimetest.DaemonRuntimeFromTestURL(t, ts.URL), nil
	})
	var output bytes.Buffer
	err = runUsageStatusline(t.Context(), UsageStatuslineConfig{JSON: true, OutputWriter: &output})
	require.NoError(t, err)
	var report usageStatuslineReport
	require.NoError(t, json.Unmarshal(output.Bytes(), &report))
	assert.Equal(t, money.MustParseDollars("0.42"), report.Cost)
	assert.False(t, engine.StartupReconciled())
}

func TestDailyUsageDefersReconciliationUntilFreshQuery(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: cfg.AgentDirs, Machine: cfg.InstallationID,
		DeferStartupMaintenance: true,
	})
	t.Cleanup(engine.Close)
	ts := httptest.NewUnstartedServer(nil)
	cfg.Host, cfg.Port = "127.0.0.1", ts.Listener.Addr().(*net.TCPAddr).Port
	srv := server.New(cfg, database, engine)
	ts.Config.Handler = srv.Handler()
	ts.Start()
	t.Cleanup(ts.Close)
	daemontest.StubStartBackgroundServeForTransport(t, func(_ context.Context, _ *config.Config, _ time.Duration, _ bool) (*runtimestate.DaemonRuntime, error) {
		runtimetest.RegisterTestRuntime(t, cfg.DataDir, ts.URL, false)
		return runtimetest.DaemonRuntimeFromTestURL(t, ts.URL), nil
	})
	policy := archiveQueryPolicy{AutoStart: true, SkipInitialSync: true}
	daily, closeDaily, err := resolveArchiveQueryBackendWithConfig(t.Context(), cfg, policy)
	require.NoError(t, err)
	defer closeDaily()
	_, err = daily.DailyUsage(t.Context(), dailyUsageQuery{})
	require.NoError(t, err)
	assert.False(t, engine.StartupReconciled(), "daily usage must not force ingestion")

	policy.SkipInitialSync = false
	fresh, closeFresh, err := resolveArchiveQueryBackendWithConfig(t.Context(), cfg, policy)
	require.NoError(t, err)
	defer closeFresh()
	_, err = fresh.DailyUsage(t.Context(), dailyUsageQuery{})
	require.NoError(t, err)
	session, err := database.GetSession(t.Context(), "session0")
	require.NoError(t, err)
	require.NotNil(t, session, "fresh query must reconcile startup ingestion")
	lastSync := engine.LastSyncStartedAt(t.Context())
	_, cleanup, err := resolveArchiveQueryBackendWithConfig(t.Context(), cfg, policy)
	require.NoError(t, err)
	cleanup()
	assert.Equal(t, lastSync, engine.LastSyncStartedAt(t.Context()), "warm prompt refresh must not repeat a full sync")
}

func TestUsageProgressRejectsDaemonWithoutStreamEndpoint(t *testing.T) {
	t.Parallel()
	err := runtimestate.DaemonRuntimeCompatibilityError(&runtimestate.DaemonRuntime{
		API: 8, Data: db.CurrentDataVersion(),
	})
	require.ErrorContains(t, err, "restart the daemon")
}

func TestFetchHTTPDailyUsageStreamsProgressAndResult(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/usage/summary/stream", r.URL.Path)
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: progress\ndata: {\"detail\":\"Preparing usage data for 2 sessions in this report\"}\n\n")
		http.NewResponseController(w).Flush()
		fmt.Fprint(w, "event: done\ndata: ", strings.ReplaceAll(clitest.SampleDailyUsageJSON, "\n", ""), "\n\n")
	}))
	t.Cleanup(ts.Close)
	var phases []string
	got, err := fetchHTTPDailyUsage(t.Context(), daemonctl.Transport{URL: ts.URL}, "test-token", dailyUsageQuery{
		Progress: func(phase string) { phases = append(phases, phase) },
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"Preparing usage data for 2 sessions in this report"}, phases)
	require.Len(t, got.Daily, 1)
	assert.Equal(t, "2026-06-01", got.Daily[0].Date)
	assert.Equal(t, int64(420_000), got.Totals.TotalCost.Microdollars)
}

func TestFetchHTTPDailyUsageReportsStreamFailures(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"failed query", "event: error\ndata: {\"error\":\"could not read usage data\"}\n\n", "could not read usage data"},
		{"interrupted report", "event: progress\ndata: {\"detail\":\"Calculating daily totals\"}\n\n", "missing done event"},
		{"invalid progress", "event: progress\ndata: invalid\n\n", "decoding daemon push progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, tc.input)
			}))
			t.Cleanup(ts.Close)
			_, err := fetchHTTPDailyUsage(t.Context(), daemonctl.Transport{URL: ts.URL}, "", dailyUsageQuery{
				Progress: func(string) {},
			})
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestUsageProgressPrintsSlowWorkToStderr(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var output clitest.SyncBuffer
		writeProgress, finish := newUsageProgressPrinter(&output)
		defer finish()
		writeProgress("Reading archived sessions for this report")
		assert.Empty(t, output.String(), "a warm report should stay quiet")
		writeProgress("Preparing usage data for 2 sessions in this report")
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Contains(t, output.String(), "Preparing usage data for 2 sessions in this report")
	})
}
