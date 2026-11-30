package sync

import (
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

func TestObserveRepositoryTouches(t *testing.T) {
	database := openTestDB(t)
	root := t.TempDir()
	for _, name := range []string{"app", "lib"} {
		repo := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/"+name+".git\n"), 0o644))
	}
	e := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	defer e.Close()
	for _, agent := range []string{"claude", "codex"} {
		msgs := []db.Message{{ToolCalls: []db.ToolCall{{ToolName: "read", InputJSON: `{"path":"app/missing/file"}`}, {ToolName: "run", InputJSON: `{"workdir":"lib"}`}, {ToolName: "run", InputJSON: `{"command":"cd app"}`}}}}
		e.observeRepositoryTouches(t.Context(), db.Session{ID: "s", Agent: agent, Machine: "local", Cwd: root}, msgs)
		require.NotNil(t, msgs[0].ToolCalls[0].RepositoryTouch)
		require.NotNil(t, msgs[0].ToolCalls[1].RepositoryTouch)
		assert.Equal(t, "app", msgs[0].ToolCalls[0].RepositoryTouch.Project)
		assert.Equal(t, "lib", msgs[0].ToolCalls[1].RepositoryTouch.Project)
		assert.Nil(t, msgs[0].ToolCalls[2].RepositoryTouch)
	}
	foreign := []db.Message{{ToolCalls: []db.ToolCall{{InputJSON: `{"path":"app"}`}}}}
	e.observeRepositoryTouches(t.Context(), db.Session{Agent: "codex", Machine: "foreign", Cwd: root}, foreign)
	assert.Nil(t, foreign[0].ToolCalls[0].RepositoryTouch)
}

func TestSyncRepositoryTouchSurvivesDeletedCheckout(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			database := openTestDB(t)
			require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, "app", ".git"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, "app", ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/app.git\n"), 0o644))
			gitDir := filepath.Join(root, "lib", ".git")
			linkedGitDir := filepath.Join(gitDir, "worktrees", "lib")
			require.NoError(t, os.MkdirAll(linkedGitDir, 0o755))
			require.NoError(t, os.Mkdir(filepath.Join(root, "lib-worktree"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(gitDir, "config"), []byte("[remote \"origin\"]\nurl = https://example.com/lib.git\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(root, "lib-worktree", ".git"), []byte("gitdir: "+linkedGitDir+"\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(linkedGitDir, "commondir"), []byte("../..\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(linkedGitDir, "HEAD"), []byte("ref: refs/heads/feature\n"), 0o644))
			engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
			t.Cleanup(engine.Close)
			start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
			write := pendingWrite{sess: parser.ParsedSession{ID: "s", Agent: agent, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(time.Minute), MessageCount: 2, UserMessageCount: 1}, msgs: []parser.ParsedMessage{
				{Ordinal: 0, Role: parser.RoleUser, Content: "start", Timestamp: start},
				{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", HasToolUse: true, Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{
					{ToolUseID: "a", ToolName: "read", InputJSON: `{"path":"app/file"}`},
					{ToolUseID: "b", ToolName: "read", InputJSON: `{"path":"lib-worktree/file"}`},
				}},
			}}
			outcome := engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
			require.Equal(t, 1, outcome.writtenSessions)
			require.Zero(t, outcome.failedSessions)
			require.NoError(t, os.Remove(filepath.Join(root, "lib-worktree", ".git")))
			require.NoError(t, os.Remove(filepath.Join(root, "lib-worktree")))
			engine.disableProjectDiscovery = true
			engine.projectIdentityCache = nil
			outcome = engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
			require.Equal(t, 1, outcome.writtenSessions)
			require.Zero(t, outcome.failedSessions)
			day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
			require.NoError(t, err)
			var app, lib bool
			for _, entry := range day.Hours[12].Joint.Projects {
				if entry.DisplayLabel == "app" {
					app = true
				}
				if entry.DisplayLabel == "lib" {
					lib = true
				}
			}
			assert.True(t, app)
			assert.True(t, lib)
			for _, row := range day.Hours[12].Usage.ByProject {
				if row.OutputTokens == 10 {
					assert.Equal(t, "lib", row.Project)
					return
				}
			}
			t.Fatal("missing reply usage")
		})
	}
}
