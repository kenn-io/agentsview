package service_test

import (
	"database/sql"
	"fmt"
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
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	statePath := filepath.Join(dir, "statev2.sqlite")
	dbtest.WriteT3Delegations(t, statePath, t3Orchestrator, map[string]dbtest.T3Delegate{
		"codex": {Driver: "codex", NativeID: "22222222-2222-4222-8222-222222222222"},
		"agy":   {Driver: "antigravity", NativeID: "33333333-3333-4333-8333-333333333333"},
		"pre":   {Driver: "claudeAgent", NativeID: t3PreCleared},
	})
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

	dbtest.SeedSession(t, database, "chosen", "project")
	_, err = database.SetSessionExternalParent(ctx, t3Agy, "chosen")
	require.NoError(t, err)
	// BEFORE INSERT also catches writes ignored by ON CONFLICT DO NOTHING.
	_, err = database.Writer().Exec(ctx, `CREATE TRIGGER reject_replayed_link
		BEFORE INSERT ON session_external_parents
		WHEN EXISTS (SELECT 1 FROM session_external_parents WHERE session_id = NEW.session_id)
		BEGIN SELECT RAISE(ABORT, 'replayed a stored link'); END`)
	require.NoError(t, err)
	moved, err = service.ReplayT3Delegations(ctx, statePath, dir, database)
	require.NoError(t, err)
	assert.False(t, moved)

	// A run archived after the replay first saw it links when it arrives.
	addDelegate(t, statePath, "late", "claudeAgent", t3Late)
	moved, err = service.ReplayT3Delegations(ctx, statePath, dir, database)
	require.NoError(t, err)
	assert.False(t, moved, "an unarchived run moves nothing yet")
	dbtest.SeedSession(t, database, t3Late, "project")
	late, err := database.GetSession(ctx, t3Late)
	require.NoError(t, err)
	require.NotNil(t, late.ParentSessionID)
	assert.Equal(t, t3Orchestrator, *late.ParentSessionID, "a stored link applies when the run arrives")
	link, err := database.GetSessionExternalParent(ctx, t3Agy)
	require.NoError(t, err)
	assert.Equal(t, "chosen", link.ParentSessionID)

	require.NoError(t, database.DeleteSession(ctx, t3Orchestrator))
	child, err := database.GetSession(ctx, t3Codex)
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.Nil(t, child.ParentSessionID)
	assert.Empty(t, child.RelationshipType)
}

func TestReplayT3DelegationsReportsCommittedBatchOnError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	statePath := filepath.Join(dir, "statev2.sqlite")
	children := make(map[string]dbtest.T3Delegate)
	for i := range 1000 {
		children[fmt.Sprintf("%03d", i)] = dbtest.T3Delegate{
			Driver: "claudeAgent", NativeID: fmt.Sprintf("22222222-2222-4222-8222-%012d", i),
		}
	}
	dbtest.WriteT3Delegations(t, statePath, t3Orchestrator, children)
	dbtest.SeedSession(t, database, t3Orchestrator, "project")
	dbtest.SeedSession(t, database, children["000"].NativeID, "project")
	_, err := database.Writer().Exec(ctx, `CREATE TRIGGER fail_last_link
		BEFORE INSERT ON session_external_parents WHEN NEW.session_id LIKE '%999'
		BEGIN SELECT RAISE(ABORT, 'last link failed'); END`)
	require.NoError(t, err)

	moved, err := service.ReplayT3Delegations(ctx, statePath, dir, database)
	require.ErrorContains(t, err, "last link failed")
	assert.True(t, moved)
	link, err := database.GetSessionExternalParent(ctx, children["000"].NativeID)
	require.NoError(t, err)
	assert.Equal(t, t3Orchestrator, link.ParentSessionID)
	_, err = database.GetSessionExternalParent(ctx, children["999"].NativeID)
	assert.ErrorIs(t, err, sql.ErrNoRows)
}

// addDelegate adds one more delegated thread to a state database written by
// dbtest.WriteT3Delegations.
func addDelegate(t *testing.T, path, thread, driver, nativeID string) {
	t.Helper()
	store, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer store.Close()
	_, err = store.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_subagents (subagent_id, run_id, child_thread_id, origin, started_at) VALUES (?, 'run', ?, 'app_owned', '2026-01-02T00:00:00Z')`, "sub-"+thread, thread)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(),
		`INSERT INTO orchestration_v2_projection_provider_threads VALUES (?, ?, json_object('nativeThreadRef', json_object('driver', ?, 'nativeId', ?)))`,
		"pt-"+thread, thread, driver, nativeID)
	require.NoError(t, err)
}
