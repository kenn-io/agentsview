package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/server"
	agentsync "go.kenn.io/agentsview/internal/sync"
)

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
	err = query.RunUsageStatusline(t.Context(), query.UsageStatuslineConfig{JSON: true, OutputWriter: &output})
	require.NoError(t, err)
	var report query.UsageStatuslineReport
	require.NoError(t, json.Unmarshal(output.Bytes(), &report))
	assert.Equal(t, money.MustParseDollars("0.42"), report.Cost)
	assert.False(t, engine.StartupReconciled())
}
