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
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

func TestReviewIncrementalRemotePromotion(t *testing.T) {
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
	day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
	require.NoError(t, err)
	found := false
	for _, row := range day.Hours[12].Usage.ByProject {
		entry := day.Hours[12].Joint.Projects[row.ProjectKey]
		if entry.Identity != nil && entry.Identity.NormalizedRemote == "example.com/team/app" {
			require.Equal(t, int64(30), row.OutputTokens)
			found = true
		}
	}
	require.True(t, found, "remote app missing")
	require.Len(t, day.Hours[12].Usage.ByProject, 2)
}

func TestReviewUsageOnlyRepositoryAccounting(t *testing.T) {
	database := openTestDB(t)
	database.SetArchiveContent(config.ArchiveContentUsage)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	root := t.TempDir()
	for _, name := range []string{"app", "lib"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, name, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, name, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/"+name+".git\n"), 0o644))
	}
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local", ArchiveContent: config.ArchiveContentUsage})
	t.Cleanup(engine.Close)
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	msgs := []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "first", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "a", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "app", "file"))}}},
		{Ordinal: 2, Role: parser.RoleUser, Content: "second", Timestamp: start.Add(2 * time.Minute)},
		{Ordinal: 3, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(3 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "b", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "lib", "file"))}}},
	}
	outcome := engine.writeBatchWithOutcome([]pendingWrite{{sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(3 * time.Minute)}, msgs: msgs}}, syncWriteDefault, true)
	require.Zero(t, outcome.failedSessions)
	day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
	require.NoError(t, err)
	totals := map[string]int64{}
	for _, row := range day.Hours[12].Usage.ByProject {
		totals[row.Project] = row.OutputTokens
	}
	require.Equal(t, map[string]int64{"app": 10, "lib": 20}, totals)
}

func TestUsageOnlyRepositoryTouchSurvivesDeletedCheckout(t *testing.T) {
	database := openTestDB(t)
	database.SetArchiveContent(config.ArchiveContentUsage)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	root := t.TempDir()
	checkout := filepath.Join(root, "app")
	require.NoError(t, os.MkdirAll(filepath.Join(checkout, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(checkout, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/app.git\n"), 0o644))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local", ArchiveContent: config.ArchiveContentUsage})
	t.Cleanup(engine.Close)
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	messages := []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "private prompt", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "private response", Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "private-call-id", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(checkout, "private-file"))}}},
	}
	messages[1].ToolCalls = append([]parser.ParsedToolCall{{ToolName: "Read"}}, messages[1].ToolCalls...)
	session := parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(time.Minute)}
	write := func() {
		outcome := engine.writeBatchWithOutcome([]pendingWrite{{sess: session, msgs: messages}}, syncWriteDefault, true)
		require.Zero(t, outcome.failedSessions)
	}
	check := func() {
		day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
		require.NoError(t, err)
		totals := map[string]int64{}
		for _, row := range day.Hours[12].Usage.ByProject {
			totals[row.Project] = row.OutputTokens
		}
		require.Equal(t, map[string]int64{"app": 10}, totals)
	}
	write()
	check()
	var toolName, toolID, input, path, result string
	var count int
	require.NoError(t, database.Reader().QueryRowContext(t.Context(), `SELECT COUNT(*), COALESCE(MAX(tool_name),''), COALESCE(MAX(tool_use_id),''), COALESCE(MAX(input_json),''), COALESCE(MAX(file_path),''), COALESCE(MAX(result_content),'') FROM tool_calls WHERE session_id='s'`).Scan(&count, &toolName, &toolID, &input, &path, &result))
	require.Equal(t, 1, count)
	require.Empty(t, toolName)
	require.Regexp(t, `^touch:[0-9a-f]{64}$`, toolID)
	require.Empty(t, input)
	require.Empty(t, path)
	require.Empty(t, result)
	require.NoError(t, os.Remove(filepath.Join(checkout, ".git", "config")))
	require.NoError(t, os.Remove(filepath.Join(checkout, ".git")))
	require.NoError(t, os.Remove(checkout))
	engine.projectIdentityCache = nil
	messages[0].Ordinal = 2
	messages[1].Ordinal = 3
	write()
	check()
}
