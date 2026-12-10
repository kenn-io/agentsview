package service_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

const (
	t3Orchestrator = "11111111-1111-4111-8111-111111111111"
	t3Codex        = "codex:22222222-2222-4222-8222-222222222222"
	t3Agy          = "antigravity-cli:33333333-3333-4333-8333-333333333333"
	t3PreCleared   = "88888888-8888-4888-8888-888888888888"
	t3Late         = "77777777-7777-4777-8777-777777777777"
)

func TestReplayT3Delegations(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	statePath := filepath.Join(dir, "statev2.sqlite")
	store, err := sql.Open("sqlite3", statePath)
	require.NoError(t, err)
	defer store.Close()
	_, err = store.ExecContext(ctx, `
		CREATE TABLE orchestration_v2_projection_subagents (
			subagent_id TEXT PRIMARY KEY, run_id TEXT, child_thread_id TEXT, origin TEXT NOT NULL, started_at TEXT);
		CREATE TABLE orchestration_v2_projection_runs (run_id TEXT PRIMARY KEY, provider_thread_id TEXT);
		CREATE TABLE orchestration_v2_projection_provider_threads (
			provider_thread_id TEXT PRIMARY KEY, thread_id TEXT, payload_json TEXT NOT NULL);
		INSERT INTO orchestration_v2_projection_runs VALUES ('run', 'pt-parent');
		INSERT INTO orchestration_v2_projection_provider_threads VALUES (
			'pt-parent', 'parent', '{"nativeThreadRef":{"driver":"claudeAgent","nativeId":"`+t3Orchestrator+`"}}')`)
	require.NoError(t, err)
	delegate := func(thread, driver, nativeID, started string) {
		t.Helper()
		_, err := store.ExecContext(ctx, `INSERT INTO orchestration_v2_projection_subagents VALUES (?, 'run', ?, 'app_owned', ?)`,
			"sub-"+thread, thread, started)
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `INSERT INTO orchestration_v2_projection_provider_threads VALUES (?, ?, ?)`,
			"pt-"+thread, thread, `{"nativeThreadRef":{"driver":"`+driver+`","nativeId":"`+nativeID+`"}}`)
		require.NoError(t, err)
	}
	delegate("codex", "codex", "22222222-2222-4222-8222-222222222222", "2026-01-01T00:00:00Z")
	delegate("agy", "antigravity", "33333333-3333-4333-8333-333333333333", "2026-01-01T00:00:00Z")
	delegate("pre", "claudeAgent", t3PreCleared, "2026-01-01T00:00:00Z")
	for _, id := range []string{t3Orchestrator, t3Codex, t3Agy, t3PreCleared} {
		dbtest.SeedSession(t, database, id, "project")
	}
	// `agentsview session parent --clear` on a run before the first replay.
	marker := service.PendingLauncherEditPath(dir, t3PreCleared)
	require.NoError(t, os.MkdirAll(filepath.Dir(marker), 0o700))
	require.NoError(t, os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339Nano)), 0o600))

	moved, err := service.ReplayT3Delegations(ctx, statePath, dir, database)
	require.NoError(t, err)
	assert.True(t, moved)
	children, err := database.GetChildSessions(ctx, t3Orchestrator)
	require.NoError(t, err)
	got := map[string]string{}
	for _, child := range children {
		got[child.ID] = child.RelationshipType
	}
	assert.Equal(t, map[string]string{t3Codex: "subagent", t3Agy: "subagent"}, got)
	_, err = database.GetSessionExternalParent(ctx, t3PreCleared)
	require.ErrorIs(t, err, sql.ErrNoRows, "a run cleared before the first replay stays unlinked")

	// A run archived after the replay first saw it links when it arrives.
	delegate("late", "claudeAgent", t3Late, "2026-01-02T00:00:00Z")
	moved, err = service.ReplayT3Delegations(ctx, statePath, dir, database)
	require.NoError(t, err)
	assert.False(t, moved, "an unarchived run moves nothing yet")
	dbtest.SeedSession(t, database, t3Late, "project")
	late, err := database.GetSession(ctx, t3Late)
	require.NoError(t, err)
	require.NotNil(t, late.ParentSessionID)
	assert.Equal(t, t3Orchestrator, *late.ParentSessionID, "a stored link applies when the run arrives")
}
