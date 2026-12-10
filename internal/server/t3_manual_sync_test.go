package server_test

import (
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
)

// A daemon started with --no-sync registers no background T3 job, so an
// explicit manual sync must replay the T3 delegation links itself.
func TestSyncEndpointLocalNoSyncDaemonReplaysT3Delegations(t *testing.T) {
	const (
		orchestrator = "11111111-1111-4111-8111-111111111111"
		child        = "codex:22222222-2222-4222-8222-222222222222"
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
		INSERT INTO orchestration_v2_projection_subagents VALUES ('sub-codex', 'run', 'codex', 'app_owned', '2026-01-01T00:00:00Z');
		INSERT INTO orchestration_v2_projection_provider_threads VALUES (
			'pt-codex', 'codex', '{"nativeThreadRef":{"driver":"codex","nativeId":"22222222-2222-4222-8222-222222222222"}}')`)
	require.NoError(t, err)

	te := setupNoSyncMode(t)
	dbtest.SeedSession(t, te.db, orchestrator, "project")
	dbtest.SeedSession(t, te.db, child, "project")

	assertStatus(t, te.post(t, "/api/v1/sync", "{}"), http.StatusOK)

	children, err := te.db.GetChildSessions(t.Context(), orchestrator)
	require.NoError(t, err)
	assert.Len(t, children, 1, "manual sync must replay T3 delegations")
}
