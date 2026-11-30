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

func TestRepositoryTouchesSurviveDeletedCheckoutWithMissingOrRepeatedCallID(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex} {
		for _, callID := range []string{"", "reused"} {
			for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
				t.Run(fmt.Sprintf("%s/call_id=%q/%s", agent, callID, policy), func(t *testing.T) {
					database := openTestDB(t)
					database.SetArchiveContent(policy)
					require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
					root := t.TempDir()
					for _, name := range []string{"app", "lib"} {
						repo := filepath.Join(root, name)
						require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
						require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/"+name+".git\n"), 0o644))
					}
					engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
					t.Cleanup(engine.Close)
					start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
					messages := []parser.ParsedMessage{
						{Ordinal: 0, Role: parser.RoleUser, Content: "first", Timestamp: start},
						{Ordinal: 1, Role: parser.RoleAssistant, Content: "first reply", Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: callID, ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "app", "file"))}}},
						{Ordinal: 2, Role: parser.RoleUser, Content: "second", Timestamp: start.Add(2 * time.Minute)},
						{Ordinal: 3, Role: parser.RoleAssistant, Content: "second reply", Timestamp: start.Add(3 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: callID, ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "lib", "file"))}}},
					}
					write := pendingWrite{sess: parser.ParsedSession{ID: "s", Agent: agent, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(3 * time.Minute)}, msgs: messages}
					result := engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
					require.Zero(t, result.failedSessions)
					opts := db.ReportingExportOptions{Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true}
					totals := func() map[string]int64 {
						day, err := database.ExportReportingDay(t.Context(), opts)
						require.NoError(t, err)
						result := map[string]int64{}
						for _, row := range day.Hours[12].Usage.ByProject {
							result[row.Project] = row.OutputTokens
						}
						return result
					}
					require.Equal(t, map[string]int64{"app": 10, "lib": 20}, totals())
					for _, name := range []string{"app", "lib"} {
						require.NoError(t, os.Remove(filepath.Join(root, name, ".git", "config")))
						require.NoError(t, os.Remove(filepath.Join(root, name, ".git")))
						require.NoError(t, os.Remove(filepath.Join(root, name)))
					}
					engine.projectIdentityCache = nil
					write.msgs[1].Content = "rewritten"
					result = engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
					require.Zero(t, result.failedSessions)
					require.Equal(t, map[string]int64{"app": 10, "lib": 20}, totals())
				})
			}
		}
	}
	t.Run("linked worktree", checkLinkedWorktreeTouchSurvivesDeletedCheckout)
	t.Run("policy switch and moved ordinal", checkMovedUsageTouchSurvivesDeletedCheckout)
}
