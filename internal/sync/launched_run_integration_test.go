package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

const (
	launchedCodexID  = "019eb791-cf7d-75c1-8439-9ed74c122c80"
	launchedClaudeID = "12345678-1234-1234-1234-123456789abc"
)

func codexStartup(id string) string {
	return "OpenAI Codex v0.1.0\n--------\nworkdir: /workspace/project\nsession id: " + id + "\n--------\nuser\nReview\n"
}

// launchedRunFixture writes a Claude launcher whose Bash call runs codex exec
// and the Codex run it starts, without the call's result.
func launchedRunFixture(t *testing.T) (cfg sync.EngineConfig, launcher, content string) {
	t.Helper()
	root := t.TempDir()
	claudeRoot, codexRoot := filepath.Join(root, "claude"), filepath.Join(root, "codex")
	launcher = filepath.Join(claudeRoot, "project", "launcher.jsonl")
	rollout := filepath.Join(codexRoot, "rollout-2026-10-01T10-00-00-"+launchedCodexID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(launcher), 0o700))
	require.NoError(t, os.MkdirAll(codexRoot, 0o700))
	content = `{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"Review"}}` + "\n" +
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-10-01T10:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"Bash","input":{"command":"codex exec review"}}]}}` + "\n"
	require.NoError(t, os.WriteFile(launcher, []byte(content), 0o600))
	require.NoError(t, os.WriteFile(rollout, []byte(testjsonl.CodexSessionMetaJSON(launchedCodexID, "/workspace/project", "codex_exec", "2026-10-01T10:00:00Z")+"\n"+testjsonl.CodexMsgJSON("user", "Review", "2026-10-01T10:00:00Z")+"\n"), 0o600))
	cfg = sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeRoot}, parser.AgentCodex: {codexRoot}}, Machine: "local"}
	return cfg, launcher, content
}

func launchedRunResult(output string) string {
	return `{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":"2026-10-01T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-1","content":` + strconv.Quote(output) + `}]}}` + "\n"
}

func childIDs(t *testing.T, database *db.DB, parent string) []string {
	t.Helper()
	children, err := database.GetChildSessions(t.Context(), parent)
	require.NoError(t, err)
	ids := make([]string, len(children))
	for i, child := range children {
		ids[i] = child.ID
	}
	return ids
}

func TestClaudeLaunchedRunLinksAfterIncrementalResult(t *testing.T) {
	cfg, launcher, content := launchedRunFixture(t)
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(func() { engine.Close() })
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	assert.Empty(t, childIDs(t, database, "launcher"))

	require.NoError(t, os.WriteFile(launcher, []byte(content+launchedRunResult(codexStartup(launchedCodexID))), 0o600))
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	assert.Equal(t, []string{"codex:" + launchedCodexID}, childIDs(t, database, "launcher"))
}

func TestLaunchedRunKeepsHookLink(t *testing.T) {
	cfg, launcher, content := launchedRunFixture(t)
	require.NoError(t, os.WriteFile(launcher, []byte(content+launchedRunResult(codexStartup(launchedCodexID))), 0o600))
	other := filepath.Join(filepath.Dir(launcher), "hooked.jsonl")
	require.NoError(t, os.WriteFile(other, []byte(`{"type":"user","uuid":"h1","timestamp":"2026-10-01T09:00:00Z","message":{"role":"user","content":"Hook launcher"}}`+"\n"), 0o600))
	database := dbtest.OpenTestDB(t)
	_, err := database.SetSessionExternalParent(t.Context(), "codex:"+launchedCodexID, "hooked")
	require.NoError(t, err)
	engine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(func() { engine.Close() })
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	assert.Equal(t, []string{"codex:" + launchedCodexID}, childIDs(t, database, "hooked"))
	assert.Empty(t, childIDs(t, database, "launcher"))
}

func TestLaunchedRunWithoutOneIDLinksNothing(t *testing.T) {
	for name, tc := range map[string]struct{ command, output string }{
		"ID in a call that starts no run": {"cat ~/.codex/run.log", codexStartup(launchedCodexID)},
		"two launches":                    {"codex exec a; codex exec b", codexStartup(launchedCodexID)},
		"conflicting IDs":                 {"codex exec review", codexStartup(launchedCodexID) + codexStartup("019eb791-0000-75c1-8439-9ed74c122c80")},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, launcher, _ := launchedRunFixture(t)
			content := `{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"Review"}}` + "\n" +
				`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-10-01T10:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"Bash","input":{"command":` + strconv.Quote(tc.command) + `}}]}}` + "\n" +
				launchedRunResult(tc.output)
			require.NoError(t, os.WriteFile(launcher, []byte(content), 0o600))
			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(t.Context(), database, cfg)
			t.Cleanup(func() { engine.Close() })
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
			assert.Empty(t, childIDs(t, database, "launcher"))
		})
	}
}

func TestCodexLaunchesClaudeOnRemoteMachine(t *testing.T) {
	const device = "remote"
	root := t.TempDir()
	claudeRoot, codexRoot := filepath.Join(root, "claude"), filepath.Join(root, "codex")
	require.NoError(t, os.MkdirAll(filepath.Join(claudeRoot, "project"), 0o700))
	require.NoError(t, os.MkdirAll(codexRoot, 0o700))
	child := `{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"Review"}}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(claudeRoot, "project", launchedClaudeID+".jsonl"), []byte(child), 0o600))
	content := testjsonl.CodexSessionMetaJSON(launchedCodexID, "/workspace/project", "cli", "2026-10-01T10:00:00Z") + "\n" +
		testjsonl.CodexMsgJSON("user", "Review", "2026-10-01T10:00:00Z") + "\n" +
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-1", map[string]any{"cmd": "claude -p --session-id " + launchedClaudeID}, "2026-10-01T10:00:01Z") + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(codexRoot, "rollout-2026-10-01T10-00-00-"+launchedCodexID+".jsonl"), []byte(content), 0o600))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeRoot}, parser.AgentCodex: {codexRoot}}, Machine: device, IDPrefix: device + "~", Ephemeral: true})
	t.Cleanup(func() { engine.Close() })
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	assert.Equal(t, []string{device + "~" + launchedClaudeID}, childIDs(t, database, device+"~codex:"+launchedCodexID))
}

func TestCodexLaunchedRunLateResult(t *testing.T) {
	for _, mode := range []string{"collected", "staged"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			launcher := filepath.Join(root, "rollout-2026-10-01T10-00-00-"+launchedCodexID+".jsonl")
			run := filepath.Join(root, "rollout-2026-10-01T10-00-01-"+launchedClaudeID+".jsonl")
			content := testjsonl.CodexSessionMetaJSON(launchedCodexID, "/workspace/project", "cli", "2026-10-01T10:00:00Z") + "\n" +
				testjsonl.CodexMsgJSON("user", "Review", "2026-10-01T10:00:00Z") + "\n" +
				testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-1", map[string]any{"cmd": "codex exec --json review"}, "2026-10-01T10:00:01Z") + "\n"
			require.NoError(t, os.WriteFile(launcher, []byte(content), 0o600))
			require.NoError(t, os.WriteFile(run, []byte(testjsonl.CodexSessionMetaJSON(launchedClaudeID, "/workspace/project", "codex_exec", "2026-10-01T10:00:01Z")+"\n"+testjsonl.CodexMsgJSON("user", "Review", "2026-10-01T10:00:02Z")+"\n"), 0o600))
			database := dbtest.OpenTestDB(t)
			cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local"}
			if mode == "staged" {
				cfg.StagedCodexParseMinBytes = 1
			}
			engine := sync.NewEngine(t.Context(), database, cfg)
			t.Cleanup(func() { engine.Close() })
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
			assert.Empty(t, childIDs(t, database, "codex:"+launchedCodexID))

			content += testjsonl.CodexFunctionCallOutputJSON("call-1", "Chunk ID: abc\nWall time: 1 seconds\nOutput:\n"+`{"type":"thread.started","thread_id":"`+launchedClaudeID+`"}`, "2026-10-01T10:00:03Z") + "\n"
			require.NoError(t, os.WriteFile(launcher, []byte(content), 0o600))
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
			assert.Equal(t, []string{"codex:" + launchedClaudeID}, childIDs(t, database, "codex:"+launchedCodexID))
		})
	}
}

func TestLaunchedRunLinksArchivedRunAfterReparse(t *testing.T) {
	ctx := t.Context()
	cfg, launcher, content := launchedRunFixture(t)
	require.NoError(t, os.WriteFile(launcher, []byte(content+launchedRunResult(codexStartup(launchedCodexID))), 0o600))
	archive := filepath.Join(t.TempDir(), "archive.db")
	database, err := db.OpenIsolated(ctx, archive)
	require.NoError(t, err)
	engine := sync.NewEngine(ctx, database, cfg)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	engine.Close()
	require.NoError(t, database.Close())

	// Roll the archive back to what the previous data version stored.
	raw, err := sql.Open("sqlite3", archive)
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, `DELETE FROM session_external_parents; UPDATE sessions SET parent_session_id=NULL, relationship_type='', spawn_linked=0, data_version=197; PRAGMA user_version=197`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	assert.Subset(t, db.ScopedDataVersionProviders(197, 198), []parser.AgentType{parser.AgentClaude, parser.AgentCodex})

	database, err = db.OpenIsolated(ctx, archive)
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	assert.Empty(t, childIDs(t, database, "launcher"))
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(func() { engine.Close() })
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	assert.Equal(t, []string{"codex:" + launchedCodexID}, childIDs(t, database, "launcher"))
}

func TestCodexCodeModeLaunchLinksChild(t *testing.T) {
	const codexChild = "019eb791-1111-75c1-8439-9ed74c122c80"
	codeModeCall := func(id, command string) string {
		script := "const r = await tools.exec_command({cmd: " + strconv.Quote(command) + "}); text(r.output);"
		return `{"type":"response_item","timestamp":"2026-10-01T10:00:01Z","payload":{"type":"custom_tool_call","name":"exec","call_id":"` + id + `","input":` + strconv.Quote(script) + `}}`
	}
	codeModeOutput := func(id, output string) string {
		return `{"type":"response_item","timestamp":"2026-10-01T10:00:02Z","payload":{"type":"custom_tool_call_output","call_id":"` + id + `","output":[{"type":"input_text","text":"Script completed\nWall time 1 seconds\nOutput:\n"},{"type":"input_text","text":` + strconv.Quote(output) + `}]}}`
	}
	root := t.TempDir()
	claudeRoot, codexRoot := filepath.Join(root, "claude"), filepath.Join(root, "codex")
	require.NoError(t, os.MkdirAll(filepath.Join(claudeRoot, "project"), 0o700))
	require.NoError(t, os.MkdirAll(codexRoot, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(claudeRoot, "project", launchedClaudeID+".jsonl"), []byte(`{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"Review"}}`+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(codexRoot, "rollout-2026-10-01T10-00-03-"+codexChild+".jsonl"), []byte(testjsonl.CodexSessionMetaJSON(codexChild, "/workspace/project", "codex_exec", "2026-10-01T10:00:03Z")+"\n"+testjsonl.CodexMsgJSON("user", "Review", "2026-10-01T10:00:03Z")+"\n"), 0o600))
	content := testjsonl.CodexSessionMetaJSON(launchedCodexID, "/workspace/project", "cli", "2026-10-01T10:00:00Z") + "\n" +
		testjsonl.CodexMsgJSON("user", "Review", "2026-10-01T10:00:00Z") + "\n" +
		codeModeCall("call-1", "claude -p --session-id "+launchedClaudeID+" review") + "\n" +
		codeModeOutput("call-1", "done\n") + "\n" +
		codeModeCall("call-2", "codex exec review") + "\n" +
		codeModeOutput("call-2", codexStartup(codexChild)) + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(codexRoot, "rollout-2026-10-01T10-00-00-"+launchedCodexID+".jsonl"), []byte(content), 0o600))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeRoot}, parser.AgentCodex: {codexRoot}}, Machine: "local"})
	t.Cleanup(func() { engine.Close() })
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	assert.ElementsMatch(t, []string{launchedClaudeID, "codex:" + codexChild}, childIDs(t, database, "codex:"+launchedCodexID))
}
