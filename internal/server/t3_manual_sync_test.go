package server_test

import (
	"database/sql"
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

// A daemon started with --no-sync registers no background T3 job, so an
// explicit manual sync must replay the T3 delegation links itself.
func TestSyncEndpointLocalNoSyncDaemonReplaysT3Delegations(t *testing.T) {
	const (
		orchestrator = "11111111-1111-4111-8111-111111111111"
		child        = "22222222-2222-4222-8222-222222222222"
	)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("T3CODE_HOME", "")
	statePath := config.T3StateDBPath()
	require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o755))
	store, err := sql.Open("sqlite3", statePath)
	require.NoError(t, err)
	defer store.Close()
	_, err = store.ExecContext(t.Context(), `
		CREATE TABLE orchestration_v2_projection_subagents (
			subagent_id TEXT PRIMARY KEY, run_id TEXT, child_thread_id TEXT, origin TEXT NOT NULL, started_at TEXT);
		CREATE TABLE orchestration_v2_projection_runs (run_id TEXT PRIMARY KEY, provider_thread_id TEXT);
		CREATE TABLE orchestration_v2_projection_provider_threads (
			provider_thread_id TEXT PRIMARY KEY, thread_id TEXT, payload_json TEXT NOT NULL);
		INSERT INTO orchestration_v2_projection_runs VALUES ('run', 'pt-parent');
		INSERT INTO orchestration_v2_projection_provider_threads VALUES (
			'pt-parent', 'parent', '{"nativeThreadRef":{"driver":"claudeAgent","nativeId":"`+orchestrator+`"}}');
		INSERT INTO orchestration_v2_projection_subagents VALUES ('sub-claude', 'run', 'claude', 'app_owned', '2026-01-01T00:00:00Z');
		INSERT INTO orchestration_v2_projection_provider_threads VALUES (
			'pt-claude', 'claude', '{"nativeThreadRef":{"driver":"claudeAgent","nativeId":"22222222-2222-4222-8222-222222222222"}}')`)
	require.NoError(t, err)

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
		AgentDirs:    map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
	}
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	srv := server.New(cfg, database, nil,
		server.WithBroadcaster(server.NewBroadcaster(0)),
		server.WithReplicas(postgres.Backend{}, clickhouse.Backend{}))
	te := &testEnv{srv: srv, handler: wrapTestHandler(cfg, srv.Handler()), db: database, dataDir: dir}

	for _, path := range []string{"/api/v1/sync", "/api/v1/resync"} {
		assertStatus(t, te.post(t, path, "{}"), http.StatusOK)
		children, err := te.db.GetChildSessions(t.Context(), orchestrator)
		require.NoError(t, err)
		assert.Len(t, children, 1, "%s must replay T3 delegations after ingesting", path)
	}
}
