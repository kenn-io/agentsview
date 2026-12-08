package sync

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestSyncFiltersBlockedResultsOnce(t *testing.T) {
	root := t.TempDir()
	id := "019eb791-cf7d-75c1-8439-9ed74c1229e1"
	path := filepath.Join(root, "2026", "08", "31", "rollout-2026-08-31T10-00-00-"+id+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(id, t.TempDir(), "codex_cli_rs", "2026-08-31T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", "example prompt", "2026-08-31T10:00:01Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "call-a", map[string]any{"cmd": "echo example"}, "2026-08-31T10:00:02Z"),
		testjsonl.CodexFunctionCallOutputJSON("call-a", "example output", "2026-08-31T10:00:03Z"),
	)), 0o600))
	database := openTestDB(t)
	var filtered atomic.Int64
	database.SetBlockedResultFilter(func(messages []db.Message) []db.Message {
		filtered.Add(1)
		return messages
	}, nil)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs:               map[parser.AgentType][]string{parser.AgentCodex: {root}},
		BlockedResultCategories: []string{"Bash"},
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	ids, err := database.ListSessionIDsByFilePath(t.Context(), path, "codex")
	require.NoError(t, err)
	require.Len(t, ids, 1)
	messages, err := database.GetAllMessages(t.Context(), ids[0])
	require.NoError(t, err)
	var calls []db.ToolCall
	for _, message := range messages {
		calls = append(calls, message.ToolCalls...)
	}
	require.Len(t, calls, 1)
	assert.Empty(t, calls[0].ResultContent)
	assert.Equal(t, len("example output"), calls[0].ResultContentLength)
	assert.Zero(t, filtered.Load())
}
