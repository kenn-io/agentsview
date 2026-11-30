package sync

import (
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestIncrementalRepositoryTouchRemotePromotion(t *testing.T) {
	database := openTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	root := t.TempDir()
	for _, name := range []string{"app", "lib"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, name, ".git"), 0o755))
	}
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	first := []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "first", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "a", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "app", "file"))}}},
	}
	outcome := engine.writeBatchWithOutcome([]pendingWrite{{sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(time.Minute)}, msgs: first}}, syncWriteDefault, true)
	require.Zero(t, outcome.failedSessions)
	require.NoError(t, os.WriteFile(filepath.Join(root, "app", ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/team/app.git\n"), 0o644))
	engine.Close()
	engine = NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	more := []parser.ParsedMessage{
		{Ordinal: 2, Role: parser.RoleUser, Content: "second", Timestamp: start.Add(2 * time.Minute)},
		{Ordinal: 3, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(3 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "b", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "app", "other"))}}},
		{Ordinal: 4, Role: parser.RoleUser, Content: "third", Timestamp: start.Add(4 * time.Minute)},
		{Ordinal: 5, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(5 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":5}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "c", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "lib", "file"))}}},
	}
	require.NoError(t, engine.writeIncremental(t.Context(), &incrementalUpdate{agent: parser.AgentCodex, sessionID: "s", machine: "local", cwd: root, msgs: more, msgCount: 6, userMsgCount: 3, endedAt: start.Add(5 * time.Minute)}))
	touches := storedRepositoryTouches(t, database, "s")
	require.Len(t, touches, 3)
	require.Contains(t, touches[1], "example.com/team/app")
	require.Contains(t, touches[3], "example.com/team/app")
	require.Contains(t, touches[5], "Local repository")
}

func TestUsageOnlyFullRebuildKeepsSavedRepository(t *testing.T) {
	for _, original := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		for _, situation := range []string{"changed", "deleted", "orphan"} {
			t.Run(fmt.Sprintf("%s/%s", original, situation), func(t *testing.T) {
				ctx := t.Context()
				root := t.TempDir()
				checkout := filepath.Join(root, "app")
				sources := filepath.Join(root, "sources")
				require.NoError(t, os.MkdirAll(filepath.Join(checkout, ".git"), 0o755))
				gitConfig := filepath.Join(checkout, ".git", "config")
				require.NoError(t, os.WriteFile(gitConfig, []byte("[remote \"origin\"]\nurl = https://example.com/app.git\n"), 0o644))
				source := filepath.Join(sources, "project", "session.jsonl")
				require.NoError(t, os.MkdirAll(filepath.Dir(source), 0o755))
				body := testjsonl.JoinJSONL(testjsonl.ClaudeUserJSON("private prompt", "2026-07-28T12:00:00Z", root), testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "tool_use", "id": "call", "name": "Read", "input": map[string]any{"file_path": filepath.Join(checkout, "file")}}}, "2026-07-28T12:01:00Z"))
				require.NoError(t, os.WriteFile(source, []byte(body), 0o644))
				expectedSynced := 1
				if situation == "orphan" {
					require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(source), "other.jsonl"), []byte(body), 0o644))
					expectedSynced = 2
				}
				database := openTestDB(t)
				database.SetArchiveContent(original)
				require.NoError(t, database.ConfigureArtifactLocalMachine(ctx, "0123456789abcdef0123456789abcdef"))
				engine := NewEngine(ctx, database, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {sources}}})
				t.Cleanup(engine.Close)
				require.Equal(t, expectedSynced, engine.SyncAll(ctx, nil).Synced)
				database.SetArchiveContent(config.ArchiveContentUsage)
				switch situation {
				case "deleted":
					require.NoError(t, os.Remove(gitConfig))
					require.NoError(t, os.Remove(filepath.Join(checkout, ".git")))
					require.NoError(t, os.Remove(checkout))
				case "orphan":
					require.NoError(t, os.Remove(source))
				default:
					require.NoError(t, os.WriteFile(gitConfig, []byte("[remote \"origin\"]\nurl = https://example.com/changed.git\n"), 0o644))
				}
				engine.projectIdentityCache = nil
				result := engine.ResyncAll(ctx, nil)
				require.False(t, result.Aborted)
				var raw string
				require.NoError(t, database.Reader().QueryRowContext(ctx, `SELECT repository_touches FROM tool_calls WHERE session_id='session'`).Scan(&raw))
				require.Contains(t, raw, "example.com/app")
				require.NotContains(t, raw, "example.com/changed")
			})
		}
	}
}
