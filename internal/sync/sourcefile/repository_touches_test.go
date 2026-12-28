package sourcefile

import (
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/exportdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func rewriteRepositoryTouch(t *testing.T, processor *Processor, write sessionwrite.PendingWrite, ordinal int) {
	t.Helper()
	processor.Writer.ProjectIdentityCache = nil
	write.Msgs[ordinal].Content += " rewritten"
	outcome := processor.Writer.WriteBatchWithOutcome([]sessionwrite.PendingWrite{write}, sessionwrite.ModeDefault, true)
	require.Equal(t, 1, outcome.WrittenSessions)
	require.Zero(t, outcome.FailedSessions)
}

func TestRepositoryTouchesRetainDeletedCheckouts(t *testing.T) {
	t.Run("without call ID", checkRepositoryTouchesWithoutCallID)
	t.Run("linked worktree", checkLinkedWorktreeTouch)
	t.Run("local child", checkLocalChildTouch)
	t.Run("nested checkout", checkNestedCheckoutTouch)
}

func TestConversationRepositoryWithholdsLocalWorktrees(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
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
	processor := newTestProcessor(t, database, testConfig{Machine: "local"})
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	write := sessionwrite.PendingWrite{Sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root, StartedAt: start}, Msgs: []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "work", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", Timestamp: start, ToolCalls: []parser.ParsedToolCall{{ToolUseID: "a", ToolName: "Read", InputJSON: fmt.Sprintf(`{"workdir":%q,"file_path":%q}`, repo, filepath.Join(worktree, "file"))}}},
	}}
	outcome := processor.Writer.WriteBatchWithOutcome([]sessionwrite.PendingWrite{write}, sessionwrite.ModeDefault, true)
	require.Equal(t, 1, outcome.WrittenSessions)
	require.Zero(t, outcome.FailedSessions)
	var refs []export.ProjectReference
	require.NoError(t, json.Unmarshal([]byte(syncfixture.StoredRepositoryTouches(t, database, "s")[1]), &refs))
	require.Len(t, refs, 2)
	require.Equal(t, refs[0].Identity.Key, refs[1].Identity.Key)
	require.NotEqual(t, refs[0].Identity.RootKey, refs[1].Identity.RootKey)
	page, err := database.ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{ToolSummaries: true, Repositories: true})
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
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	for _, name := range []string{"app", "lib"} {
		repo := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/"+name+".git\n"), 0o644))
	}
	e := newTestProcessor(t, database, testConfig{Machine: "local"})
	msgs := []db.Message{{ToolCalls: []db.ToolCall{{ToolName: "read", InputJSON: `{"path":"app/missing/file"}`}, {ToolName: "run", InputJSON: `{"workdir":"lib"}`}, {ToolName: "run", InputJSON: `{"command":"cd app"}`}, {ToolName: "read", InputJSON: `{"cwd":"lib","path":"../app/file"}`}}}}
	require.NoError(t, e.Writer.ObserveRepositoryTouches(t.Context(), db.Session{ID: "s", Agent: "codex", Machine: "local", Cwd: root}, msgs))
	assert.Equal(t, []string{"app"}, syncfixture.TouchLabels(msgs[0].ToolCalls[0]))
	assert.True(t, msgs[0].ToolCalls[0].RepositoryTouches[0].PathExact)
	assert.Equal(t, []string{"lib"}, syncfixture.TouchLabels(msgs[0].ToolCalls[1]))
	assert.Empty(t, msgs[0].ToolCalls[2].RepositoryTouches)
	assert.Equal(t, []string{"lib", "app"}, syncfixture.TouchLabels(msgs[0].ToolCalls[3]))
	session := db.Session{Agent: "claude", Machine: "local", Cwd: filepath.Join(root, "app")}
	for agent, tool := range map[string]db.ToolCall{
		"claude": {ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"cat ./file; cd ../lib; cat ./file"}`},
		"codex":  {ToolName: "exec_command", Category: "Bash", InputJSON: `{"workdir":"..","cmd":"cat lib/file"}`},
	} {
		shellSession := session
		shellSession.Agent = agent
		shell := []db.Message{{ToolCalls: []db.ToolCall{tool}}}
		require.NoError(t, e.Writer.ObserveRepositoryTouches(t.Context(), shellSession, shell))
		call := shell[0].ToolCalls[0]
		require.Equal(t, []string{"lib"}, syncfixture.TouchLabels(call), agent)
		assert.True(t, call.RepositoryTouches[0].Shell, agent)
	}
	database.SetArchiveContent(config.ArchiveContentUsage)
	usage := []db.Message{{ToolCalls: []db.ToolCall{{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"cd ../lib"}`}}}}
	require.NoError(t, e.Writer.ObserveRepositoryTouches(t.Context(), session, usage))
	assert.Empty(t, usage[0].ToolCalls[0].RepositoryTouches)
	database.SetArchiveContent(config.ArchiveContentFull)
	foreign := []db.Message{{ToolCalls: []db.ToolCall{{InputJSON: `{"path":"app"}`}}}}
	require.NoError(t, e.Writer.ObserveRepositoryTouches(t.Context(), db.Session{Agent: "codex", Machine: "foreign", Cwd: root}, foreign))
	assert.Empty(t, foreign[0].ToolCalls[0].RepositoryTouches)
	if runtime.GOOS != "windows" {
		for _, path := range []string{`C:\workspace\file`, "C:/workspace/file"} {
			msgs := []db.Message{{ToolCalls: []db.ToolCall{{FilePath: path}}}}
			require.NoError(t, e.Writer.ObserveRepositoryTouches(t.Context(), db.Session{Agent: "codex", Machine: "local", Cwd: filepath.Join(root, "app")}, msgs))
			assert.Empty(t, msgs[0].ToolCalls[0].RepositoryTouches)
		}
	}
}

func TestRepositoryTouchesKeepSeparateRootsForSameRemote(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	root := t.TempDir()
	for _, name := range []string{"work", "target"} {
		path := filepath.Join(root, name, ".git")
		require.NoError(t, os.MkdirAll(path, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(path, "config"), []byte("[remote \"origin\"]\nurl = https://example.com/shared.git\n"), 0o644))
	}
	processor := newTestProcessor(t, database, testConfig{Machine: "local"})
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	write := sessionwrite.PendingWrite{Sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(time.Minute)}, Msgs: []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "work", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "call", ToolName: "Read", InputJSON: fmt.Sprintf(`{"workdir":%q,"file_path":%q}`, filepath.Join(root, "work"), filepath.Join(root, "target", "file"))}}},
	}}
	outcome := processor.Writer.WriteBatchWithOutcome([]sessionwrite.PendingWrite{write}, sessionwrite.ModeDefault, true)
	require.Zero(t, outcome.FailedSessions)
	var before []export.ProjectReference
	require.NoError(t, json.Unmarshal([]byte(syncfixture.StoredRepositoryTouches(t, database, "s")[1]), &before))
	require.Len(t, before, 2)
	assert.NotEqual(t, before[0].Identity.RootKey, before[1].Identity.RootKey)
	require.NoError(t, os.Remove(filepath.Join(root, "target", ".git", "config")))
	require.NoError(t, os.Remove(filepath.Join(root, "target", ".git")))
	require.NoError(t, os.Remove(filepath.Join(root, "target")))
	require.NoError(t, os.WriteFile(filepath.Join(root, "work", ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/changed.git\n"), 0o644))
	rewriteRepositoryTouch(t, processor, write, 1)
	var after []export.ProjectReference
	require.NoError(t, json.Unmarshal([]byte(syncfixture.StoredRepositoryTouches(t, database, "s")[1]), &after))
	require.Len(t, after, 2)
	assert.Equal(t, "example.com/changed", after[0].Identity.NormalizedRemote)
	assert.Equal(t, "example.com/shared", after[1].Identity.NormalizedRemote)
	day, err := database.ExportReportingDay(t.Context(), exportdb.ReportingExportOptions{Date: start.Truncate(24 * time.Hour), Now: start.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
	require.NoError(t, err)
	require.Len(t, day.Hours[12].Usage.ByProject, 1)
	entry := day.Hours[12].Joint.Projects[day.Hours[12].Usage.ByProject[0].ProjectKey]
	require.NotNil(t, entry.Identity)
	assert.Equal(t, "example.com/shared", entry.Identity.NormalizedRemote)
}

func checkLinkedWorktreeTouch(t *testing.T) {
	t.Helper()
	database := dbtest.OpenTestDB(t)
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
	processor := newTestProcessor(t, database, testConfig{Machine: "local"})
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	write := sessionwrite.PendingWrite{Sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(time.Minute), MessageCount: 2, UserMessageCount: 1}, Msgs: []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "start", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", HasToolUse: true, Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{
			{ToolUseID: "a", ToolName: "read", InputJSON: fmt.Sprintf(`{"workdir":%q,"file_path":%q}`, filepath.Join(root, "app"), filepath.Join(root, "lib-worktree", "file"))},
		}},
	}}
	outcome := processor.Writer.WriteBatchWithOutcome([]sessionwrite.PendingWrite{write}, sessionwrite.ModeDefault, true)
	require.Equal(t, 1, outcome.WrittenSessions)
	require.Zero(t, outcome.FailedSessions)
	require.NoError(t, os.Remove(filepath.Join(root, "app", ".git", "config")))
	require.NoError(t, os.Remove(filepath.Join(root, "app", ".git")))
	require.NoError(t, os.Remove(filepath.Join(root, "app")))
	require.NoError(t, os.Remove(filepath.Join(root, "lib-worktree", ".git")))
	require.NoError(t, os.Remove(filepath.Join(root, "lib-worktree")))
	rewriteRepositoryTouch(t, processor, write, 1)
	touches := syncfixture.StoredRepositoryTouches(t, database, "s")
	require.Len(t, touches, 1)
	assert.Contains(t, touches[1], "example.com/app")
	assert.Contains(t, touches[1], "example.com/lib")
}

func TestRepositoryTouchesAcquireRemote(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	processor := newTestProcessor(t, database, testConfig{Machine: "local"})
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	write := sessionwrite.PendingWrite{Sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(3 * time.Minute)}, Msgs: []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "first", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "a", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "file"))}}},
	}}
	outcome := processor.Writer.WriteBatchWithOutcome([]sessionwrite.PendingWrite{write}, sessionwrite.ModeDefault, true)
	require.Zero(t, outcome.FailedSessions)
	require.Equal(t, 1, outcome.WrittenSessions)
	configPath := filepath.Join(root, ".git", "config")
	require.NoError(t, os.WriteFile(configPath, []byte("[remote \"origin\"]\nurl = https://example.com/team/app.git\n"), 0o644))
	processor.Writer.ProjectIdentityCache = nil
	write.Msgs = append(write.Msgs,
		parser.ParsedMessage{Ordinal: 2, Role: parser.RoleUser, Content: "second", Timestamp: start.Add(2 * time.Minute)},
		parser.ParsedMessage{Ordinal: 3, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(3 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "b", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "other"))}}},
	)
	outcome = processor.Writer.WriteBatchWithOutcome([]sessionwrite.PendingWrite{write}, sessionwrite.ModeDefault, true)
	require.Zero(t, outcome.FailedSessions)
	touches := syncfixture.StoredRepositoryTouches(t, database, "s")
	require.Len(t, touches, 2)
	assert.Contains(t, touches[1], "example.com/team/app")
	assert.Contains(t, touches[3], "example.com/team/app")
}

func checkNestedCheckoutTouch(t *testing.T) {
	t.Helper()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			database.SetArchiveContent(policy)
			require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
			root := t.TempDir()
			nested := filepath.Join(root, "lib")
			require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/app.git\n"), 0o644))
			require.NoError(t, os.Mkdir(nested, 0o755))
			processor := newTestProcessor(t, database, testConfig{Machine: "local", ArchiveContent: policy})
			write := sessionwrite.PendingWrite{Sess: parser.ParsedSession{ID: "s", Agent: parser.AgentClaude, Machine: "local", Project: "app", Cwd: root}, Msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleAssistant, ToolCalls: []parser.ParsedToolCall{{ToolUseID: "call", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(nested, "file"))}}}}}
			outcome := processor.Writer.WriteBatchWithOutcome([]sessionwrite.PendingWrite{write}, sessionwrite.ModeDefault, true)
			require.Zero(t, outcome.FailedSessions)
			require.Contains(t, syncfixture.StoredRepositoryTouches(t, database, "s")[0], "example.com/app")
			require.NoError(t, os.Mkdir(filepath.Join(nested, ".git"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(nested, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/lib.git\n"), 0o644))
			rewriteRepositoryTouch(t, processor, write, 0)
			assert.Contains(t, syncfixture.StoredRepositoryTouches(t, database, "s")[0], "example.com/lib")
			require.NoError(t, os.WriteFile(filepath.Join(nested, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/new-lib.git\n"), 0o644))
			rewriteRepositoryTouch(t, processor, write, 0)
			assert.Contains(t, syncfixture.StoredRepositoryTouches(t, database, "s")[0], "example.com/new-lib")
			require.NoError(t, os.Remove(filepath.Join(nested, ".git", "config")))
			require.NoError(t, os.Remove(filepath.Join(nested, ".git")))
			require.NoError(t, os.Remove(nested))
			rewriteRepositoryTouch(t, processor, write, 0)
			assert.Contains(t, syncfixture.StoredRepositoryTouches(t, database, "s")[0], "example.com/new-lib")
		})
	}
}

func checkLocalChildTouch(t *testing.T) {
	t.Helper()
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/team/parent.git\n"), 0o644))
	child := filepath.Join(root, "child")
	require.NoError(t, os.MkdirAll(filepath.Join(child, ".git"), 0o755))
	processor := newTestProcessor(t, database, testConfig{Machine: "local"})
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	write := sessionwrite.PendingWrite{Sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(time.Minute)}, Msgs: []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "work", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "a", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(child, "file"))}}},
	}}
	outcome := processor.Writer.WriteBatchWithOutcome([]sessionwrite.PendingWrite{write}, sessionwrite.ModeDefault, true)
	require.Zero(t, outcome.FailedSessions)
	require.NoError(t, os.Remove(filepath.Join(child, ".git")))
	rewriteRepositoryTouch(t, processor, write, 1)
	touches := syncfixture.StoredRepositoryTouches(t, database, "s")
	require.Len(t, touches, 1)
	assert.Contains(t, touches[1], "Local repository")
	assert.NotContains(t, touches[1], "example.com/team/parent")
}

func TestObserveRepositoryTouchesCodexCodeMode(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"app", "lib", "docs"} {
		repo := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/"+name+".git\n"), 0o644))
	}

	t.Run("structured code-mode extraction", func(t *testing.T) {
		database := dbtest.OpenTestDB(t)
		e := newTestProcessor(t, database, testConfig{Machine: "local"})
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
		require.NoError(t, e.Writer.ObserveRepositoryTouches(t.Context(), db.Session{ID: "cx", Agent: string(parser.AgentCodex), Machine: "local", Cwd: root}, msgs))
		for i, tc := range cases {
			if len(tc.want) == 0 {
				assert.Empty(t, msgs[0].ToolCalls[i].RepositoryTouches, "case %q must not produce a touch", tc.name)
				continue
			}
			assert.Equal(t, tc.want, syncfixture.TouchLabels(msgs[0].ToolCalls[i]), "case %q", tc.name)
			if tc.wantReadOnly {
				require.Len(t, msgs[0].ToolCalls[i].RepositoryTouches, 1, "case %q", tc.name)
				assert.True(t, msgs[0].ToolCalls[i].RepositoryTouches[0].ReadOnly, "case %q must be marked read-only", tc.name)
			}
		}
	})

	t.Run("completed patch keeps script touch order", func(t *testing.T) {
		database := dbtest.OpenTestDB(t)
		e := newTestProcessor(t, database, testConfig{Machine: "local"})
		for _, wait := range []bool{false, true} {
			t.Run(fmt.Sprintf("wait=%t", wait), func(t *testing.T) {
				script := fmt.Sprintf(`const path = "app/main.go"; await tools.apply_patch("*** Begin Patch\n*** Update File: " + path + "\n@@\n-a\n+b\n*** End Patch"); await tools.exec_command({ cmd: "make", workdir: %q });`, filepath.Join(root, "lib"))
				msgs := []db.Message{{ToolCalls: []db.ToolCall{{ToolName: "exec", Category: "Bash", InputJSON: script}}}}
				if wait {
					msgs = append(msgs, db.Message{ToolCalls: []db.ToolCall{{ToolName: "wait"}}})
				}
				msgs = append(msgs, db.Message{SourceSubtype: parser.SourceSubtypeCodexPatchEvent, ToolCalls: []db.ToolCall{{ToolName: "apply_patch", Category: "Edit", FilePath: "app/main.go"}}})
				require.NoError(t, e.Writer.ObserveRepositoryTouches(t.Context(), db.Session{ID: "cx", Agent: string(parser.AgentCodex), Machine: "local", Cwd: root}, msgs))
				assert.Equal(t, []string{"lib"}, syncfixture.TouchLabels(msgs[0].ToolCalls[0]))
				assert.Empty(t, msgs[len(msgs)-1].ToolCalls[0].RepositoryTouches)
			})
		}
	})

	t.Run("reporting attribution", func(t *testing.T) {
		database := dbtest.OpenTestDB(t)
		require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
		processor := newTestProcessor(t, database, testConfig{Machine: "local"})
		start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
		appDir := filepath.Join(root, "app")
		libDir := filepath.Join(root, "lib")
		docsDir := filepath.Join(root, "docs")
		write := sessionwrite.PendingWrite{
			Sess: parser.ParsedSession{
				ID: "codex-cm", Agent: parser.AgentCodex, Machine: "local",
				Project: "app", Cwd: appDir, StartCwd: appDir, GitRemote: "https://example.com/app.git", StartedAt: start, EndedAt: start.Add(9 * time.Minute),
				MessageCount: 13, UserMessageCount: 5,
			},
			Msgs: []parser.ParsedMessage{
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
		outcome := processor.Writer.WriteBatchWithOutcome([]sessionwrite.PendingWrite{write}, sessionwrite.ModeDefault, true)
		require.Zero(t, outcome.FailedSessions)
		require.Equal(t, 1, outcome.WrittenSessions)

		day, err := database.ExportReportingDay(t.Context(), exportdb.ReportingExportOptions{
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
	database := dbtest.OpenTestDB(t)
	database.SetArchiveContent(config.ArchiveContentUsage)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	processor := newTestProcessor(t, database, testConfig{Machine: "local", ArchiveContent: config.ArchiveContentUsage})

	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	codexWrite := sessionwrite.PendingWrite{
		Sess: parser.ParsedSession{
			ID: "codex-usage-ro", Agent: parser.AgentCodex, Machine: "local",
			Project: "app", Cwd: appDir, StartCwd: appDir, GitRemote: "https://example.com/app.git", StartedAt: start, EndedAt: start.Add(2 * time.Minute),
			MessageCount: 2, UserMessageCount: 1,
		},
		Msgs: []parser.ParsedMessage{
			{Ordinal: 0, Role: parser.RoleUser, Content: "inspect image", Timestamp: start},
			{Ordinal: 1, Role: parser.RoleAssistant, Content: "viewed", HasToolUse: true, Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":15}`), ToolCalls: []parser.ParsedToolCall{
				{ToolUseID: "cx-ro", ToolName: "view_image", Category: "Other", InputJSON: fmt.Sprintf(`{"path":%q}`, filepath.Join(libDir, "img.png"))},
			}},
		},
	}
	claudeWrite := sessionwrite.PendingWrite{
		Sess: parser.ParsedSession{
			ID: "claude-usage-ro", Agent: parser.AgentClaude, Machine: "local",
			Project: "app", Cwd: appDir, StartCwd: appDir, GitRemote: "https://example.com/app.git", StartedAt: start, EndedAt: start.Add(2 * time.Minute),
			MessageCount: 2, UserMessageCount: 1,
		},
		Msgs: []parser.ParsedMessage{
			{Ordinal: 0, Role: parser.RoleUser, Content: "read file", Timestamp: start},
			{Ordinal: 1, Role: parser.RoleAssistant, Content: "read", HasToolUse: true, Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":25}`), ToolCalls: []parser.ParsedToolCall{
				{ToolUseID: "cl-ro", ToolName: "Read", Category: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(libDir, "file.go"))},
			}},
		},
	}
	codeModeWrite := sessionwrite.PendingWrite{
		Sess: parser.ParsedSession{
			ID: "codex-cm-usage-ro", Agent: parser.AgentCodex, Machine: "local",
			Project: "app", Cwd: appDir, StartCwd: appDir, GitRemote: "https://example.com/app.git", StartedAt: start, EndedAt: start.Add(2 * time.Minute),
			MessageCount: 2, UserMessageCount: 1,
		},
		Msgs: []parser.ParsedMessage{
			{Ordinal: 0, Role: parser.RoleUser, Content: "view image via exec", Timestamp: start},
			{Ordinal: 1, Role: parser.RoleAssistant, Content: "viewed", HasToolUse: true, Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{
				{ToolUseID: "cm-ro", ToolName: "exec", Category: "Bash", InputJSON: fmt.Sprintf(`await tools.view_image({ path: %q });`, filepath.Join(libDir, "img.png"))},
			}},
		},
	}
	outcome := processor.Writer.WriteBatchWithOutcome([]sessionwrite.PendingWrite{codexWrite, claudeWrite, codeModeWrite}, sessionwrite.ModeDefault, true)
	require.Zero(t, outcome.FailedSessions)

	// Simulate pre-v213 usage-only rows that persisted repository_touches without read_only.
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE tool_calls SET repository_touches = REPLACE(repository_touches, ',"read_only":true', '') WHERE session_id IN ('codex-usage-ro', 'claude-usage-ro', 'codex-cm-usage-ro')`)
		return err
	}))
	for _, sid := range []string{"codex-usage-ro", "claude-usage-ro", "codex-cm-usage-ro"} {
		touches := syncfixture.StoredRepositoryTouches(t, database, sid)
		require.Contains(t, touches[1], "example.com/lib")
		require.NotContains(t, touches[1], `"read_only":true`)
	}

	// Remove the lib checkout on disk before reparsing, so no fresh reference resolves.
	require.NoError(t, os.RemoveAll(libDir))
	rewriteRepositoryTouch(t, processor, codexWrite, 1)
	rewriteRepositoryTouch(t, processor, claudeWrite, 1)
	rewriteRepositoryTouch(t, processor, codeModeWrite, 1)

	for _, sid := range []string{"codex-usage-ro", "claude-usage-ro", "codex-cm-usage-ro"} {
		touches := syncfixture.StoredRepositoryTouches(t, database, sid)
		assert.Contains(t, touches[1], "example.com/lib", "saved identity must be preserved for %s", sid)
		assert.Contains(t, touches[1], `"read_only":true`, "carried touch must gain read_only=true for %s", sid)
	}

	day, err := database.ExportReportingDay(t.Context(), exportdb.ReportingExportOptions{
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
