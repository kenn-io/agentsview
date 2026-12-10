package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	t3JobEdited       = "66666666-6666-4666-8666-666666666666"
	t3JobLate         = "77777777-7777-4777-8777-777777777777"
)

// writeT3Delegations writes a synthetic T3 state database in which the
// orchestrator delegated one thread to each child.
func writeT3Delegations(t *testing.T, path string, children map[string][2]string) {
	t.Helper()
	store, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer store.Close()
	_, err = store.Exec(`
		CREATE TABLE orchestration_v2_projection_subagents (
			subagent_id TEXT PRIMARY KEY, run_id TEXT, child_thread_id TEXT, origin TEXT NOT NULL);
		CREATE TABLE orchestration_v2_projection_runs (run_id TEXT PRIMARY KEY, provider_thread_id TEXT);
		CREATE TABLE orchestration_v2_projection_provider_threads (
			provider_thread_id TEXT PRIMARY KEY, thread_id TEXT, payload_json TEXT NOT NULL);
		INSERT INTO orchestration_v2_projection_runs VALUES ('run', 'pt-parent');
		INSERT INTO orchestration_v2_projection_provider_threads VALUES (
			'pt-parent', 'parent', '{"nativeThreadRef":{"driver":"claudeAgent","nativeId":"` + t3JobOrchestrator + `"}}')`)
	require.NoError(t, err)
	for thread, ref := range children {
		_, err = store.Exec(`INSERT INTO orchestration_v2_projection_subagents VALUES (?, 'run', ?, 'app_owned')`, "sub-"+thread, thread)
		require.NoError(t, err)
		_, err = store.Exec(`INSERT INTO orchestration_v2_projection_provider_threads VALUES (?, ?, ?)`,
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
		"codex":  {"codex", "22222222-2222-4222-8222-222222222222"},
		"agy":    {"antigravity", "33333333-3333-4333-8333-333333333333"},
		"named":  {"claudeAgent", t3JobNamed},
		"linked": {"claudeAgent", t3JobLinked},
		"edited": {"claudeAgent", t3JobEdited},
	})
	dbtest.SeedSession(t, database, t3JobOrchestrator, "project")
	dbtest.SeedSession(t, database, "claude:other", "project")
	for _, id := range []string{t3JobCodex, t3JobAgy, t3JobLinked, t3JobEdited} {
		dbtest.SeedSession(t, database, id, "project")
	}
	dbtest.SeedSession(t, database, t3JobNamed, "project", func(s *db.Session) {
		s.ParentSessionID = new("claude:other")
		s.RelationshipType = "continuation"
	})
	_, err := database.SetSessionExternalParent(ctx, t3JobLinked, "claude:other")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(service.PendingLauncherDir(dir), 0o700))
	require.NoError(t, os.WriteFile(service.PendingLauncherEditPath(dir, t3JobEdited),
		[]byte(time.Now().UTC().Format(time.RFC3339Nano)), 0o600))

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
	assert.Equal(t, map[string]string{t3JobCodex: "subagent", t3JobAgy: "subagent"}, got)
	require.Len(t, emitter.scopes, 1)
	assert.Equal(t, "sessions", <-emitter.scopes)

	named, err := database.GetSession(ctx, t3JobNamed)
	require.NoError(t, err)
	assert.Equal(t, "claude:other", *named.ParentSessionID, "a transcript parent wins")
	link, err := database.GetSessionExternalParent(ctx, t3JobLinked)
	require.NoError(t, err)
	assert.Equal(t, "claude:other", link.ParentSessionID, "a stored link is kept")
	_, err = database.GetSessionExternalParent(ctx, t3JobEdited)
	require.ErrorIs(t, err, sql.ErrNoRows, "an explicit edit is left alone")

	require.NoError(t, job.Run(ctx))
	assert.Empty(t, emitter.scopes, "a steady-state tick writes nothing")

	// A run that syncs after the link was stored picks up its parent.
	store, err := sql.Open("sqlite3", statePath)
	require.NoError(t, err)
	defer store.Close()
	_, err = store.Exec(`INSERT INTO orchestration_v2_projection_subagents VALUES ('sub-late', 'run', 'late', 'app_owned');
		INSERT INTO orchestration_v2_projection_provider_threads VALUES (
			'pt-late', 'late', '{"nativeThreadRef":{"driver":"claudeAgent","nativeId":"` + t3JobLate + `"}}')`)
	require.NoError(t, err)
	require.NoError(t, job.Run(ctx))
	assert.Empty(t, emitter.scopes, "a link for an unsynced session moves nothing yet")
	dbtest.SeedSession(t, database, t3JobLate, "project")
	late, err := database.GetSession(ctx, t3JobLate)
	require.NoError(t, err)
	require.NotNil(t, late.ParentSessionID)
	assert.Equal(t, t3JobOrchestrator, *late.ParentSessionID)

	for _, path := range []string{"", filepath.Join(dir, "missing.sqlite")} {
		require.NoError(t, t3DelegationsJob(path, dir, database, emitter, nil, nil).Run(ctx))
	}
}
