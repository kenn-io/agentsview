package sync_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestSyncSubagentFolders(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		agent                                                parser.AgentType
		main, child, parentID, childID, transcript, followup string
	}{
		{parser.AgentGemini, "tmp/atlas/chats/session-parent01.jsonl", "tmp/atlas/chats/parent01/worker01.jsonl", "gemini:parent01", "gemini:worker01", `{"sessionId":"ID","projectHash":"atlas","startTime":"2026-12-20T13:30:00Z"}
{"id":"u1","timestamp":"2026-12-20T13:30:01Z","type":"user","content":"TASK"}
{"id":"a1","timestamp":"2026-12-20T13:30:02Z","type":"gemini","content":"Done","tokens":{"input":10,"output":20}}`, `{"id":"u2","timestamp":"2026-12-20T13:31:00Z","type":"user","content":"followup"}`},
		{parser.AgentQwen, "atlas/chats/parent01.jsonl", "atlas/subagents/parent01/agent-1.jsonl", "qwen:parent01", "qwen:parent01:subagent:agent-1", `{"sessionId":"parent01","timestamp":"2026-12-20T13:20:00Z","type":"user","message":{"role":"user","parts":[{"text":"TASK"}]}}
{"sessionId":"parent01","timestamp":"2026-12-20T13:20:01Z","type":"assistant","message":{"role":"model","parts":[{"text":"Done"}]},"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":20}}`, `{"type":"user","message":{"role":"user","parts":[{"text":"followup"}]}}`},
		{parser.AgentKimi, "atlas/parent01/wire.jsonl", "atlas/parent01/subagents/worker01/wire.jsonl", "kimi:atlas:parent01", "kimi:atlas:subagents:parent01:worker01", `{"type":"metadata","protocol_version":"1.3"}
{"timestamp":1797771600,"message":{"type":"TurnBegin","payload":{"user_input":[{"type":"text","text":"TASK"}]}}}
{"timestamp":1797771601,"message":{"type":"ContentPart","payload":{"type":"text","text":"Done"}}}
{"timestamp":1797771602,"message":{"type":"StatusUpdate","payload":{"context_tokens":10,"token_usage":{"output":20}}}}`, `{"timestamp":1797771603,"message":{"type":"TurnBegin","payload":{"user_input":[{"type":"text","text":"followup"}]}}}`},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			write := func(path, id, task string) {
				path = filepath.Join(root, path)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				body := strings.NewReplacer("ID", id, "TASK", task).Replace(tc.transcript)
				require.NoError(t, os.WriteFile(path, []byte(body+"\n"), 0o600))
			}
			write(tc.main, "parent01", "Main task")
			write(tc.child, "worker01", "subtaskneedle")
			d := dbtest.OpenTestDB(t)
			e := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, Machine: "local"})
			t.Cleanup(e.Close)
			stats := e.SyncAll(t.Context(), nil)
			require.Equal(t, 2, stats.Synced)
			parent, err := d.GetSession(t.Context(), tc.parentID)
			require.NoError(t, err)
			require.NotNil(t, parent)
			assert.Nil(t, parent.ParentSessionID)
			assert.Equal(t, 20, parent.TotalOutputTokens)
			child, err := d.GetSession(t.Context(), tc.childID)
			require.NoError(t, err)
			require.NotNil(t, child)
			assert.Equal(t, &tc.parentID, child.ParentSessionID)
			assert.Equal(t, 20, child.TotalOutputTokens)
			check := func(query string) {
				page, err := d.Search(t.Context(), db.SearchFilter{Query: query})
				require.NoError(t, err)
				require.Len(t, page.Results, 1)
				assert.Equal(t, tc.childID, page.Results[0].SessionID)
			}
			check("subtaskneedle")
			path := filepath.Join(root, tc.child)
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			require.NoError(t, err)
			_, err = f.WriteString(tc.followup + "\n")
			require.NoError(t, f.Close())
			require.NoError(t, err)
			e.SyncPaths([]string{path})
			check("followup")
			require.NoError(t, e.SyncSingleSession(tc.childID))
		})
	}
}

func TestSyncQwenLateUsage(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "atlas", "subagents", "parent01", "agent-1.jsonl")
	const id = "qwen:parent01:subagent:agent-1"
	const tool = `{"sessionId":"parent01","type":"assistant","message":{"role":"model","parts":[{"functionCall":{"name":"read","args":{}}}]}}` + "\n"
	const usage = `{"sessionId":"parent01","type":"assistant","message":{"role":"model","parts":[]},"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":12}}` + "\n"
	dbtest.WriteTestFile(t, path, []byte(tool))
	d := dbtest.OpenTestDB(t)
	e := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentQwen: {root}}, Machine: "local"})
	t.Cleanup(e.Close)
	require.Equal(t, 1, e.SyncAll(t.Context(), nil).Synced)
	messages, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Zero(t, messages[0].OutputTokens)
	_, err = d.PinMessage(t.Context(), id, messages[0].ID, new("Keep this call"))
	require.NoError(t, err)

	dbtest.WriteTestFile(t, path, []byte(tool+usage))
	require.NoError(t, e.SyncPathsContext(t.Context(), []string{path}))
	messages, err = d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, 12, messages[0].OutputTokens)
	session, err := d.GetSession(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 12, session.TotalOutputTokens)
	pins, err := d.ListPinnedMessages(t.Context(), id, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, messages[0].ID, pins[0].MessageID)
}

func TestSyncQwenShorterChat(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "atlas", "chats", "parent01.jsonl")
	const reply = `{"sessionId":"parent01","type":"assistant","message":{"role":"model","parts":[{"text":"Done"}]}}` + "\n"
	const followup = `{"sessionId":"parent01","type":"user","message":{"role":"user","parts":[{"text":"followup"}]}}` + "\n"
	dbtest.WriteTestFile(t, path, []byte(reply+followup))
	d := dbtest.OpenTestDB(t)
	e := sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentQwen: {root}}, Machine: "local"})
	t.Cleanup(e.Close)
	require.Equal(t, 1, e.SyncAll(t.Context(), nil).Synced)

	dbtest.WriteTestFile(t, path, []byte(reply))
	require.NoError(t, e.SyncPathsContext(t.Context(), []string{path}))
	messages, err := d.GetAllMessages(t.Context(), "qwen:parent01")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "followup", messages[1].Content)
}
