package main

import (
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/testjsonl"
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

func TestT3DelegationsJobUsageRollup(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	statePath := filepath.Join(dir, "statev2.sqlite")
	require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:  "test-opus",
		InputPerMTok:  money.MustParseDollars("2.0"),
		OutputPerMTok: money.MustParseDollars("10.0"),
	}}))
	dbtest.WriteT3Delegations(t, statePath, t3JobOrchestrator, map[string]dbtest.T3Delegate{
		"claude": {Driver: "claudeAgent", NativeID: "44444444-4444-4444-8444-444444444444"},
		"codex":  {Driver: "codex", NativeID: "22222222-2222-4222-8222-222222222222"},
		"agy":    {Driver: "antigravity", NativeID: "33333333-3333-4333-8333-333333333333"},
	})
	started := "2026-05-20T09:00:00Z"
	usage := func(id string, in, out int) {
		dbtest.SeedSession(t, database, id, "project", func(s *db.Session) {
			s.Agent = "claude"
			s.StartedAt = &started
			s.EndedAt = &started
			s.TotalOutputTokens = out
			s.HasTotalOutputTokens = true
		})
		msg := dbtest.AsstMsg(id, 0, "work")
		msg.Timestamp = "2026-05-20T10:00:00Z"
		msg.Model = "test-opus"
		msg.ClaudeMessageID = "m-" + id
		msg.ClaudeRequestID = "req-" + id
		msg.TokenUsage = jsontext.Value(fmt.Sprintf(
			`{"input_tokens":%d,"output_tokens":%d}`, in, out))
		dbtest.SeedMessages(t, database, msg)
	}
	usage(t3JobOrchestrator, 1000, 500)
	usage(t3JobCodex, 2000, 1000)
	usage(t3JobAgy, 500, 100)
	usage(t3JobClaude, 100, 50)

	before, err := service.SessionUsageWithSubagents(ctx, database, t3JobOrchestrator, false)
	require.NoError(t, err)
	require.NotNil(t, before)
	assert.Equal(t, 500, before.TotalOutputTokens, "unlinked: orchestrator only")

	job := t3DelegationsJob(statePath, dir, database, nil, nil, nil)
	require.NoError(t, job.Run(ctx))

	after, err := service.SessionUsageWithSubagents(ctx, database, t3JobOrchestrator, false)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, 3, after.SubagentCount)
	assert.Equal(t, 500+1000+100+50, after.TotalOutputTokens, "every delegated agent folds in")
	rollup, err := service.GetSessionUsageRollup(ctx, database, t3JobOrchestrator, false)
	require.NoError(t, err)
	assert.Equal(t, 3, rollup.SubagentCount)
}

func TestOfflineSyncLinksT3ChildrenIntoFreshArchive(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	home := t.TempDir()
	t.Setenv("T3CODE_HOME", filepath.Join(home, "t3"))
	statePath := config.T3StateDBPath()
	require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o755))
	const codexID = "22222222-2222-4222-8222-222222222222"
	dbtest.WriteT3Delegations(t, statePath, t3JobOrchestrator, map[string]dbtest.T3Delegate{
		"codex": {Driver: "codex", NativeID: codexID},
	})

	claudeRoot := filepath.Join(dataDir, "claude")
	require.NoError(t, os.MkdirAll(filepath.Join(claudeRoot, "project"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(claudeRoot, "project", t3JobOrchestrator+".jsonl"),
		[]byte(testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-07-12T00:00:00Z", "orchestrate").
			String()),
		0o600,
	))
	codexRoot := filepath.Join(dataDir, "codex")
	codexDir := filepath.Join(codexRoot, "2026", "07", "12")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(codexDir, "rollout-2026-07-12T00-00-00-"+codexID+".jsonl"),
		[]byte(testjsonl.CodexSessionMetaJSON(codexID, "/tmp/proj", "codex_cli_rs", "2026-07-12T00:00:00Z")+"\n"+
			testjsonl.CodexMsgJSON("user", "delegated work", "2026-07-12T00:00:01Z")+"\n"),
		0o600,
	))

	cfg := config.Config{
		DataDir: dataDir,
		DBPath:  filepath.Join(dataDir, "sessions.db"),
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeRoot},
			parser.AgentCodex:  {codexRoot},
		},
	}
	database, lock, err := openWriteDB(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { closeWriteDB(database, lock) })
	captureStdout(t, func() {
		_, err = runLocalSync(ctx, cfg, database, false)
	})
	require.NoError(t, err)

	children, err := database.GetChildSessions(ctx, t3JobOrchestrator)
	require.NoError(t, err)
	require.Len(t, children, 1, "a first offline sync links the delegated run it just ingested")
	assert.Equal(t, "codex:"+codexID, children[0].ID)
}
