package sourcefile

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestIncrementalRepositoryTouchKeepsSavedLocalKeys(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	root := t.TempDir()
	for _, name := range []string{"app", "lib"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, name, ".git"), 0o755))
	}
	processor := newTestProcessor(t, database, testConfig{Machine: "local"})
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	first := []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "first", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "a", ToolName: "Read", InputJSON: fmt.Sprintf(`{"workdir":%q,"file_path":%q}`, filepath.Join(root, "app"), filepath.Join(root, "lib", "file"))}}},
	}
	outcome := processor.Writer.WriteBatchWithOutcome([]sessionwrite.PendingWrite{{Sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(time.Minute)}, Msgs: first}}, sessionwrite.ModeDefault, true)
	require.Zero(t, outcome.FailedSessions)
	require.NoError(t, os.WriteFile(filepath.Join(root, "app", ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/team/app.git\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "lib", ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/team/lib.git\n"), 0o644))
	processor.Writer.SignalSched.Stop()
	processor = newTestProcessor(t, database, testConfig{Machine: "local"})
	more := []parser.ParsedMessage{
		{Ordinal: 2, Role: parser.RoleUser, Content: "second", Timestamp: start.Add(2 * time.Minute)},
		{Ordinal: 3, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(3 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "b", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "lib", "other"))}, {ToolUseID: "b2", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "lib", "again"))}}},
		{Ordinal: 4, Role: parser.RoleUser, Content: "third", Timestamp: start.Add(4 * time.Minute)},
		{Ordinal: 5, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(5 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":5}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "c", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "app", "file"))}}},
	}
	require.NoError(t, processor.Writer.WriteIncremental(t.Context(), &sessionwrite.IncrementalUpdate{Agent: parser.AgentCodex, SessionID: "s", Machine: "local", Cwd: root, Msgs: more, MsgCount: 6, UserMsgCount: 3, EndedAt: start.Add(5 * time.Minute)}))
	touches := syncfixture.StoredRepositoryTouches(t, database, "s")
	require.Len(t, touches, 3)
	var early []export.ProjectReference
	require.NoError(t, json.Unmarshal([]byte(touches[1]), &early))
	require.Len(t, early, 2)
	// A saved local key could stand for another spelling of the folder, so a
	// remote found later does not claim it.
	require.Equal(t, export.ProjectKindMachineRoot, early[0].Identity.Kind)
	require.Equal(t, export.ProjectKindMachineRoot, early[1].Identity.Kind)
	require.Contains(t, touches[3], "example.com/team/lib")
	require.Contains(t, touches[5], "example.com/team/app")
}
