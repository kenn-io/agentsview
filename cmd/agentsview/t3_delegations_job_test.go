package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

const (
	t3JobOrchestrator = "11111111-1111-4111-8111-111111111111"
	t3JobCodex        = "codex:22222222-2222-4222-8222-222222222222"
	t3JobAgy          = "antigravity-cli:33333333-3333-4333-8333-333333333333"
	t3JobNamed        = "44444444-4444-4444-8444-444444444444"
	t3JobLinked       = "55555555-5555-4555-8555-555555555555"
	t3JobCleared      = "66666666-6666-4666-8666-666666666666"
	t3JobPreCleared   = "88888888-8888-4888-8888-888888888888"
	t3JobLate         = "77777777-7777-4777-8777-777777777777"
)

// writeT3Delegations writes a synthetic T3 state database in which the
// orchestrator delegated one thread to each child.
func writeT3Delegations(t *testing.T, path string, children map[string][2]string) {
	t.Helper()
	store, err := sql.Open("sqlite3", path)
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
			'pt-parent', 'parent', '{"nativeThreadRef":{"driver":"claudeAgent","nativeId":"`+t3JobOrchestrator+`"}}')`)
	require.NoError(t, err)
	for thread, ref := range children {
		_, err = store.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_subagents VALUES (?, 'run', ?, 'app_owned', '2026-01-01T00:00:00Z')`, "sub-"+thread, thread)
		require.NoError(t, err)
		_, err = store.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_provider_threads VALUES (?, ?, ?)`,
			"pt-"+thread, thread, `{"nativeThreadRef":{"driver":"`+ref[0]+`","nativeId":"`+ref[1]+`"}}`)
		require.NoError(t, err)
	}
}

func TestT3DelegationsJob(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	statePath := filepath.Join(dir, "statev2.sqlite")
	writeT3Delegations(t, statePath, map[string][2]string{
		"codex":   {"codex", "22222222-2222-4222-8222-222222222222"},
		"agy":     {"antigravity", "33333333-3333-4333-8333-333333333333"},
		"named":   {"claudeAgent", t3JobNamed},
		"linked":  {"claudeAgent", t3JobLinked},
		"cleared": {"claudeAgent", t3JobCleared},
		"pre":     {"claudeAgent", t3JobPreCleared},
	})
	dbtest.SeedSession(t, database, t3JobOrchestrator, "project")
	dbtest.SeedSession(t, database, "claude:other", "project")
	for _, id := range []string{t3JobCodex, t3JobAgy, t3JobLinked, t3JobCleared, t3JobPreCleared} {
		dbtest.SeedSession(t, database, id, "project")
	}
	dbtest.SeedSession(t, database, t3JobNamed, "project", func(s *db.Session) {
		s.ParentSessionID = new("claude:other")
		s.RelationshipType = "continuation"
	})
	_, err := database.SetSessionExternalParent(ctx, t3JobLinked, "claude:other")
	require.NoError(t, err)
	// `agentsview session parent --clear` on a run before the first poll.
	markCleared(t, dir, t3JobPreCleared)

	emitter := &scopedEmitter{scopes: make(chan string, 4)}
	active := false
	job := t3DelegationsJob(statePath, dir, database, emitter, nil, func() bool { return active })
	require.NoError(t, job.Run(ctx))
	assert.Empty(t, emitter.scopes, "paused collection must not read T3")

	active = true
	require.NoError(t, job.Run(ctx))
	children, err := database.GetChildSessions(ctx, t3JobOrchestrator)
	require.NoError(t, err)
	got := map[string]string{}
	for _, child := range children {
		got[child.ID] = child.RelationshipType
	}
	assert.Equal(t, map[string]string{t3JobCodex: "subagent", t3JobAgy: "subagent", t3JobCleared: "subagent"}, got)
	parent, err := database.GetSession(ctx, t3JobCodex)
	require.NoError(t, err)
	assert.Equal(t, "subagent", parent.RelationshipType)
	_, err = database.GetSessionExternalParent(ctx, t3JobPreCleared)
	require.ErrorIs(t, err, sql.ErrNoRows, "a run cleared before the first poll stays unlinked")
	require.Len(t, emitter.scopes, 1)
	assert.Equal(t, "sessions", <-emitter.scopes)

	named, err := database.GetSession(ctx, t3JobNamed)
	require.NoError(t, err)
	assert.Equal(t, "claude:other", *named.ParentSessionID, "a transcript parent wins")
	link, err := database.GetSessionExternalParent(ctx, t3JobLinked)
	require.NoError(t, err)
	assert.Equal(t, "claude:other", link.ParentSessionID, "a stored link is kept")

	// A run cleared after it linked stays unlinked, through a resync too.
	_, err = database.ClearSessionExternalParent(ctx, t3JobCleared)
	require.NoError(t, err)
	markCleared(t, dir, t3JobCleared)
	fresh := dbtest.OpenTestDBAt(t, filepath.Join(t.TempDir(), "fresh.db"))
	require.NoError(t, fresh.CopySessionMetadataFrom(ctx, filepath.Join(dir, "sessions.db")))
	for _, d := range []*db.DB{database, fresh} {
		for _, id := range []string{t3JobCleared, t3JobPreCleared} {
			dbtest.SeedSession(t, d, id, "project")
		}
	}
	for _, d := range []*db.DB{database, fresh} {
		require.NoError(t, t3DelegationsJob(statePath, dir, d, nil, nil, nil).Run(ctx))
		for _, id := range []string{t3JobCleared, t3JobPreCleared} {
			_, err = d.GetSessionExternalParent(ctx, id)
			require.ErrorIs(t, err, sql.ErrNoRows, "a cleared run stays unlinked")
		}
	}
	assert.Empty(t, emitter.scopes, "a steady-state tick writes nothing")

	// A run archived after the job first saw it links when it arrives.
	store, err := sql.Open("sqlite3", statePath)
	require.NoError(t, err)
	defer store.Close()
	_, err = store.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_subagents VALUES ('sub-late', 'run', 'late', 'app_owned', '2026-01-02T00:00:00Z');
		INSERT INTO orchestration_v2_projection_provider_threads VALUES (
			'pt-late', 'late', '{"nativeThreadRef":{"driver":"claudeAgent","nativeId":"`+t3JobLate+`"}}')`)
	require.NoError(t, err)
	require.NoError(t, job.Run(ctx))
	assert.Empty(t, emitter.scopes, "an unarchived run moves nothing yet")
	dbtest.SeedSession(t, database, t3JobLate, "project")
	late, err := database.GetSession(ctx, t3JobLate)
	require.NoError(t, err)
	require.NotNil(t, late.ParentSessionID)
	assert.Equal(t, t3JobOrchestrator, *late.ParentSessionID, "a stored link applies when the run arrives")

	for _, path := range []string{"", filepath.Join(dir, "missing.sqlite")} {
		require.NoError(t, t3DelegationsJob(path, dir, database, emitter, nil, nil).Run(ctx))
	}
}

func markCleared(t *testing.T, dir, id string) {
	t.Helper()
	path := service.PendingLauncherEditPath(dir, id)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(time.Now().UTC().Format(time.RFC3339Nano)), 0o600))
}

func TestT3DelegationsLinkOnDirectWriteOpen(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	t3Home := filepath.Join(dir, "t3")
	require.NoError(t, os.MkdirAll(filepath.Join(t3Home, "userdata"), 0o755))
	t.Setenv("T3CODE_HOME", t3Home)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	writeT3Delegations(t, filepath.Join(t3Home, "userdata", "statev2.sqlite"), map[string][2]string{
		"codex": {"codex", "22222222-2222-4222-8222-222222222222"},
	})
	cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
	seed := dbtest.OpenTestDBAt(t, cfg.DBPath)
	dbtest.SeedSession(t, seed, t3JobOrchestrator, "project")
	dbtest.SeedSession(t, seed, t3JobCodex, "project")
	require.NoError(t, seed.Close())

	database, lock, err := openWriteDB(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { closeWriteDB(database, lock) })
	children, err := database.GetChildSessions(ctx, t3JobOrchestrator)
	require.NoError(t, err)
	require.Len(t, children, 1)
	assert.Equal(t, t3JobCodex, children[0].ID)
}
