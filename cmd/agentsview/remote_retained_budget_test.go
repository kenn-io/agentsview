package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesource"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// A canceled explicit full import leaves a full journal even when the mirror
// and its recorded data version are current. Its next scheduled run must be
// allowed the full budget, including the work needed to reach the import.
func TestRetainedFullJournalGetsFullWatcherBudget(t *testing.T) {
	remoteDir := t.TempDir()
	project := filepath.Join(remoteDir, "project")
	require.NoError(t, os.MkdirAll(project, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(project, "fixture.jsonl"), []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-01-01T00:00:00Z", "synthetic session").String()), 0o644))
	remoteDB := dbtest.OpenTestDB(t)
	remoteCfg := config.Config{Host: "127.0.0.1", DataDir: t.TempDir(), AuthToken: "fixture-token", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {remoteDir}}}
	handler := server.New(remoteCfg, remoteDB, nil).Handler()
	var delay atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if delay.Load() && r.URL.Path == "/api/v1/remote-sync/manifest" {
			timer := time.NewTimer(250 * time.Millisecond) //nolint:kennlint // deadlinetest: distinguish the full attempt budget from the incremental deadline
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-r.Context().Done():
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir()}
	host := config.RemoteHost{Host: "fixture", Transport: config.RemoteTransportHTTP, URL: ts.URL, Token: "fixture-token", SyncTimeout: 100 * time.Millisecond, FullSyncTimeout: 3 * time.Second} //nolint:kennlint // deadlinetest: distinguish full preparation budget from incremental timeout
	source, err := remotesource.For(host, remotesource.Options{DataDir: cfg.DataDir})
	require.NoError(t, err)
	remote := remotesync.RemoteSync{Host: host.Host, Source: source, DataDir: cfg.DataDir, DB: database}
	_, err = remote.Run(t.Context())
	require.NoError(t, err)
	remote.Full = true
	prepared, err := remote.Prepare(t.Context())
	require.NoError(t, err)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = prepared.ImportActive(canceled)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, prepared.Close())

	delay.Store(true)
	stats, err := boundedRemoteRun(runRemoteHostSync)(t.Context(), cfg, database, host, false)
	require.NoError(t, err, "a retained full journal must receive the full attempt budget")
	assert.Equal(t, remotesync.FullImportExplicit, stats.FullReason)
	assert.Positive(t, stats.SessionsSynced)
}
