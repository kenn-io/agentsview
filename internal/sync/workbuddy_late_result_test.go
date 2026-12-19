package sync

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestWorkBuddyLateToolResultReplacesStoredCall(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "demo")
	require.NoError(t, os.MkdirAll(project, 0o755))
	task := "11111111-2222-4333-8444-555555555555"
	path := filepath.Join(project, task+".jsonl")
	initial := "{\"sessionId\":\"" + task + "\",\"id\":\"1\",\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"read\"}],\"timestamp\":1796083200000}\n" +
		"{\"sessionId\":\"" + task + "\",\"id\":\"2\",\"type\":\"function_call\",\"callId\":\"call-1\",\"name\":\"Read\",\"arguments\":\"{}\",\"timestamp\":1796083200001}\n"
	result := "{\"sessionId\":\"" + task + "\",\"id\":\"3\",\"type\":\"function_call_result\",\"callId\":\"call-1\",\"name\":\"Read\",\"status\":\"completed\",\"output\":{\"type\":\"text\",\"text\":\"late result\"},\"timestamp\":1796083200002}\n"
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
	base := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, base, base))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs:                  map[parser.AgentType][]string{parser.AgentWorkBuddy: {root}},
		Machine:                    "local",
		DisableSignalRecomputation: true,
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	sid := "workbuddy:" + task
	before, err := database.GetAllMessages(t.Context(), sid)
	require.NoError(t, err)
	require.Len(t, before, 2)
	require.Len(t, before[1].ToolCalls, 1)
	require.Empty(t, before[1].ToolCalls[0].ResultContent)

	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = file.WriteString(result)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	require.NoError(t, os.Chtimes(path, base.Add(time.Minute), base.Add(time.Minute)))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	after, err := database.GetAllMessages(t.Context(), sid)
	require.NoError(t, err)
	require.Len(t, after, 2)
	require.Len(t, after[1].ToolCalls, 1)
	require.Equal(t, "late result", after[1].ToolCalls[0].ResultContent)
	require.Equal(t, len("late result"), after[1].ToolCalls[0].ResultContentLength)

	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	repeated, err := database.GetAllMessages(t.Context(), sid)
	require.NoError(t, err)
	require.Len(t, repeated, 2)
	require.Len(t, repeated[1].ToolCalls, 1)
	require.Equal(t, "late result", repeated[1].ToolCalls[0].ResultContent)
}
