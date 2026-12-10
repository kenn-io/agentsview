package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

const (
	t3JobOrchestrator = "11111111-1111-4111-8111-111111111111"
	t3JobCodex        = "codex:22222222-2222-4222-8222-222222222222"
	t3JobAgy          = "antigravity-cli:33333333-3333-4333-8333-333333333333"
	t3JobClaude       = "44444444-4444-4444-8444-444444444444"
)

func TestT3DelegationsJob(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	statePath := filepath.Join(dir, "statev2.sqlite")
	dbtest.WriteT3Delegations(t, statePath, t3JobOrchestrator, map[string]dbtest.T3Delegate{
		"codex": {Driver: "codex", NativeID: "22222222-2222-4222-8222-222222222222"},
	})
	dbtest.SeedSession(t, database, t3JobOrchestrator, "project")
	dbtest.SeedSession(t, database, t3JobCodex, "project")

	emitter := &scopedEmitter{scopes: make(chan string, 4)}
	active := false
	job := t3DelegationsJob(statePath, dir, database, emitter, nil, func() bool { return active })
	require.NoError(t, job.Run(ctx))
	assert.Empty(t, emitter.scopes, "paused collection must not read T3")

	active = true
	require.NoError(t, job.Run(ctx))
	require.Len(t, emitter.scopes, 1)
	assert.Equal(t, "sessions", <-emitter.scopes)

	require.NoError(t, job.Run(ctx))
	assert.Empty(t, emitter.scopes, "an unchanged replay emits nothing")
}

func TestOpenWriteDBT3ReplayGate(t *testing.T) {
	for _, tc := range []struct {
		name        string
		noSync      bool
		archiveOnly bool
		linked      bool
	}{
		{"direct write links", false, false, true},
		{"no_sync skips", true, false, false},
		{"archive-only skips", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("T3CODE_HOME", filepath.Join(home, "t3"))
			statePath := config.T3StateDBPath()
			require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o755))
			dbtest.WriteT3Delegations(t, statePath, t3JobOrchestrator, map[string]dbtest.T3Delegate{
				"codex": {Driver: "codex", NativeID: "22222222-2222-4222-8222-222222222222"},
			})
			cfg := config.Config{DataDir: filepath.Join(home, "data"), NoSync: tc.noSync}
			cfg.DBPath = filepath.Join(cfg.DataDir, "sessions.db")
			require.NoError(t, os.MkdirAll(cfg.DataDir, 0o755))
			seed := dbtest.OpenTestDBAt(t, cfg.DBPath)
			dbtest.SeedSession(t, seed, t3JobOrchestrator, "project")
			dbtest.SeedSession(t, seed, t3JobCodex, "project")
			if tc.archiveOnly {
				require.NoError(t, seed.EnableArchiveOnly(t.Context()))
			}
			require.NoError(t, seed.Close())

			database, lock, err := openWriteDBWith(t.Context(), cfg, openDB)
			require.NoError(t, err)
			t.Cleanup(func() { closeWriteDB(database, lock) })
			children, err := database.GetChildSessions(t.Context(), t3JobOrchestrator)
			require.NoError(t, err)
			if tc.linked {
				assert.Len(t, children, 1)
			} else {
				assert.Empty(t, children)
			}
		})
	}
}

// The delegates of one orchestrator run on three agents. Each lands in the
// session tree under the orchestrator, and a run whose transcript names its
// own parent keeps that parent.
func TestT3DelegationsJobMixedAgents(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	statePath := filepath.Join(dir, "statev2.sqlite")
	dbtest.WriteT3Delegations(t, statePath, t3JobOrchestrator, map[string]dbtest.T3Delegate{
		"claude": {Driver: "claudeAgent", NativeID: "44444444-4444-4444-8444-444444444444"},
		"codex":  {Driver: "codex", NativeID: "22222222-2222-4222-8222-222222222222"},
		"agy":    {Driver: "antigravity", NativeID: "33333333-3333-4333-8333-333333333333"},
	})
	const transcriptParent = "99999999-9999-4999-8999-999999999999"
	dbtest.SeedSession(t, database, t3JobOrchestrator, "project")
	dbtest.SeedSession(t, database, transcriptParent, "project")
	dbtest.SeedSession(t, database, t3JobCodex, "project")
	dbtest.SeedSession(t, database, t3JobAgy, "project")
	dbtest.SeedSession(t, database, t3JobClaude, "project", func(s *db.Session) {
		s.ParentSessionID = &[]string{transcriptParent}[0]
		s.ParserParentSessionID = s.ParentSessionID
		s.RelationshipType = "subagent"
	})

	job := t3DelegationsJob(statePath, dir, database, nil, nil, nil)
	require.NoError(t, job.Run(ctx))

	children, err := database.GetChildSessions(ctx, t3JobOrchestrator)
	require.NoError(t, err)
	got := map[string]string{}
	for _, child := range children {
		got[child.ID] = child.RelationshipType
	}
	assert.Equal(t, map[string]string{t3JobCodex: "subagent", t3JobAgy: "subagent"}, got)

	claude, err := database.GetSession(ctx, t3JobClaude)
	require.NoError(t, err)
	require.NotNil(t, claude.ParentSessionID)
	assert.Equal(t, transcriptParent, *claude.ParentSessionID, "a transcript parent wins over T3")
}
