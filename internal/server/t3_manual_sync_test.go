package server_test

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// A daemon started with --no-sync registers no background T3 job, so every
// manual sync that ingests local sessions, normal or full, must replay the T3
// delegation links itself. A remote-only sync ingests nothing locally.
func TestManualSyncNoSyncDaemonReplaysT3Delegations(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		linked           bool
	}{
		{"sync", "/api/v1/sync", "{}", true},
		{"resync", "/api/v1/resync", "{}", true},
		{"remotes with local", "/api/v1/sync/remotes", `{"include_local":true,"full":false,"hosts":[{"host":"alpha"}]}`, true},
		{"remotes with local full", "/api/v1/sync/remotes", `{"include_local":true,"full":true,"hosts":[{"host":"alpha"}]}`, true},
		{"remotes only", "/api/v1/sync/remotes", `{"include_local":false,"full":false,"hosts":[{"host":"alpha"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te, orchestrator := newT3NoSyncEnv(t)
			assertStatus(t, te.post(t, tc.path, tc.body), http.StatusOK)
			children, err := te.db.GetChildSessions(t.Context(), orchestrator)
			require.NoError(t, err)
			if tc.linked {
				assert.Len(t, children, 1)
			} else {
				assert.Empty(t, children)
			}
		})
	}
}

// newT3NoSyncEnv serves a --no-sync daemon whose sessions exist only as
// files, so a replay finds them only after a manual sync has ingested them.
func newT3NoSyncEnv(t *testing.T) (*testEnv, string) {
	t.Helper()
	const (
		orchestrator = "11111111-1111-4111-8111-111111111111"
		child        = "22222222-2222-4222-8222-222222222222"
	)
	t.Setenv("T3CODE_HOME", filepath.Join(t.TempDir(), "t3"))
	statePath := config.T3StateDBPath()
	require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o755))
	dbtest.WriteT3Delegations(t, statePath, orchestrator, map[string]dbtest.T3Delegate{
		"claude": {Driver: "claudeAgent", NativeID: child},
	})

	// The sessions exist only as files, so the replay finds them only if it
	// runs after the manual sync has ingested them.
	dir := t.TempDir()
	claudeDir := filepath.Join(dir, "claude")
	for _, id := range []string{orchestrator, child} {
		path := filepath.Join(claudeDir, "project", id+".jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		content := testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-01-01T00:00:00Z", "hello "+id).
			AddClaudeAssistant("2026-01-01T00:00:01Z", "hi").
			String()
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	cfg := config.Config{
		Host:         "127.0.0.1",
		DataDir:      dir,
		DBPath:       filepath.Join(dir, "test.db"),
		WriteTimeout: 30 * time.Second,
		NoSync:       true,
		RemoteHosts: []config.RemoteHost{{
			Host: "alpha", Transport: config.RemoteTransportHTTP,
			URL: "http://127.0.0.1:1", Token: "secret",
		}},
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
	}
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	srv := server.New(cfg, database, nil,
		server.WithBroadcaster(server.NewBroadcaster(0)),
		server.WithReplicas(postgres.Backend{}, clickhouse.Backend{}))
	te := &testEnv{srv: srv, handler: wrapTestHandler(cfg, srv.Handler()), db: database, dataDir: dir}

	return te, orchestrator
}
