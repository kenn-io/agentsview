package sync

import (
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestNativeParserRepositoryTouchExport(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			for _, name := range []string{"app", "lib"} {
				require.NoError(t, os.MkdirAll(filepath.Join(root, name, ".git"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(root, name, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/"+name+".git\n"), 0o644))
			}
			const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229e1"
			const start = "2026-07-28T12:00:00Z"
			const end = "2026-07-28T12:01:00Z"
			sourceRoot := filepath.Join(root, "sources")
			var path, content string
			if agent == parser.AgentClaude {
				path = filepath.Join(sourceRoot, "project", uuid+".jsonl")
				content = testjsonl.JoinJSONL(testjsonl.ClaudeUserJSON("work", start, root), testjsonl.ClaudeAssistantJSON([]map[string]any{
					{"type": "tool_use", "id": "a", "name": "Read", "input": map[string]any{"file_path": filepath.Join(root, "app", "file")}},
					{"type": "tool_use", "id": "b", "name": "Read", "input": map[string]any{"file_path": filepath.Join(root, "lib", "file")}},
				}, end))
			} else {
				path = filepath.Join(sourceRoot, "2026", "07", "28", "rollout-2026-07-28T12-00-00-"+uuid+".jsonl")
				patch := "*** Begin Patch\n*** Update File: app/file\n@@\n-old\n+new\n*** Update File: lib/file\n@@\n-old\n+new\n*** End Patch"
				content = testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(uuid, root, "codex_cli_rs", start), testjsonl.CodexMsgJSON("user", "work", start), testjsonl.CodexFunctionCallArgsJSON("apply_patch", map[string]any{"patch": patch}, end))
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
			provider, ok := parser.NewProvider(agent, parser.ProviderConfig{Roots: []string{sourceRoot}, Machine: "local"})
			require.True(t, ok)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)
			parsed, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			require.Len(t, parsed.Results, 1)
			database := openTestDB(t)
			require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
			engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
			t.Cleanup(engine.Close)
			result := parsed.Results[0].Result
			outcome := engine.writeBatchWithOutcome([]pendingWrite{{sess: result.Session, msgs: result.Messages}}, syncWriteDefault, true)
			require.Equal(t, 1, outcome.writtenSessions)
			require.Zero(t, outcome.failedSessions)
			date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
			day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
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
		})
	}
}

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
	msgs := []db.Message{{ToolCalls: []db.ToolCall{{ToolName: "read", InputJSON: `{"path":"app/missing/file"}`}, {ToolName: "run", InputJSON: `{"workdir":"lib"}`}, {ToolName: "run", InputJSON: `{"command":"cd app"}`}, {ToolName: "read", InputJSON: `{"cwd":"lib","path":"../app/file"}`}}}}
	require.NoError(t, e.observeRepositoryTouches(t.Context(), db.Session{ID: "s", Agent: "codex", Machine: "local", Cwd: root}, msgs))
	assert.Equal(t, []string{"app"}, touchLabels(msgs[0].ToolCalls[0]))
	assert.Equal(t, []string{"lib"}, touchLabels(msgs[0].ToolCalls[1]))
	assert.Empty(t, msgs[0].ToolCalls[2].RepositoryTouches)
	assert.Equal(t, []string{"lib", "app"}, touchLabels(msgs[0].ToolCalls[3]))
	foreign := []db.Message{{ToolCalls: []db.ToolCall{{InputJSON: `{"path":"app"}`}}}}
	require.NoError(t, e.observeRepositoryTouches(t.Context(), db.Session{Agent: "codex", Machine: "foreign", Cwd: root}, foreign))
	assert.Empty(t, foreign[0].ToolCalls[0].RepositoryTouches)
	if runtime.GOOS != "windows" {
		for _, path := range []string{`C:\workspace\file`, "C:/workspace/file"} {
			msgs := []db.Message{{ToolCalls: []db.ToolCall{{FilePath: path}}}}
			require.NoError(t, e.observeRepositoryTouches(t.Context(), db.Session{Agent: "codex", Machine: "local", Cwd: filepath.Join(root, "app")}, msgs))
			assert.Empty(t, msgs[0].ToolCalls[0].RepositoryTouches)
		}
	}
}

func TestRepositoryTouchScopeFailureRetriesSessionWrite(t *testing.T) {
	for _, bulk := range []bool{false, true} {
		t.Run(fmt.Sprint("bulk=", bulk), func(t *testing.T) {
			ctx := t.Context()
			database := openTestDB(t)
			raw, err := sql.Open("sqlite3", database.Path())
			require.NoError(t, err)
			t.Cleanup(func() { _ = raw.Close() })
			var salt string
			require.NoError(t, raw.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='archive_salt'`).Scan(&salt))
			_, err = raw.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key='archive_salt'`)
			require.NoError(t, err)
			engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
			t.Cleanup(engine.Close)
			write := pendingWrite{sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "app"}, msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleUser, Content: "work"}}}
			run := func() writeBatchOutcome {
				if bulk {
					return engine.writeBatchBulkWithOutcomeContext(ctx, []pendingWrite{write}, false)
				}
				return engine.writeBatchWithOutcomeContext(ctx, []pendingWrite{write}, syncWriteDefault, true)
			}
			result := run()
			require.ErrorIs(t, result.err, db.ErrArchiveSaltMissing)
			require.Equal(t, 1, result.failedSessions)
			_, err = raw.ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES('archive_salt',?)`, salt)
			require.NoError(t, err)
			result = run()
			require.NoError(t, result.err)
			assert.Equal(t, 1, result.writtenSessions)
		})
	}
}

func touchLabels(call db.ToolCall) []string {
	var labels []string
	for _, ref := range call.RepositoryTouches {
		labels = append(labels, ref.DisplayLabel)
	}
	return labels
}

func TestSyncRepositoryTouchSurvivesDeletedCheckout(t *testing.T) {
	database := openTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/parent.git\n"), 0o644))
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
	write := pendingWrite{sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(time.Minute), MessageCount: 2, UserMessageCount: 1}, msgs: []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "start", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", HasToolUse: true, Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{
			{ToolUseID: "a", ToolName: "read", InputJSON: fmt.Sprintf(`{"workdir":%q,"file_path":%q}`, filepath.Join(root, "app"), filepath.Join(root, "lib-worktree", "file"))},
		}},
	}}
	outcome := engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
	require.Equal(t, 1, outcome.writtenSessions)
	require.Zero(t, outcome.failedSessions)
	require.NoError(t, os.Remove(filepath.Join(root, "app", ".git", "config")))
	require.NoError(t, os.Remove(filepath.Join(root, "app", ".git")))
	require.NoError(t, os.Remove(filepath.Join(root, "app")))
	require.NoError(t, os.Remove(filepath.Join(root, "lib-worktree", ".git")))
	require.NoError(t, os.Remove(filepath.Join(root, "lib-worktree")))
	engine.projectIdentityCache = nil
	write.msgs[1].Content = "rewritten"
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
}

// reportingBackfillFixture holds one undiscovered checkout and one saved touch.

func TestRepositoryTouchesTranscriptPolicyWorkdir(t *testing.T) {
	database := openTestDB(t)
	database.SetArchiveContent(config.ArchiveContentTranscripts)
	root := t.TempDir()
	checkout := filepath.Join(root, "app")
	require.NoError(t, os.MkdirAll(filepath.Join(checkout, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(checkout, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/app.git\n"), 0o644))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	write := pendingWrite{sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root}, msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleAssistant, Content: "done", ToolCalls: []parser.ParsedToolCall{{ToolUseID: "call", ToolName: "read", InputJSON: fmt.Sprintf(`{"workdir":%q,"file_path":"file"}`, checkout)}}}}}
	outcome := engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
	require.Zero(t, outcome.failedSessions)
	var input, raw sql.NullString
	require.NoError(t, database.Reader().QueryRowContext(t.Context(), `SELECT input_json,repository_touches FROM tool_calls WHERE session_id='s' AND tool_use_id='call'`).Scan(&input, &raw))
	assert.False(t, input.Valid)
	require.True(t, raw.Valid)
	assert.Contains(t, raw.String, "example.com/app")
}

func TestRepositoryTouchesAcquireRemoteWithoutChangingSavedRemote(t *testing.T) {
	database := openTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	write := pendingWrite{sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(3 * time.Minute)}, msgs: []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "first", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "a", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "file"))}}},
	}}
	outcome := engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
	require.Zero(t, outcome.failedSessions)
	require.Equal(t, 1, outcome.writtenSessions)
	configPath := filepath.Join(root, ".git", "config")
	require.NoError(t, os.WriteFile(configPath, []byte("[remote \"origin\"]\nurl = https://example.com/team/app.git\n"), 0o644))
	engine.projectIdentityCache = nil
	write.msgs = append(write.msgs,
		parser.ParsedMessage{Ordinal: 2, Role: parser.RoleUser, Content: "second", Timestamp: start.Add(2 * time.Minute)},
		parser.ParsedMessage{Ordinal: 3, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(3 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "b", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "other"))}}},
	)
	outcome = engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
	require.Zero(t, outcome.failedSessions)
	opts := db.ReportingExportOptions{Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true}
	day, err := database.ExportReportingDay(t.Context(), opts)
	require.NoError(t, err)
	require.Len(t, day.Hours[12].Usage.ByProject, 1)
	assert.Equal(t, int64(30), day.Hours[12].Usage.ByProject[0].OutputTokens)
	assert.Equal(t, "example.com/team/app", day.Hours[12].Joint.Projects[day.Hours[12].Usage.ByProject[0].ProjectKey].Identity.NormalizedRemote)
	require.NoError(t, os.WriteFile(configPath, []byte("[remote \"origin\"]\nurl = https://example.com/team/other.git\n"), 0o644))
	engine.projectIdentityCache = nil
	write.msgs[1].Content = "rewritten again"
	outcome = engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
	require.Zero(t, outcome.failedSessions)
	day, err = database.ExportReportingDay(t.Context(), opts)
	require.NoError(t, err)
	require.Len(t, day.Hours[12].Usage.ByProject, 1)
	assert.Equal(t, int64(30), day.Hours[12].Usage.ByProject[0].OutputTokens)
	assert.Equal(t, "example.com/team/app", day.Hours[12].Joint.Projects[day.Hours[12].Usage.ByProject[0].ProjectKey].Identity.NormalizedRemote)
}

func TestRepositoryTouchLocalChildDoesNotBecomeParent(t *testing.T) {
	database := openTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/team/parent.git\n"), 0o644))
	child := filepath.Join(root, "child")
	require.NoError(t, os.MkdirAll(filepath.Join(child, ".git"), 0o755))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	write := pendingWrite{sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(time.Minute)}, msgs: []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "work", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "a", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(child, "file"))}}},
	}}
	outcome := engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
	require.Zero(t, outcome.failedSessions)
	require.NoError(t, os.Remove(filepath.Join(child, ".git")))
	engine.projectIdentityCache = nil
	write.msgs[1].Content = "rewritten"
	outcome = engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
	require.Zero(t, outcome.failedSessions)
	day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
	require.NoError(t, err)
	require.Len(t, day.Hours[12].Usage.ByProject, 1)
	assert.Equal(t, "Local repository", day.Hours[12].Usage.ByProject[0].Project)
}
