package sync

import (
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func storedRepositoryTouches(t *testing.T, database *db.DB, sessionID string) map[int]string {
	t.Helper()
	rows, err := database.Reader().QueryContext(t.Context(), `SELECT m.ordinal,t.repository_touches FROM tool_calls t JOIN messages m ON m.id=t.message_id WHERE t.session_id=? AND t.repository_touches IS NOT NULL`, sessionID)
	require.NoError(t, err)
	defer rows.Close()
	result := map[int]string{}
	for rows.Next() {
		var ordinal int
		var raw string
		require.NoError(t, rows.Scan(&ordinal, &raw))
		result[ordinal] = raw
	}
	require.NoError(t, rows.Err())
	return result
}

func rewriteRepositoryTouch(t *testing.T, engine *Engine, write pendingWrite, ordinal int) {
	t.Helper()
	engine.projectIdentityCache = nil
	write.msgs[ordinal].Content += " rewritten"
	outcome := engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
	require.Equal(t, 1, outcome.writtenSessions)
	require.Zero(t, outcome.failedSessions)
}

func TestRepositoryTouchesRetainDeletedCheckouts(t *testing.T) {
	t.Run("without call ID", checkRepositoryTouchesWithoutCallID)
	t.Run("linked worktree", checkLinkedWorktreeTouch)
	t.Run("local child", checkLocalChildTouch)
	t.Run("nested checkout", checkNestedCheckoutTouch)
}

func TestNativeParserRepositoryTouches(t *testing.T) {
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
			provider, ok := providers.New(agent, parser.ProviderConfig{Roots: []string{sourceRoot}, Machine: "local"})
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
			rows, err := database.Reader().QueryContext(t.Context(), `SELECT repository_touches FROM tool_calls WHERE session_id=? ORDER BY call_index`, result.Session.ID)
			require.NoError(t, err)
			defer rows.Close()
			var touches []string
			for rows.Next() {
				var raw string
				require.NoError(t, rows.Scan(&raw))
				touches = append(touches, raw)
			}
			require.NoError(t, rows.Err())
			require.Len(t, touches, 2)
			assert.Contains(t, touches[0], "example.com/app")
			assert.Contains(t, touches[1], "example.com/lib")
		})
	}
}

func TestConversationExportRepositoryTouches(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			t.Parallel()
			checkConversationRepositoryTouches(t, agent)
		})
	}
}

func checkConversationRepositoryTouches(t *testing.T, agent parser.AgentType) {
	t.Helper()
	root := t.TempDir()
	for _, name := range []string{"app", "lib", "payments"} {
		dir := filepath.Join(root, name, ".git")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config"), []byte("[remote \"origin\"]\nurl = https://example.com/"+name+".git\n"), 0o644))
	}
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229e1"
	sourceRoot := filepath.Join(root, "sources")
	app := filepath.Join(root, "app")
	path := filepath.Join(sourceRoot, "project", uuid+".jsonl")
	content := testjsonl.JoinJSONL(testjsonl.ClaudeUserJSON("work", "2026-07-28T12:00:00Z", app), testjsonl.ClaudeAssistantJSON([]map[string]any{
		{"type": "tool_use", "id": "a", "name": "Bash", "input": map[string]any{"command": "cat ../lib/file; cd ../payments && cat secret.go"}},
		{"type": "tool_use", "id": "b", "name": "Edit", "input": map[string]any{"file_path": filepath.Join(root, "app", "file")}},
		{"type": "tool_use", "id": "c", "name": "Edit", "input": map[string]any{"file_path": filepath.Join(root, "lib", "file")}},
	}, "2026-07-28T12:01:00Z"))
	if agent == parser.AgentCodex {
		path = filepath.Join(sourceRoot, "2026", "07", "28", "rollout-2026-07-28T12-00-00-"+uuid+".jsonl")
		content = testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(uuid, app, "codex_cli_rs", "2026-07-28T12:00:00Z"), testjsonl.CodexMsgJSON("user", "work", "2026-07-28T12:00:00Z"), testjsonl.CodexFunctionCallArgsJSON("exec_command", map[string]any{"cmd": "git -C ../payments log"}, "2026-07-28T12:01:00Z"))
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	provider, ok := providers.New(agent, parser.ProviderConfig{Roots: []string{sourceRoot}, Machine: "local"})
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
	page, err := database.ExportConversationChanges(t.Context(), db.ConversationExportOptions{ToolSummaries: true, Repositories: true})
	require.NoError(t, err)
	var refs []export.ProjectReference
	for _, change := range page.Changes {
		if change.Type == "tool_summary" {
			refs = change.Repositories
		}
	}
	if agent == parser.AgentClaude {
		require.Len(t, refs, 3)
		assert.Equal(t, "app", refs[0].DisplayLabel)
		assert.Equal(t, "lib", refs[1].DisplayLabel)
	} else {
		require.Len(t, refs, 1)
	}
	assert.Equal(t, "payments", refs[len(refs)-1].DisplayLabel)
	encoded, err := json.Marshal(refs)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), `"shell"`)
	var streamed []export.ProjectReference
	err = database.ExportConversationSession(t.Context(), db.ConversationSessionOptions{SessionID: result.Session.ID, ToolSummaries: true, Repositories: true}, func(record any) error {
		if change, ok := record.(db.ConversationSessionChange); ok && change.Type == "tool_summary" {
			streamed = change.Repositories
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, refs, streamed)
}

func TestConversationRepositoryWithholdsLocalWorktrees(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	root := t.TempDir()
	repo, worktree := filepath.Join(root, "repo"), filepath.Join(root, "worktree")
	gitDir := filepath.Join(repo, ".git")
	linked := filepath.Join(gitDir, "worktrees", "branch")
	require.NoError(t, os.MkdirAll(linked, 0o755))
	require.NoError(t, os.Mkdir(worktree, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+linked+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(linked, "commondir"), []byte("../..\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(linked, "HEAD"), []byte("ref: refs/heads/feature\n"), 0o644))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	write := pendingWrite{sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root, StartedAt: start}, msgs: []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "work", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", Timestamp: start, ToolCalls: []parser.ParsedToolCall{{ToolUseID: "a", ToolName: "Read", InputJSON: fmt.Sprintf(`{"workdir":%q,"file_path":%q}`, repo, filepath.Join(worktree, "file"))}}},
	}}
	outcome := engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
	require.Equal(t, 1, outcome.writtenSessions)
	require.Zero(t, outcome.failedSessions)
	var refs []export.ProjectReference
	require.NoError(t, json.Unmarshal([]byte(storedRepositoryTouches(t, database, "s")[1]), &refs))
	require.Len(t, refs, 2)
	require.Equal(t, refs[0].Identity.Key, refs[1].Identity.Key)
	require.NotEqual(t, refs[0].Identity.RootKey, refs[1].Identity.RootKey)
	page, err := database.ExportConversationChanges(t.Context(), db.ConversationExportOptions{ToolSummaries: true, Repositories: true})
	require.NoError(t, err)
	for _, change := range page.Changes {
		if change.Type == "tool_summary" {
			assert.Empty(t, change.Repositories, "a stored local touch is not evidence of the folder the call ran in")
			return
		}
	}
	require.FailNow(t, "missing tool summary")
}

func TestObserveRepositoryTouches(t *testing.T) {
	t.Parallel()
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
	assert.True(t, msgs[0].ToolCalls[0].RepositoryTouches[0].PathExact)
	assert.Equal(t, []string{"lib"}, touchLabels(msgs[0].ToolCalls[1]))
	assert.Empty(t, msgs[0].ToolCalls[2].RepositoryTouches)
	assert.Equal(t, []string{"lib", "app"}, touchLabels(msgs[0].ToolCalls[3]))
	session := db.Session{Agent: "claude", Machine: "local", Cwd: filepath.Join(root, "app")}
	for _, tc := range []struct {
		agent string
		call  db.ToolCall
	}{
		{"claude", db.ToolCall{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"cat ./file; cd ../lib; cat ./file"}`}},
		{"codex", db.ToolCall{ToolName: "exec_command", Category: "Bash", InputJSON: `{"workdir":"..","cmd":"cat lib/file"}`}},
	} {
		shellSession := session
		shellSession.Agent = tc.agent
		shell := []db.Message{{ToolCalls: []db.ToolCall{tc.call}}}
		require.NoError(t, e.observeRepositoryTouches(t.Context(), shellSession, shell))
		call := shell[0].ToolCalls[0]
		require.Equal(t, []string{"lib"}, touchLabels(call), tc.agent)
		assert.True(t, call.RepositoryTouches[0].Shell, tc.agent)
	}
	database.SetArchiveContent(config.ArchiveContentUsage)
	usage := []db.Message{{ToolCalls: []db.ToolCall{{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"cd ../lib"}`}}}}
	require.NoError(t, e.observeRepositoryTouches(t.Context(), session, usage))
	assert.Empty(t, usage[0].ToolCalls[0].RepositoryTouches)
	database.SetArchiveContent(config.ArchiveContentFull)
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

func TestRepositoryTouchesKeepSeparateRootsForSameRemote(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	root := t.TempDir()
	for _, name := range []string{"work", "target"} {
		path := filepath.Join(root, name, ".git")
		require.NoError(t, os.MkdirAll(path, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(path, "config"), []byte("[remote \"origin\"]\nurl = https://example.com/shared.git\n"), 0o644))
	}
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	write := pendingWrite{sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(time.Minute)}, msgs: []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "work", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "call", ToolName: "Read", InputJSON: fmt.Sprintf(`{"workdir":%q,"file_path":%q}`, filepath.Join(root, "work"), filepath.Join(root, "target", "file"))}}},
	}}
	outcome := engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
	require.Zero(t, outcome.failedSessions)
	var before []export.ProjectReference
	require.NoError(t, json.Unmarshal([]byte(storedRepositoryTouches(t, database, "s")[1]), &before))
	require.Len(t, before, 2)
	assert.NotEqual(t, before[0].Identity.RootKey, before[1].Identity.RootKey)
	require.NoError(t, os.Remove(filepath.Join(root, "target", ".git", "config")))
	require.NoError(t, os.Remove(filepath.Join(root, "target", ".git")))
	require.NoError(t, os.Remove(filepath.Join(root, "target")))
	require.NoError(t, os.WriteFile(filepath.Join(root, "work", ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/changed.git\n"), 0o644))
	rewriteRepositoryTouch(t, engine, write, 1)
	var after []export.ProjectReference
	require.NoError(t, json.Unmarshal([]byte(storedRepositoryTouches(t, database, "s")[1]), &after))
	require.Len(t, after, 2)
	assert.Equal(t, "example.com/changed", after[0].Identity.NormalizedRemote)
	assert.Equal(t, "example.com/shared", after[1].Identity.NormalizedRemote)
	day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
	require.NoError(t, err)
	require.Len(t, day.Hours[12].Usage.ByProject, 1)
	entry := day.Hours[12].Joint.Projects[day.Hours[12].Usage.ByProject[0].ProjectKey]
	require.NotNil(t, entry.Identity)
	assert.Equal(t, "example.com/shared", entry.Identity.NormalizedRemote)
}

func TestRepositoryTouchWorkingDirectoryPrecedence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		input string
		want  string
	}{
		{`{"workdir":"dir a","cwd":"dir b","file_path":"file"}`, "dir a"},
		{`{"workdir":" ","cwd":"dir b","file_path":"file"}`, "dir b"},
		{`{"working_directory":"dir c","file_path":"file"}`, ""},
		{`{"workdir":" dir ","file_path":"file"}`, " dir "},
		{`{"workdir":"dir a","workdir":"dir b","file_path":"file"}`, "dir a"},
	} {
		locations := repositoryTouchLocations("root", db.ToolCall{InputJSON: tc.input})
		if tc.want == "" {
			assert.Equal(t, []string{filepath.Join("root", "file")}, locations)
		} else {
			assert.Equal(t, []string{filepath.Join("root", tc.want), filepath.Join("root", tc.want, "file")}, locations)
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

func checkLinkedWorktreeTouch(t *testing.T) {
	t.Helper()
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
	rewriteRepositoryTouch(t, engine, write, 1)
	touches := storedRepositoryTouches(t, database, "s")
	require.Len(t, touches, 1)
	assert.Contains(t, touches[1], "example.com/app")
	assert.Contains(t, touches[1], "example.com/lib")
}

func TestRepositoryTouchesTranscriptPolicyWorkdir(t *testing.T) {
	t.Parallel()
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

func TestRepositoryTouchesAcquireRemote(t *testing.T) {
	t.Parallel()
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
	touches := storedRepositoryTouches(t, database, "s")
	require.Len(t, touches, 2)
	assert.Contains(t, touches[1], "example.com/team/app")
	assert.Contains(t, touches[3], "example.com/team/app")
}

func checkNestedCheckoutTouch(t *testing.T) {
	t.Helper()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			database := openTestDB(t)
			database.SetArchiveContent(policy)
			require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
			root := t.TempDir()
			nested := filepath.Join(root, "lib")
			require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/app.git\n"), 0o644))
			require.NoError(t, os.Mkdir(nested, 0o755))
			engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local", ArchiveContent: policy})
			t.Cleanup(engine.Close)
			write := pendingWrite{sess: parser.ParsedSession{ID: "s", Agent: parser.AgentClaude, Machine: "local", Project: "app", Cwd: root}, msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleAssistant, ToolCalls: []parser.ParsedToolCall{{ToolUseID: "call", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(nested, "file"))}}}}}
			outcome := engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
			require.Zero(t, outcome.failedSessions)
			require.Contains(t, storedRepositoryTouches(t, database, "s")[0], "example.com/app")
			require.NoError(t, os.Mkdir(filepath.Join(nested, ".git"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(nested, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/lib.git\n"), 0o644))
			rewriteRepositoryTouch(t, engine, write, 0)
			assert.Contains(t, storedRepositoryTouches(t, database, "s")[0], "example.com/lib")
			require.NoError(t, os.WriteFile(filepath.Join(nested, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/new-lib.git\n"), 0o644))
			rewriteRepositoryTouch(t, engine, write, 0)
			assert.Contains(t, storedRepositoryTouches(t, database, "s")[0], "example.com/new-lib")
			require.NoError(t, os.Remove(filepath.Join(nested, ".git", "config")))
			require.NoError(t, os.Remove(filepath.Join(nested, ".git")))
			require.NoError(t, os.Remove(nested))
			rewriteRepositoryTouch(t, engine, write, 0)
			assert.Contains(t, storedRepositoryTouches(t, database, "s")[0], "example.com/new-lib")
		})
	}
}

func TestRepositoryTouchesSyncAndExport(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		for _, rebuild := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/rebuild=%t", policy, rebuild), func(t *testing.T) {
				root := t.TempDir()
				app, docs := filepath.Join(root, "app"), filepath.Join(root, "docs")
				lib := filepath.Join(app, "lib")
				for _, name := range []string{app, docs} {
					require.NoError(t, os.MkdirAll(filepath.Join(name, ".git"), 0o755))
					require.NoError(t, os.WriteFile(filepath.Join(name, ".git", "config"), []byte(fmt.Sprintf("[remote \"origin\"]\nurl = https://example.com/%s.git\n", filepath.Base(name))), 0o644))
				}
				require.NoError(t, os.Mkdir(lib, 0o755))
				sources := filepath.Join(root, "sources", "project")
				require.NoError(t, os.MkdirAll(sources, 0o755))
				source := filepath.Join(sources, "session.jsonl")
				builder := testjsonl.NewSessionBuilder()
				builder.AddRaw(testjsonl.ClaudeUserJSON("first", "2026-07-28T12:00:00Z", app))
				builder.AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{
					{"type": "tool_use", "id": "app", "name": "Read", "input": map[string]any{"file_path": filepath.Join(app, "file")}},
					{"type": "tool_use", "id": "lib", "name": "Edit", "input": map[string]any{"workdir": app, "file_path": filepath.Join(lib, "file")}},
				}, "2026-07-28T12:01:00Z"))
				builder.AddClaudeAssistantUsage("2026-07-28T12:01:01Z", "first answer", testjsonl.ClaudeAssistantUsage{MessageID: "m1", RequestID: "r1", Model: "model-a", OutputTokens: 5})
				builder.AddRaw(testjsonl.ClaudeUserJSON("second", "2026-07-28T13:02:00Z", app))
				builder.AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "tool_use", "id": "docs", "name": "Edit", "input": map[string]any{"file_path": filepath.Join(docs, "file")}}}, "2026-07-28T13:03:00Z"))
				builder.AddClaudeAssistantUsage("2026-07-28T13:03:01Z", "second answer", testjsonl.ClaudeAssistantUsage{MessageID: "m2", RequestID: "r2", Model: "model-a", OutputTokens: 7})
				builder.AddRaw(testjsonl.ClaudeUserJSON("third", "2026-07-28T14:04:00Z", app))
				builder.AddClaudeAssistantUsage("2026-07-28T14:05:00Z", "third answer", testjsonl.ClaudeAssistantUsage{MessageID: "m3", RequestID: "r3", Model: "model-a", OutputTokens: 3})
				builder.AddRaw(testjsonl.ClaudeUserJSON("fourth", "2026-07-28T15:04:00Z", app))
				builder.AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "tool_use", "id": "docs_read", "name": "Read", "input": map[string]any{"file_path": filepath.Join(docs, "file")}}}, "2026-07-28T15:04:30Z"))
				builder.AddClaudeAssistantUsage("2026-07-28T15:05:00Z", "fourth answer", testjsonl.ClaudeAssistantUsage{MessageID: "m4", RequestID: "r4", Model: "model-a", OutputTokens: 11})
				body := builder.String()
				require.NoError(t, os.WriteFile(source, []byte(body), 0o644))
				database := openTestDB(t)
				require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
				engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local", ArchiveContent: policy, AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {filepath.Join(root, "sources")}}})
				t.Cleanup(engine.Close)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
				var checkpoint string
				if policy == config.ArchiveContentFull && !rebuild {
					page, err := database.ExportConversationChanges(t.Context(), db.ConversationExportOptions{ToolSummaries: true, Repositories: true})
					require.NoError(t, err)
					require.NotEmpty(t, page.Checkpoint)
					checkpoint = page.Checkpoint
				}
				require.NoError(t, os.Mkdir(filepath.Join(lib, ".git"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(lib, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/lib.git\n"), 0o644))
				require.NoError(t, os.Remove(filepath.Join(docs, ".git", "config")))
				require.NoError(t, os.Remove(filepath.Join(docs, ".git")))
				require.NoError(t, os.Remove(docs))
				if rebuild {
					stats := engine.ResyncAll(t.Context(), nil)
					require.True(t, stats.ArchiveRebuilt)
				} else {
					engine.projectIdentityCache = nil
					require.NoError(t, engine.ReparsePathsContext(t.Context(), []string{source}))
				}
				if checkpoint != "" {
					page, err := database.ExportConversationChanges(t.Context(), db.ConversationExportOptions{ToolSummaries: true, Repositories: true, Checkpoint: checkpoint})
					require.NoError(t, err)
					require.Len(t, page.Changes, 1)
					assert.Equal(t, "tool_summary", page.Changes[0].Type)
					labels := []string{}
					for _, ref := range page.Changes[0].Repositories {
						labels = append(labels, ref.DisplayLabel)
					}
					assert.Equal(t, []string{"app", "lib", "docs"}, labels)
				}
				var touches string
				require.NoError(t, database.Reader().QueryRowContext(t.Context(), `SELECT repository_touches FROM tool_calls WHERE session_id='session' AND call_index=1`).Scan(&touches))
				assert.Contains(t, touches, "example.com/app")
				assert.Contains(t, touches, "example.com/lib")
				date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
				day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
				require.NoError(t, err)
				for hour, want := range map[int]map[string]int64{12: {"lib": 5}, 13: {"docs": 7}, 14: {"app": 3}, 15: {"app": 11}} {
					usage := map[string]int64{}
					for _, row := range day.Hours[hour].Usage.ByProject {
						usage[row.Project] += row.OutputTokens
					}
					assert.Equal(t, want, usage)
				}
				catalog := map[string]bool{}
				for _, entry := range day.Hours[12].Joint.Projects {
					catalog[entry.DisplayLabel] = true
				}
				assert.True(t, catalog["app"])
				assert.True(t, catalog["lib"])
				encoded, err := json.Marshal(day)
				require.NoError(t, err)
				assert.NotContains(t, string(encoded), "local_ancestor_root_keys")
			})
		}
	}
}

func checkLocalChildTouch(t *testing.T) {
	t.Helper()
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
	rewriteRepositoryTouch(t, engine, write, 1)
	touches := storedRepositoryTouches(t, database, "s")
	require.Len(t, touches, 1)
	assert.Contains(t, touches[1], "Local repository")
	assert.NotContains(t, touches[1], "example.com/team/parent")
}

func TestObserveRepositoryTouchesAntigravityCLI(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"app", "lib", "docs"} {
		repo := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/"+name+".git\n"), 0o644))
	}
	resolvedSession := func(t *testing.T, database *db.DB, id string) {
		t.Helper()
		require.NoError(t, database.UpsertProjectIdentityObservation(t.Context(), export.ProjectIdentityObservation{
			SessionID: id, Project: "app", Machine: "local", RootPath: filepath.Join(root, "app"),
			GitRemote: "https://example.com/app.git", ObservedAt: time.Now(),
		}))
	}

	t.Run("structured path extraction", func(t *testing.T) {
		database := openTestDB(t)
		e := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
		t.Cleanup(e.Close)
		msgs := []db.Message{{ToolCalls: []db.ToolCall{
			{ToolName: "read_file", Category: "Read", InputJSON: fmt.Sprintf(`{"Path":%q}`, filepath.Join(root, "docs", "README.md"))},
			{ToolName: "edit_file", Category: "Edit", InputJSON: fmt.Sprintf(`{"Path":%q,"Target":"a","Replacement":"b"}`, filepath.Join(root, "lib", "main.go"))},
			{ToolName: "write_file", Category: "Write", InputJSON: fmt.Sprintf(`{"Path":%q,"Content":"ok"}`, filepath.Join(root, "app", "new.go"))},
			{ToolName: "view_file", Category: "Read", InputJSON: fmt.Sprintf(`{"AbsolutePath":%q}`, filepath.Join(root, "docs", "spec.md"))},
			{ToolName: "view_file", Category: "Read", InputJSON: fmt.Sprintf(`{"AbsolutePathURI":%q}`, (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(filepath.Join(root, "lib", "doc.md")), "/")}).String())},
			{ToolName: "write_to_file", Category: "Write", InputJSON: fmt.Sprintf(`{"TargetFile":%q}`, filepath.Join(root, "lib", "created.go"))},
			{ToolName: "list_dir", Category: "Other", InputJSON: fmt.Sprintf(`{"DirectoryPath":%q}`, filepath.Join(root, "docs"))},
			{ToolName: "grep_search", Category: "Grep", InputJSON: fmt.Sprintf(`{"SearchPath":%q,"Query":"foo"}`, filepath.Join(root, "docs"))},
			{ToolName: "run_command", Category: "Bash", InputJSON: `{"CommandLine":"cd lib && ls"}`},
			{ToolName: "run_command", Category: "Bash", InputJSON: fmt.Sprintf(`{"CommandLine":"go test ./...","Cwd":%q}`, filepath.Join(root, "lib"))},
		}}}
		require.NoError(t, e.observeRepositoryTouches(t.Context(), db.Session{ID: "ag", Agent: string(parser.AgentAntigravityCLI), Machine: "local", Cwd: filepath.Join(root, "app")}, msgs))
		assert.Equal(t, []string{"docs"}, touchLabels(msgs[0].ToolCalls[0]))
		assert.Equal(t, []string{"lib"}, touchLabels(msgs[0].ToolCalls[1]))
		assert.Equal(t, []string{"app"}, touchLabels(msgs[0].ToolCalls[2]))
		assert.Equal(t, []string{"docs"}, touchLabels(msgs[0].ToolCalls[3]))
		assert.Equal(t, []string{"lib"}, touchLabels(msgs[0].ToolCalls[4]))
		assert.Equal(t, []string{"lib"}, touchLabels(msgs[0].ToolCalls[5]))
		assert.Equal(t, []string{"docs"}, touchLabels(msgs[0].ToolCalls[6]))
		assert.Equal(t, []string{"docs"}, touchLabels(msgs[0].ToolCalls[7]))
		assert.Empty(t, msgs[0].ToolCalls[8].RepositoryTouches, "free-form CommandLine text must not be scraped")
		assert.Equal(t, []string{"lib"}, touchLabels(msgs[0].ToolCalls[9]))
	})

	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run("reporting/"+string(policy), func(t *testing.T) {
			database := openTestDB(t)
			database.SetArchiveContent(policy)
			require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
			engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local", ArchiveContent: policy})
			t.Cleanup(engine.Close)
			start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
			appDir := filepath.Join(root, "app")
			ord1, ord3 := 1, 3
			write := pendingWrite{
				sess: parser.ParsedSession{
					ID: "antigravity-cli:s1", Agent: parser.AgentAntigravityCLI, Machine: "local",
					Project: "app", Cwd: appDir, StartCwd: appDir, StartedAt: start, EndedAt: start.Add(3 * time.Minute),
					MessageCount: 4, UserMessageCount: 2,
				},
				msgs: []parser.ParsedMessage{
					// Reply 1: read_file in docs does not steal a reply from resolved app.
					{Ordinal: 0, Role: parser.RoleUser, Content: "check docs", Timestamp: start},
					{Ordinal: 1, Role: parser.RoleAssistant, Content: "checked", HasToolUse: true, Timestamp: start.Add(time.Minute), Model: "model-a", ToolCalls: []parser.ParsedToolCall{
						{ToolUseID: "ag1", ToolName: "read_file", Category: "Read", InputJSON: fmt.Sprintf(`{"Path":%q}`, filepath.Join(root, "docs", "README.md"))},
					}},
					// Reply 2: edit_file in lib followed by read_file in docs attributes to lib.
					{Ordinal: 2, Role: parser.RoleUser, Content: "edit lib", Timestamp: start.Add(2 * time.Minute)},
					{Ordinal: 3, Role: parser.RoleAssistant, Content: "edited", HasToolUse: true, Timestamp: start.Add(3 * time.Minute), Model: "model-a", ToolCalls: []parser.ParsedToolCall{
						{ToolUseID: "ag2", ToolName: "edit_file", Category: "Edit", InputJSON: fmt.Sprintf(`{"Path":%q,"Target":"a","Replacement":"b"}`, filepath.Join(root, "lib", "main.go"))},
						{ToolUseID: "ag3", ToolName: "read_file", Category: "Read", InputJSON: fmt.Sprintf(`{"Path":%q}`, filepath.Join(root, "docs", "README.md"))},
					}},
				},
				// Native Antigravity CLI emits usage_events (leaving msg.TokenUsage empty).
				usageEvents: []parser.ParsedUsageEvent{
					{SessionID: "antigravity-cli:s1", MessageOrdinal: &ord1, Source: "generation", Model: "model-a", OutputTokens: 10, OccurredAt: start.Add(time.Minute).Format(time.RFC3339Nano)},
					{SessionID: "antigravity-cli:s1", MessageOrdinal: &ord3, Source: "generation", Model: "model-a", OutputTokens: 20, OccurredAt: start.Add(3 * time.Minute).Format(time.RFC3339Nano)},
				},
			}
			outcome := engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
			require.Zero(t, outcome.failedSessions)
			require.Equal(t, 1, outcome.writtenSessions)
			resolvedSession(t, database, write.sess.ID)

			day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{
				Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour),
				SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true,
			})
			require.NoError(t, err)
			got := map[string]int64{}
			for _, row := range day.Hours[12].Usage.ByProject {
				got[row.Project] += row.OutputTokens
			}
			assert.Equal(t, map[string]int64{"app": 10, "lib": 20}, got)
		})
	}

	t.Run("native parsed usage events", func(t *testing.T) {
		database := openTestDB(t)
		require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
		agyDir := filepath.Join(t.TempDir(), "antigravity-cli")
		convID := "11111111-2222-3333-4444-555555555555"
		require.NoError(t, os.MkdirAll(filepath.Join(agyDir, "conversations"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(agyDir, "cache"), 0o755))
		appDir := filepath.Join(root, "app")
		cacheJSON, err := json.Marshal(map[string]string{appDir: convID})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(agyDir, "cache", "last_conversations.json"), cacheJSON, 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(agyDir, "conversations", convID+".pb"), []byte("encrypted"), 0o644))

		readArgs, err := json.Marshal(map[string]string{"Path": filepath.Join(root, "docs", "README.md")})
		require.NoError(t, err)
		editArgs, err := json.Marshal(map[string]string{"Path": filepath.Join(root, "lib", "main.go"), "Target": "a", "Replacement": "b"})
		require.NoError(t, err)
		trajectory := fmt.Sprintf(`{
			"trajectoryId": "traj-1",
			"cascadeId": %q,
			"steps": [
				{"type":"CORTEX_STEP_TYPE_USER_INPUT","status":"STATUS_COMPLETED","metadata":{"createdAt":"2026-07-28T12:00:00Z"},"userInput":{"userResponse":"check docs"}},
				{"type":"CORTEX_STEP_TYPE_PLANNER_RESPONSE","status":"STATUS_COMPLETED","metadata":{"createdAt":"2026-07-28T12:01:00Z"},"plannerResponse":{"response":"checked","toolCalls":[{"id":"ag1","name":"read_file","argumentsJson":%q}]}},
				{"type":"CORTEX_STEP_TYPE_USER_INPUT","status":"STATUS_COMPLETED","metadata":{"createdAt":"2026-07-28T12:02:00Z"},"userInput":{"userResponse":"edit lib"}},
				{"type":"CORTEX_STEP_TYPE_PLANNER_RESPONSE","status":"STATUS_COMPLETED","metadata":{"createdAt":"2026-07-28T12:03:00Z"},"plannerResponse":{"response":"edited","toolCalls":[{"id":"ag2","name":"edit_file","argumentsJson":%q},{"id":"ag3","name":"read_file","argumentsJson":%q}]}}
			],
			"generatorMetadata": [
				{"stepIndices":[1],"chatModel":{"model":"model-a","chatStartMetadata":{"createdAt":"2026-07-28T12:01:00Z"},"usage":{"inputTokens":"100","outputTokens":"10"}}},
				{"stepIndices":[3],"chatModel":{"model":"model-a","chatStartMetadata":{"createdAt":"2026-07-28T12:03:00Z"},"usage":{"inputTokens":"200","outputTokens":"20"}}}
			]
		}`, convID, string(readArgs), string(editArgs), string(readArgs))
		require.NoError(t, os.WriteFile(filepath.Join(agyDir, "conversations", convID+".trajectory.json"), []byte(trajectory), 0o644))

		engine := NewEngine(t.Context(), database, EngineConfig{
			Machine:   "local",
			AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {agyDir}},
		})
		t.Cleanup(engine.Close)
		engine.SyncAll(t.Context(), nil)
		resolvedSession(t, database, "antigravity-cli:"+convID)

		start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
		day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{
			Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour),
			SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true,
		})
		require.NoError(t, err)
		got := map[string]int64{}
		for _, row := range day.Hours[12].Usage.ByProject {
			got[row.Project] += row.OutputTokens
		}
		assert.Equal(t, map[string]int64{"app": 10, "lib": 20}, got)
	})
}

func TestObserveRepositoryTouchesCodexCodeMode(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"app", "lib", "docs"} {
		repo := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/"+name+".git\n"), 0o644))
	}

	t.Run("structured code-mode extraction", func(t *testing.T) {
		database := openTestDB(t)
		e := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
		t.Cleanup(e.Close)
		libDir := filepath.Join(root, "lib")
		docsDir := filepath.Join(root, "docs")
		appDir := filepath.Join(root, "app")
		cases := []struct {
			name         string
			script       string
			want         []string
			wantReadOnly bool
		}{
			{"workdir literal", fmt.Sprintf(`await tools.exec_command({ cmd: "go test ./...", workdir: %q });`, libDir), []string{"lib"}, false},
			{"cwd JSON style", fmt.Sprintf(`await tools.exec_command({"cmd": "git status", "cwd": %q});`, docsDir), []string{"docs"}, false},
			{"multiple exec_command calls", fmt.Sprintf(`await tools.exec_command({ cmd: "ls", workdir: %q }); await tools.exec_command({ cmd: "ls", workdir: %q });`, appDir, libDir), []string{"app", "lib"}, false},
			{"apply_patch template literal", "await tools.apply_patch(`*** Begin Patch\n*** Update File: lib/file.go\n@@\n-a\n+b\n*** End Patch`);", []string{"lib"}, false},
			{"apply_patch object literal", `await tools.apply_patch({ patch: "*** Begin Patch\n*** Add File: docs/a.md\n+hi\n*** End Patch" });`, []string{"docs"}, false},
			{"view_image read-only", fmt.Sprintf(`await tools.view_image({ path: %q });`, filepath.Join(docsDir, "diagram.png")), []string{"docs"}, true},
			{"unique const patch", fmt.Sprintf(`const patch = %q; await tools.apply_patch(patch);`, "*** Begin Patch\n*** Update File: "+filepath.Join(libDir, "main.go")+"\n@@\n-a\n+b\n*** End Patch"), []string{"lib"}, false},
			{"unique const shorthand workdir", fmt.Sprintf(`const workdir = %q; await tools.exec_command({ cmd: "go test ./...", workdir });`, libDir), []string{"lib"}, false},
			{"unique const ASI newline", fmt.Sprintf("const dir = %q\nawait tools.exec_command({ cmd: \"git status\", workdir: dir })", docsDir), []string{"docs"}, false},
			{"object literal last-wins", fmt.Sprintf(`await tools.exec_command({ cmd: "pwd", workdir: %q, workdir: %q });`, appDir, libDir), []string{"lib"}, false},
			{"spread before literal", fmt.Sprintf(`await tools.exec_command({ ...options, workdir: %q });`, libDir), []string{"lib"}, false},
			{"multi-declarator const", fmt.Sprintf(`const cmd = "pwd", workdir = %q; await tools.exec_command({ cmd, workdir });`, libDir), []string{"lib"}, false},
			{"multi-declarator with tool call initializer", fmt.Sprintf(`const res = await tools.exec_command({ cmd: "pwd", workdir: %q }), workdir = %q; await tools.exec_command({ cmd: "go test", workdir });`, appDir, libDir), []string{"app", "lib"}, false},
			{"multiline leading-comma const declarator", fmt.Sprintf("const n = 0\n, dir = %q; await tools.exec_command({ cmd: \"pwd\", workdir: dir });", libDir), []string{"lib"}, false},
			{"if condition does not poison outer const", fmt.Sprintf(`const dir = %q; if (dir) { await tools.exec_command({ cmd: "pwd", workdir: dir }); }`, libDir), []string{"lib"}, false},
			{"class extends call does not poison outer const", fmt.Sprintf(`const dir = %q; class Runner extends makeBase(dir) {} await tools.exec_command({ cmd: "pwd", workdir: dir });`, libDir), []string{"lib"}, false},
			{"nested class extends call does not poison outer const", fmt.Sprintf(`const dir = %q; class Outer { x = class Inner extends makeBase(dir) {} } await tools.exec_command({ cmd: "pwd", workdir: dir });`, libDir), []string{"lib"}, false},
			{"executable call inside template interpolation", fmt.Sprintf("text(`${await tools.exec_command({ cmd: \"pwd\", workdir: %q })}`);", libDir), []string{"lib"}, false},
			{"nested call evaluates inner before outer", fmt.Sprintf(`await tools.exec_command({ cmd: (await tools.exec_command({ cmd: "pwd", workdir: %q }), "pwd"), workdir: %q });`, libDir, appDir), []string{"lib", "app"}, false},
			{"tool call inside destructuring default", fmt.Sprintf(`const { r = await tools.exec_command({ cmd: "pwd", workdir: %q }) } = {};`, docsDir), []string{"docs"}, false},
			{"switch case member expression keeps outer const", fmt.Sprintf(`const dir = %q; switch (s) { case State.Ready: { if (dir) { await tools.exec_command({ cmd: "pwd", workdir: dir }); } } }`, libDir), []string{"lib"}, false},
			{"top-level return statement", fmt.Sprintf(`const dir = %q; return await tools.exec_command({ cmd: "pwd", workdir: dir });`, libDir), []string{"lib"}, false},
			{"block-scoped const resolves inner and outer separately", fmt.Sprintf(`const dir = %q; { const dir = %q; await tools.exec_command({ cmd: "pwd", workdir: dir }); } await tools.exec_command({ cmd: "pwd", workdir: dir });`, libDir, docsDir), []string{"docs", "lib"}, false},
			{"with body skipped while outer call still extracted", fmt.Sprintf(`with ({ tools: { exec_command() {} } }) { tools.exec_command({ cmd: "pwd", workdir: %q }); } await tools.exec_command({ cmd: "pwd", workdir: %q });`, libDir, docsDir), []string{"docs"}, false},
			{"shell command", `await tools.shell_command({ command: "git -C lib log" });`, []string{"lib"}, false},
			{"shell bases", `await tools.exec_command({cmd:"cat ../lib/file",workdir:"app"}); await tools.exec_command({cmd:"cat ../docs/file",cwd:"lib"})`, []string{"app", "lib", "docs"}, false},
			// Negative cases: malformed syntax, shadowed/redeclared names, comments, dynamic expressions inside an existing repo, nested objects, and overridden object keys.
			{"malformed array destructuring", `const [x}`, nil, false},
			{"malformed destructuring with trailing call rejected", fmt.Sprintf(`const [x} await tools.exec_command({ cmd: "pwd", workdir: %q });`, libDir), nil, false},
			{"malformed object destructuring", `const {x] = value;`, nil, false},
			{"object literal logical expression ignored", fmt.Sprintf(`await tools.exec_command({ cmd: "pwd", workdir: %q } && { cmd: "pwd", workdir: %q });`, libDir, docsDir), nil, false},
			{"shadowed tools param ignored", fmt.Sprintf(`function run(tools) { return tools.exec_command({ cmd: "pwd", workdir: %q }); }`, libDir), nil, false},
			{"shadowed const by dynamic inner const", fmt.Sprintf(`const dir = %q; { const dir = getDir(); await tools.exec_command({ cmd: "pwd", workdir: dir }); }`, libDir), nil, false},
			{"shadowed const by function param", fmt.Sprintf(`const dir = %q; function run(dir) { return tools.exec_command({ cmd: "pwd", workdir: dir }); } run(%q);`, libDir, docsDir), nil, false},
			{"shadowed const by object async method param", fmt.Sprintf(`const dir = %q; const runner = { async run(dir) { return await tools.exec_command({ cmd: "pwd", workdir: dir }); } }; await runner.run(%q);`, libDir, docsDir), nil, false},
			{"shadowed const by class method param", fmt.Sprintf(`const dir = %q; class Runner { run(dir) { return tools.exec_command({ cmd: "pwd", workdir: dir }); } } await new Runner().run(%q);`, libDir, docsDir), nil, false},
			{"shadowed const by class allman-brace method after method", fmt.Sprintf("const dir = %q; class Runner { first() {} run(dir)\n{ return tools.exec_command({ cmd: \"pwd\", workdir: dir }); } }", libDir), nil, false},
			{"shadowed const by keyword-named object method param", fmt.Sprintf(`const dir = %q; const runner = { return(dir) { return tools.exec_command({ cmd: "pwd", workdir: dir }); } };`, libDir), nil, false},
			{"shadowed const by computed method param", fmt.Sprintf(`const dir = %q; const runner = { [key](dir) { return tools.exec_command({ cmd: "pwd", workdir: dir }); } };`, libDir), nil, false},
			{"nested template literal text ignored", fmt.Sprintf("const note = `example ${`tools.exec_command({ cmd: \"pwd\", workdir: %q })`}`;", libDir), nil, false},
			{"shadowed const by parenthesized arrow param", fmt.Sprintf(`const dir = %q; const run = (dir) => tools.exec_command({ cmd: "pwd", workdir: dir }); run(%q);`, libDir, docsDir), nil, false},
			{"shadowed const by bare arrow param", fmt.Sprintf(`const dir = %q; const run = dir => tools.exec_command({ cmd: "pwd", workdir: dir }); run(%q);`, libDir, docsDir), nil, false},
			{"shadowed const by unbraced for-of", fmt.Sprintf(`const dir = %q; for (const dir of [%q]) await tools.exec_command({ cmd: "pwd", workdir: dir });`, libDir, docsDir), nil, false},
			{"shadowed const by for-of with object literal iterable", fmt.Sprintf(`const dir = %q; for (const dir of Object.keys({"/b": true})) { await tools.exec_command({ cmd: "pwd", workdir: dir }); }`, libDir), nil, false},
			{"shadowed const by object destructuring", fmt.Sprintf(`const dir = %q; { const { dir } = { dir: %q }; await tools.exec_command({ cmd: "pwd", workdir: dir }); }`, libDir, docsDir), nil, false},
			{"shadowed const by array destructuring", fmt.Sprintf(`const dir = %q; { const [dir] = [%q]; await tools.exec_command({ cmd: "pwd", workdir: dir }); }`, libDir, docsDir), nil, false},
			{"shadowed const after array destructuring default", fmt.Sprintf(`const dir = %q; { const [x = 0, dir] = [0, %q]; await tools.exec_command({ cmd: "pwd", workdir: dir }); }`, libDir, docsDir), nil, false},
			{"shadowed const by destructuring default sibling", fmt.Sprintf(`const dir = %q; { const { dir = %q, result = await tools.exec_command({ cmd: "pwd", workdir: dir }) } = {}; }`, libDir, docsDir), nil, false},
			{"shadowed const by arrow param inside destructuring default", fmt.Sprintf(`const dir = %q; const { x = ((dir) => tools.exec_command({ cmd: "pwd", workdir: dir }))(%q) } = {};`, libDir, docsDir), nil, false},
			{"shadowed const by let", fmt.Sprintf(`const dir = %q; { let dir = %q; await tools.exec_command({ cmd: "pwd", workdir: dir }); }`, libDir, docsDir), nil, false},
			{"shadowed const by hoisted var", fmt.Sprintf(`const dir = %q; async function run() { { var dir = %q; } await tools.exec_command({ cmd: "pwd", workdir: dir }); } await run();`, libDir, docsDir), nil, false},
			{"commented call ignored", fmt.Sprintf(`// await tools.exec_command({ workdir: %q });`, libDir), nil, false},
			{"interpolated template inside repo ignored", fmt.Sprintf("await tools.exec_command({ cmd: \"ls\", workdir: `%s/${sub}` });", filepath.ToSlash(libDir)), nil, false},
			{"concatenated literal inside repo ignored", fmt.Sprintf(`await tools.exec_command({ cmd: "ls", workdir: %q + "/sub" });`, libDir), nil, false},
			{"nested env.workdir ignored", fmt.Sprintf(`await tools.exec_command({ cmd: "ls", env: { workdir: %q } });`, libDir), nil, false},
			{"const concatenation inside repo ignored", fmt.Sprintf(`const dir = %q + "/sub"; await tools.exec_command({ cmd: "ls", workdir: dir });`, libDir), nil, false},
			{"spread after literal clears workdir", fmt.Sprintf(`await tools.exec_command({ workdir: %q, ...options });`, appDir), nil, false},
			{"dynamic override clears workdir", fmt.Sprintf(`await tools.exec_command({ workdir: %q, workdir: getDir() });`, appDir), nil, false},
			{"computed key after literal clears workdir", fmt.Sprintf(`await tools.exec_command({ workdir: %q, [key]: %q });`, appDir, docsDir), nil, false},
		}
		calls := make([]db.ToolCall, len(cases))
		for i, tc := range cases {
			calls[i] = db.ToolCall{ToolName: "exec", Category: "Bash", InputJSON: tc.script}
		}
		msgs := []db.Message{{ToolCalls: calls}}
		require.NoError(t, e.observeRepositoryTouches(t.Context(), db.Session{ID: "cx", Agent: string(parser.AgentCodex), Machine: "local", Cwd: root}, msgs))
		for i, tc := range cases {
			if len(tc.want) == 0 {
				assert.Empty(t, msgs[0].ToolCalls[i].RepositoryTouches, "case %q must not produce a touch", tc.name)
				continue
			}
			assert.Equal(t, tc.want, touchLabels(msgs[0].ToolCalls[i]), "case %q", tc.name)
			if tc.wantReadOnly {
				require.Len(t, msgs[0].ToolCalls[i].RepositoryTouches, 1, "case %q", tc.name)
				assert.True(t, msgs[0].ToolCalls[i].RepositoryTouches[0].ReadOnly, "case %q must be marked read-only", tc.name)
			}
		}
	})

	t.Run("completed patch keeps script touch order", func(t *testing.T) {
		database := openTestDB(t)
		e := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
		t.Cleanup(e.Close)
		for _, wait := range []bool{false, true} {
			t.Run(fmt.Sprintf("wait=%t", wait), func(t *testing.T) {
				script := fmt.Sprintf(`const path = "app/main.go"; await tools.apply_patch("*** Begin Patch\n*** Update File: " + path + "\n@@\n-a\n+b\n*** End Patch"); await tools.exec_command({ cmd: "make", workdir: %q });`, filepath.Join(root, "lib"))
				msgs := []db.Message{{ToolCalls: []db.ToolCall{{ToolName: "exec", Category: "Bash", InputJSON: script}}}}
				if wait {
					msgs = append(msgs, db.Message{ToolCalls: []db.ToolCall{{ToolName: "wait"}}})
				}
				msgs = append(msgs, db.Message{SourceSubtype: parser.SourceSubtypeCodexPatchEvent, ToolCalls: []db.ToolCall{{ToolName: "apply_patch", Category: "Edit", FilePath: "app/main.go"}}})
				require.NoError(t, e.observeRepositoryTouches(t.Context(), db.Session{ID: "cx", Agent: string(parser.AgentCodex), Machine: "local", Cwd: root}, msgs))
				assert.Equal(t, []string{"lib"}, touchLabels(msgs[0].ToolCalls[0]))
				assert.Empty(t, msgs[len(msgs)-1].ToolCalls[0].RepositoryTouches)
			})
		}
	})

	t.Run("reporting attribution", func(t *testing.T) {
		database := openTestDB(t)
		require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
		engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
		t.Cleanup(engine.Close)
		start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
		appDir := filepath.Join(root, "app")
		libDir := filepath.Join(root, "lib")
		docsDir := filepath.Join(root, "docs")
		write := pendingWrite{
			sess: parser.ParsedSession{
				ID: "codex-cm", Agent: parser.AgentCodex, Machine: "local",
				Project: "app", Cwd: appDir, StartCwd: appDir, GitRemote: "https://example.com/app.git", StartedAt: start, EndedAt: start.Add(9 * time.Minute),
				MessageCount: 13, UserMessageCount: 5,
			},
			msgs: []parser.ParsedMessage{
				// Reply 1: tools.view_image in docs is read-only -> stays on resolved app.
				{Ordinal: 0, Role: parser.RoleUser, Content: "inspect image", Timestamp: start},
				{Ordinal: 1, Role: parser.RoleAssistant, Content: "viewed", HasToolUse: true, Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{
					{ToolUseID: "cx1", ToolName: "exec", Category: "Bash", InputJSON: fmt.Sprintf(`await tools.view_image({ path: %q });`, filepath.Join(docsDir, "img.png"))},
				}},
				// Reply 2: tools.exec_command with workdir in lib -> attributes to lib.
				{Ordinal: 2, Role: parser.RoleUser, Content: "test lib", Timestamp: start.Add(2 * time.Minute)},
				{Ordinal: 3, Role: parser.RoleAssistant, Content: "tested", HasToolUse: true, Timestamp: start.Add(3 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`), ToolCalls: []parser.ParsedToolCall{
					{ToolUseID: "cx2", ToolName: "exec", Category: "Bash", InputJSON: fmt.Sprintf(`await tools.exec_command({ cmd: "go test ./...", workdir: %q });`, libDir)},
				}},
				// Reply 3: tools.apply_patch on docs file -> attributes to docs.
				{Ordinal: 4, Role: parser.RoleUser, Content: "patch docs", Timestamp: start.Add(4 * time.Minute)},
				{Ordinal: 5, Role: parser.RoleAssistant, Content: "patched", HasToolUse: true, Timestamp: start.Add(5 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":30}`), ToolCalls: []parser.ParsedToolCall{
					{ToolUseID: "cx3", ToolName: "exec", Category: "Bash", InputJSON: "await tools.apply_patch(`*** Begin Patch\n*** Update File: ../docs/guide.md\n@@\n-a\n+b\n*** End Patch`);"},
				}},
				{Ordinal: 6, Role: parser.RoleUser, Content: "patch and test", Timestamp: start.Add(6 * time.Minute)},
				{Ordinal: 7, Role: parser.RoleAssistant, HasToolUse: true, Timestamp: start.Add(7 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":40}`), ToolCalls: []parser.ParsedToolCall{
					{ToolUseID: "cx4", ToolName: "exec", Category: "Bash", InputJSON: fmt.Sprintf(`const path = "main.go"; await tools.apply_patch("*** Begin Patch\n*** Update File: " + path + "\n@@\n-a\n+b\n*** End Patch"); await tools.exec_command({cmd: "make", workdir: %q});`, libDir)},
				}},
				{Ordinal: 8, Role: parser.RoleAssistant, SourceSubtype: parser.SourceSubtypeCodexPatchEvent, HasToolUse: true, Timestamp: start.Add(7 * time.Minute), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "patch4", ToolName: "apply_patch", Category: "Edit", FilePath: "main.go"}}},
				{Ordinal: 9, Role: parser.RoleUser, Content: "patch and wait", Timestamp: start.Add(8 * time.Minute)},
				{Ordinal: 10, Role: parser.RoleAssistant, HasToolUse: true, Timestamp: start.Add(9 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":50}`), ToolCalls: []parser.ParsedToolCall{
					{ToolUseID: "cx5", ToolName: "exec", Category: "Bash", InputJSON: fmt.Sprintf(`const path = "main.go"; await tools.apply_patch("*** Begin Patch\n*** Update File: " + path + "\n@@\n-a\n+b\n*** End Patch"); await tools.exec_command({cmd: "make", workdir: %q});`, libDir)},
				}},
				{Ordinal: 11, Role: parser.RoleAssistant, HasToolUse: true, Timestamp: start.Add(9 * time.Minute), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "wait5", ToolName: "wait"}}},
				{Ordinal: 12, Role: parser.RoleAssistant, SourceSubtype: parser.SourceSubtypeCodexPatchEvent, HasToolUse: true, Timestamp: start.Add(9 * time.Minute), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "patch5", ToolName: "apply_patch", Category: "Edit", FilePath: "main.go"}}},
			},
		}
		outcome := engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true)
		require.Zero(t, outcome.failedSessions)
		require.Equal(t, 1, outcome.writtenSessions)

		day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{
			Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour),
			SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true,
		})
		require.NoError(t, err)
		got := map[string]int64{}
		for _, row := range day.Hours[12].Usage.ByProject {
			got[row.Project] += row.OutputTokens
		}
		assert.Equal(t, map[string]int64{"app": 10, "lib": 110, "docs": 30}, got)
	})
}

func TestUsageOnlyReadOnlyUpgradeAfterCheckoutDeleted(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	appDir, libDir := filepath.Join(root, "app"), filepath.Join(root, "lib")
	for _, name := range []string{"app", "lib"} {
		dir := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "config"), []byte(fmt.Sprintf("[remote \"origin\"]\nurl = https://example.com/%s.git\n", name)), 0o644))
	}
	database := openTestDB(t)
	database.SetArchiveContent(config.ArchiveContentUsage)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local", ArchiveContent: config.ArchiveContentUsage})
	t.Cleanup(engine.Close)

	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	codexWrite := pendingWrite{
		sess: parser.ParsedSession{
			ID: "codex-usage-ro", Agent: parser.AgentCodex, Machine: "local",
			Project: "app", Cwd: appDir, StartCwd: appDir, GitRemote: "https://example.com/app.git", StartedAt: start, EndedAt: start.Add(2 * time.Minute),
			MessageCount: 2, UserMessageCount: 1,
		},
		msgs: []parser.ParsedMessage{
			{Ordinal: 0, Role: parser.RoleUser, Content: "inspect image", Timestamp: start},
			{Ordinal: 1, Role: parser.RoleAssistant, Content: "viewed", HasToolUse: true, Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":15}`), ToolCalls: []parser.ParsedToolCall{
				{ToolUseID: "cx-ro", ToolName: "view_image", Category: "Other", InputJSON: fmt.Sprintf(`{"path":%q}`, filepath.Join(libDir, "img.png"))},
			}},
		},
	}
	claudeWrite := pendingWrite{
		sess: parser.ParsedSession{
			ID: "claude-usage-ro", Agent: parser.AgentClaude, Machine: "local",
			Project: "app", Cwd: appDir, StartCwd: appDir, GitRemote: "https://example.com/app.git", StartedAt: start, EndedAt: start.Add(2 * time.Minute),
			MessageCount: 2, UserMessageCount: 1,
		},
		msgs: []parser.ParsedMessage{
			{Ordinal: 0, Role: parser.RoleUser, Content: "read file", Timestamp: start},
			{Ordinal: 1, Role: parser.RoleAssistant, Content: "read", HasToolUse: true, Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":25}`), ToolCalls: []parser.ParsedToolCall{
				{ToolUseID: "cl-ro", ToolName: "Read", Category: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(libDir, "file.go"))},
			}},
		},
	}
	codeModeWrite := pendingWrite{
		sess: parser.ParsedSession{
			ID: "codex-cm-usage-ro", Agent: parser.AgentCodex, Machine: "local",
			Project: "app", Cwd: appDir, StartCwd: appDir, GitRemote: "https://example.com/app.git", StartedAt: start, EndedAt: start.Add(2 * time.Minute),
			MessageCount: 2, UserMessageCount: 1,
		},
		msgs: []parser.ParsedMessage{
			{Ordinal: 0, Role: parser.RoleUser, Content: "view image via exec", Timestamp: start},
			{Ordinal: 1, Role: parser.RoleAssistant, Content: "viewed", HasToolUse: true, Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{
				{ToolUseID: "cm-ro", ToolName: "exec", Category: "Bash", InputJSON: fmt.Sprintf(`await tools.view_image({ path: %q });`, filepath.Join(libDir, "img.png"))},
			}},
		},
	}
	outcome := engine.writeBatchWithOutcome([]pendingWrite{codexWrite, claudeWrite, codeModeWrite}, syncWriteDefault, true)
	require.Zero(t, outcome.failedSessions)

	// Simulate pre-v213 usage-only rows that persisted repository_touches without read_only.
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE tool_calls SET repository_touches = REPLACE(repository_touches, ',"read_only":true', '') WHERE session_id IN ('codex-usage-ro', 'claude-usage-ro', 'codex-cm-usage-ro')`)
		return err
	}))
	for _, sid := range []string{"codex-usage-ro", "claude-usage-ro", "codex-cm-usage-ro"} {
		touches := storedRepositoryTouches(t, database, sid)
		require.Contains(t, touches[1], "example.com/lib")
		require.NotContains(t, touches[1], `"read_only":true`)
	}

	// Remove the lib checkout on disk before reparsing, so no fresh reference resolves.
	require.NoError(t, os.RemoveAll(libDir))
	rewriteRepositoryTouch(t, engine, codexWrite, 1)
	rewriteRepositoryTouch(t, engine, claudeWrite, 1)
	rewriteRepositoryTouch(t, engine, codeModeWrite, 1)

	for _, sid := range []string{"codex-usage-ro", "claude-usage-ro", "codex-cm-usage-ro"} {
		touches := storedRepositoryTouches(t, database, sid)
		assert.Contains(t, touches[1], "example.com/lib", "saved identity must be preserved for %s", sid)
		assert.Contains(t, touches[1], `"read_only":true`, "carried touch must gain read_only=true for %s", sid)
	}

	day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{
		Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour),
		SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true,
	})
	require.NoError(t, err)
	got := map[string]int64{}
	for _, row := range day.Hours[12].Usage.ByProject {
		got[row.Project] += row.OutputTokens
	}
	assert.Equal(t, map[string]int64{"app": 50}, got)
}

func TestUsageOnlyFullRebuildRestoresReadOnlyAfterCheckoutDeleted(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	appDir, docsDir := filepath.Join(root, "app"), filepath.Join(root, "docs")
	for _, dir := range []string{appDir, docsDir} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "config"), []byte(fmt.Sprintf("[remote \"origin\"]\nurl = https://example.com/%s.git\n", filepath.Base(dir))), 0o644))
	}
	sources := filepath.Join(root, "sources", "project")
	require.NoError(t, os.MkdirAll(sources, 0o755))
	source := filepath.Join(sources, "session.jsonl")
	builder := testjsonl.NewSessionBuilder()
	builder.AddRaw(testjsonl.ClaudeUserJSON("read docs", "2026-07-28T12:00:00Z", appDir))
	builder.AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{
		{"type": "tool_use", "id": "docs_read", "name": "Read", "input": map[string]any{"file_path": filepath.Join(docsDir, "guide.md")}},
	}, "2026-07-28T12:01:00Z"))
	builder.AddClaudeAssistantUsage("2026-07-28T12:01:01Z", "answer", testjsonl.ClaudeAssistantUsage{MessageID: "m1", RequestID: "r1", Model: "model-a", OutputTokens: 19})
	require.NoError(t, os.WriteFile(source, []byte(builder.String()), 0o644))

	database := openTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:        "local",
		ArchiveContent: config.ArchiveContentUsage,
		AgentDirs:      map[parser.AgentType][]string{parser.AgentClaude: {filepath.Join(root, "sources")}},
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	// Simulate a pre-v213 usage-only row stored without read_only.
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE tool_calls SET repository_touches = REPLACE(repository_touches, ',"read_only":true', '') WHERE session_id='session'`)
		return err
	}))
	before := storedRepositoryTouches(t, database, "session")
	require.Contains(t, before[1], "example.com/docs")
	require.NotContains(t, before[1], `"read_only":true`)

	// Delete the touched checkout before running a full archive rebuild.
	require.NoError(t, os.RemoveAll(docsDir))
	stats := engine.ResyncAll(t.Context(), nil)
	require.True(t, stats.ArchiveRebuilt)

	after := storedRepositoryTouches(t, database, "session")
	assert.Contains(t, after[1], "example.com/docs")
	assert.Contains(t, after[1], `"read_only":true`)

	var leftoverCategories int
	require.NoError(t, database.Reader().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM tool_calls WHERE category <> ''`).Scan(&leftoverCategories))
	assert.Zero(t, leftoverCategories, "transient rebuild category sentinel must be cleared")

	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{
		Date: date, Now: date.Add(24 * time.Hour),
		SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true,
	})
	require.NoError(t, err)
	got := map[string]int64{}
	for _, row := range day.Hours[12].Usage.ByProject {
		got[row.Project] += row.OutputTokens
	}
	assert.Equal(t, map[string]int64{"app": 19}, got)
}

func TestRenamedRepositoryRemoteKeepsStoredTouchUnknown(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(ctx, "0123456789abcdef0123456789abcdef"))

	repo := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	configPath := filepath.Join(repo, ".git", "config")
	require.NoError(t, os.WriteFile(configPath, []byte("[remote \"origin\"]\nurl = https://example.com/org/old-name.git\n"), 0o644))
	file := filepath.Join(repo, "main.go")
	require.NoError(t, os.WriteFile(file, []byte("package main\n"), 0o644))

	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)

	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	write := pendingWrite{
		sess: parser.ParsedSession{
			ID: "rename-sess", Agent: parser.AgentClaude, Machine: "local",
			Project: "repo", Cwd: repo, StartCwd: repo, StartedAt: start, EndedAt: start.Add(3 * time.Minute),
		},
		msgs: []parser.ParsedMessage{
			{Ordinal: 0, Role: parser.RoleUser, Content: "first", Timestamp: start},
			{
				Ordinal: 1, Role: parser.RoleAssistant, Content: "read", Timestamp: start.Add(time.Minute),
				Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`),
				ToolCalls: []parser.ParsedToolCall{{ToolUseID: "c1", ToolName: "Read", FilePath: file}},
			},
			{Ordinal: 2, Role: parser.RoleUser, Content: "second", Timestamp: start.Add(2 * time.Minute)},
			{Ordinal: 3, Role: parser.RoleAssistant, Content: "summary", Timestamp: start.Add(3 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`)},
		},
	}

	require.Zero(t, engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true).failedSessions)
	require.NoError(t, os.WriteFile(configPath, []byte("[remote \"origin\"]\nurl = https://example.com/org/new-name.git\n"), 0o644))
	engine.clearResyncDiscoveryCaches()
	require.Zero(t, engine.writeBatchWithOutcome([]pendingWrite{write}, syncWriteDefault, true).failedSessions)

	// The live checkout's new remote updates the session. The file the
	// session read keeps that remote as unknown, since the transcript never
	// recorded it.
	snaps, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"rename-sess"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/new-name", snaps["rename-sess"].NormalizedRemote)
	touches := storedRepositoryTouches(t, database, "rename-sess")
	require.Len(t, touches, 1)
	assert.Contains(t, touches[1], "example.com/org/new-name")
	assert.NotContains(t, touches[1], "example.com/org/old-name")
	assert.Contains(t, touches[1], `"resolution":"unknown"`)

	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := database.ExportReportingDay(ctx, db.ReportingExportOptions{
		Date: date, Now: date.Add(24 * time.Hour),
		SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true,
	})
	require.NoError(t, err)
	hour := day.Hours[12]
	require.Len(t, hour.Usage.ByProject, 1)
	assert.Equal(t, int64(30), hour.Usage.ByProject[0].OutputTokens)
	assert.Equal(t, "example.com/org/new-name", hour.Joint.Projects[hour.Usage.ByProject[0].ProjectKey].Identity.NormalizedRemote)
}
