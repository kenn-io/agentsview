package sync

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestVSCodeCopilotSharedToolCallIDResyncPreservesIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	path := filepath.Join(root, "workspaceStorage", "abc123", "chatSessions", uuid+".json")
	dbtest.WriteTestFile(t, path, []byte(`{"version":3,"sessionId":"`+uuid+`","creationDate":1786000235709,`+
		`"requests":[{"requestId":"r1","timestamp":1786000291425,"message":{"text":"newest release?"},"response":[`+
		`{"kind":"toolInvocationSerialized","presentation":"hidden","invocationMessage":"","isComplete":true,"toolCallId":"toolu_fetch","toolId":"copilot_fetchWebPage"},`+
		`{"kind":"toolInvocationSerialized","pastTenseMessage":{"value":"Fetched https://example.com/releases"},"isComplete":true,"toolCallId":"toolu_fetch","toolId":"vscode_fetchWebPage_internal"},`+
		`{"value":"The newest release is v2."}]}]}`))

	database := dbtest.OpenTestDB(t)
	agentDirs := map[parser.AgentType][]string{parser.AgentVSCodeCopilot: {root}}
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: agentDirs, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	page, err := database.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	before := page.Sessions[0]

	// Model a released archive that stored the hidden placeholder as a
	// second call under the same tool_use_id, before data version 147.
	const previousVersion = 146
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO tool_calls
			(message_id, session_id, tool_name, category, tool_use_id, call_index)
			SELECT message_id, session_id, 'copilot_fetchWebPage', category, tool_use_id, call_index
			FROM tool_calls WHERE session_id = ?`, before.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", previousVersion))
		return err
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(), before.ID, previousVersion))
	engine.Close()
	dbPath := database.Path()
	require.NoError(t, database.Close())

	database, err = archivedb.Wrap(db.OpenIsolated(t.Context(), dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	assert.Equal(t, previousVersion, database.GetSessionDataVersion(t.Context(), before.ID))
	engine = NewEngine(t.Context(), database, EngineConfig{AgentDirs: agentDirs, Machine: "local"})
	t.Cleanup(engine.Close)
	// The version upgrade must reparse even when the source is unchanged.
	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), before.ID))

	after, err := database.GetSession(t.Context(), before.ID)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, before.FilePath, after.FilePath)
	msgs, err := database.GetAllMessages(t.Context(), before.ID)
	require.NoError(t, err)
	var calls []string
	for _, msg := range msgs {
		for _, call := range msg.ToolCalls {
			calls = append(calls, call.ToolUseID+" "+call.ToolName)
		}
	}
	assert.Equal(t, []string{"toolu_fetch vscode_fetchWebPage_internal"}, calls)
}

func TestVSCodeCopilotEscapedWorkspaceNameResyncDecodes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	uuid := "bbbbbbbb-cccc-dddd-eeee-ffffffffffff"
	hashDir := filepath.Join(root, "workspaceStorage", "abc123")
	dbtest.WriteTestFile(t, filepath.Join(hashDir, "workspace.json"), []byte(`{"folder":"file:///home/me/My%20Project"}`))
	dbtest.WriteTestFile(t, filepath.Join(hashDir, "chatSessions", uuid+".json"), []byte(`{"version":3,"sessionId":"`+uuid+`","creationDate":1786000235709,`+
		`"requests":[{"requestId":"r1","timestamp":1786000291425,"message":{"text":"hi"},"response":[{"value":"hello"}]}]}`))

	database := dbtest.OpenTestDB(t)
	agentDirs := map[parser.AgentType][]string{parser.AgentVSCodeCopilot: {root}}
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: agentDirs, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	page, err := database.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	before := page.Sessions[0]

	// Model a session an earlier release stored with the escaped name.
	const previousVersion = 215
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE sessions SET project = 'My%20Project' WHERE id = ?`, before.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", previousVersion))
		return err
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(), before.ID, previousVersion))
	engine.Close()
	dbPath := database.Path()
	require.NoError(t, database.Close())

	database, err = archivedb.Wrap(db.OpenIsolated(t.Context(), dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine = NewEngine(t.Context(), database, EngineConfig{AgentDirs: agentDirs, Machine: "local"})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)

	after, err := database.GetSession(t.Context(), before.ID)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, "My Project", after.Project)
	assert.Equal(t, before.FilePath, after.FilePath)
}

func TestCopilotTerminalAndTitleUpgrade(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	const terminal = "workspaceStorage/workspace-hash/chatSessions/terminal.json"
	data, err := os.ReadFile("../parser/testdata/data-version-corpus/vscode-copilot/" + terminal)
	require.NoError(t, err)
	dbtest.WriteTestFile(t, filepath.Join(root, terminal), data)
	const named = "session-state/named"
	require.NoError(t, os.CopyFS(filepath.Join(root, named), os.DirFS("../parser/testdata/data-version-corpus/copilot/"+named)))
	cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentVSCodeCopilot: {root}, parser.AgentCopilot: {root}}, Machine: "local"}
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(ctx, database, cfg)
	stats := engine.SyncAll(ctx, nil)
	engine.Close()
	require.Equal(t, 2, stats.Synced)
	const sid = "vscode-copilot:terminal"
	before, err := database.GetSessionFull(ctx, sid)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM tool_result_events;
 UPDATE tool_calls SET result_content='', result_content_length=0;
 UPDATE sessions SET data_version=275,tool_failure_signal_count=0;
 UPDATE sessions SET session_name='"Fix: the login bug"' WHERE agent='copilot';
 PRAGMA user_version=275`)
		return err
	}))
	path := database.Path()
	require.NoError(t, database.Close())
	reopened, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	upgraded := NewEngine(ctx, reopened, cfg)
	t.Cleanup(upgraded.Close)
	require.Equal(t, 2, upgraded.SyncAll(ctx, nil).Synced)
	after, err := reopened.GetSessionFull(ctx, sid)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, before.FilePath, after.FilePath)
	assert.Equal(t, 1, after.ToolFailureSignalCount)
	page, err := reopened.SearchContent(ctx, db.ContentSearchFilter{Pattern: "failed", IncludeOneShot: true, FailedOnly: true, Sources: []string{"tool_result"}})
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	assert.Contains(t, page.Matches[0].Snippet, "test   failed")
	cli, err := reopened.GetSessionFull(ctx, "copilot:named")
	require.NoError(t, err)
	require.NotNil(t, cli)
	assert.Equal(t, new("Fix: the login bug"), cli.SessionName)
}
