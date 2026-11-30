package sync

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testutil"
)

func appendClaudeCommitTurn(t *testing.T, path, sessionID, cwd, prompt, toolID, command, result, ts string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	records := []map[string]any{
		{"type": "user", "sessionId": sessionID, "cwd": cwd, "timestamp": ts, "message": map[string]any{"role": "user", "content": prompt}},
		{"type": "assistant", "sessionId": sessionID, "cwd": cwd, "timestamp": ts, "message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": toolID, "name": "Bash", "input": map[string]any{"command": command}}}}},
		{"type": "user", "sessionId": sessionID, "cwd": cwd, "timestamp": ts, "message": map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": toolID, "content": result}}}},
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	for _, rec := range records {
		b, err := json.Marshal(rec)
		require.NoError(t, err)
		_, err = f.Write(append(b, '\n'))
		require.NoError(t, err)
	}
}

func TestSyncResolvesTranscriptCommitLinksToFullSHA(t *testing.T) {
	for _, tc := range []struct {
		name, remote, wantOrigin string
		initArgs                 []string
		shaLen                   int
	}{
		{name: "sha1", initArgs: []string{"init", "-q", "-b", "main"}, remote: "https://github.com/example/app.git", wantOrigin: "github.com/example/app", shaLen: 40},
		{name: "sha256", initArgs: []string{"init", "--object-format=sha256", "-q", "-b", "main"}, remote: "git@github.com:example/sha256-app.git", wantOrigin: "github.com/example/sha256-app", shaLen: 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.IsolateGit(t)
			database := openTestDB(t)
			root, repo := t.TempDir(), t.TempDir()
			runGit(t, repo, tc.initArgs...)
			runGit(t, repo, "remote", "add", "origin", tc.remote)
			runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Fix parser bug")
			first := runGit(t, repo, "rev-parse", "HEAD")
			require.Len(t, first, tc.shaLen)

			runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Actual subject")
			second := runGit(t, repo, "rev-parse", "HEAD")

			sessionID := "sess-" + tc.name
			path := filepath.Join(root, "project-a", sessionID+".jsonl")
			appendClaudeCommitTurn(t, path, sessionID, repo, "Fix the parser bug", "c1", "git commit -m 'Fix parser bug'", fmt.Sprintf("[main %s] Fix parser bug", first[:7]), "2026-10-30T10:00:00Z")
			appendClaudeCommitTurn(t, path, sessionID, repo, "Wrong subject", "c2", "git commit -m 'Different'", fmt.Sprintf("[main %s] Different", second[:7]), "2026-10-30T10:05:00Z")

			engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			list, err := database.SessionCommitLinks(t.Context(), sessionID)
			require.NoError(t, err)
			require.Len(t, list.Commits, 1, "subject-mismatched short prefix must not be stored")
			assert.Equal(t, first, list.Commits[0].SHA)
			assert.Equal(t, tc.wantOrigin, list.Commits[0].Origin)

			byOrigin, err := database.CommitSessionLinks(t.Context(), []string{first}, tc.remote)
			require.NoError(t, err)
			require.Len(t, byOrigin.Commits[0].Links, 1)

			wrongOrigin, err := database.CommitSessionLinks(t.Context(), []string{first}, "github.com/other/repo")
			require.NoError(t, err)
			assert.Empty(t, wrongOrigin.Commits[0].Links)
		})
	}
}

func TestSyncPathsResolvesIncrementalAndPreservesAcrossCheckoutRemoval(t *testing.T) {
	testutil.IsolateGit(t)
	database := openTestDB(t)
	root, repo := t.TempDir(), t.TempDir()
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "https://github.com/example/inc.git")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "First")
	first := runGit(t, repo, "rev-parse", "HEAD")

	path := filepath.Join(root, "project-a", "inc.jsonl")
	appendClaudeCommitTurn(t, path, "inc", repo, "First prompt", "c1", "git commit -m First", fmt.Sprintf("[main %s] First", first[:7]), "2026-10-30T10:00:00Z")

	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)

	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Second")
	second := runGit(t, repo, "rev-parse", "HEAD")
	appendClaudeCommitTurn(t, path, "inc", repo, "Second prompt", "c2", "git commit -m Second", fmt.Sprintf("[main %s] Second", second[:7]), "2026-10-30T10:05:00Z")
	engine.SyncPaths([]string{path})

	list, err := database.SessionCommitLinks(t.Context(), "inc")
	require.NoError(t, err)
	require.Len(t, list.Commits, 2)
	assert.Equal(t, []string{first, second}, []string{list.Commits[0].SHA, list.Commits[1].SHA})

	// Removing the checkout does not wipe previously resolved links even when a
	// later commit call triggers refreshSessionCommitLinksTx, while a brand-new
	// session in the missing checkout stores nothing.
	require.NoError(t, os.RemoveAll(repo))
	missingPath := filepath.Join(root, "project-a", "missing.jsonl")
	appendClaudeCommitTurn(t, missingPath, "missing", repo, "Missing", "c1", "git commit -m First", fmt.Sprintf("[main %s] First", first[:7]), "2026-10-30T10:06:00Z")
	appendClaudeCommitTurn(t, path, "inc", repo, "After delete", "c3", "git commit -m Unresolvable", "[main 9999999] Unresolvable", "2026-10-30T10:07:00Z")
	engine.SyncPaths([]string{path, missingPath})

	list, err = database.SessionCommitLinks(t.Context(), "inc")
	require.NoError(t, err)
	require.Len(t, list.Commits, 2)
	assert.Equal(t, []string{first, second}, []string{list.Commits[0].SHA, list.Commits[1].SHA})

	missingList, err := database.SessionCommitLinks(t.Context(), "missing")
	require.NoError(t, err)
	assert.Empty(t, missingList.Commits)
}

func TestSyncAllResolvesQueuedCommitLinksAfterCancellation(t *testing.T) {
	testutil.IsolateGit(t)
	database := openTestDB(t)
	repo := t.TempDir()
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "https://github.com/example/upgrade.git")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Historical commit")
	fullSHA := runGit(t, repo, "rev-parse", "HEAD")

	// Writing a transcript with an abbreviated SHA atomically enqueues the session.
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "hist", Agent: "claude", Project: "p", Machine: "local", Cwd: repo}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{SessionID: "hist", Ordinal: 0, Role: "user", Content: "Commit"},
		{SessionID: "hist", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{SessionID: "hist", ToolName: "Bash", Category: "Bash", ToolUseID: "c1", InputJSON: `{"command":"git commit -m 'Historical commit'"}`, ResultContent: fmt.Sprintf("[main %s] Historical commit", fullSHA[:7])}}},
	}))
	queued, err := database.PendingCommitLinkSessions(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"hist"}, queued)

	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)

	// A canceled sync must keep the session queued for retry.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	engine.SyncAll(canceled, nil)
	queued, err = database.PendingCommitLinkSessions(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"hist"}, queued)

	// Next sync resolves the queued unchanged session and clears the queue.
	engine.SyncAll(t.Context(), nil)
	queued, err = database.PendingCommitLinkSessions(t.Context())
	require.NoError(t, err)
	assert.Empty(t, queued)

	list, err := database.SessionCommitLinks(t.Context(), "hist")
	require.NoError(t, err)
	require.Len(t, list.Commits, 1)
	assert.Equal(t, fullSHA, list.Commits[0].SHA)
	assert.Equal(t, "github.com/example/upgrade", list.Commits[0].Origin)
}

func TestSyncAllResolvesDBBackedGooseCommitLinks(t *testing.T) {
	testutil.IsolateGit(t)
	repo := t.TempDir()
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "https://github.com/example/goose-app.git")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Goose commit")
	fullSHA := runGit(t, repo, "rev-parse", "HEAD")

	pathRoot, _, sourceDB := writeSyncGooseDB(t)
	_, err := sourceDB.ExecContext(t.Context(), `UPDATE sessions SET working_dir = ? WHERE id = 'session-001'`, repo)
	require.NoError(t, err)
	insertSyncGooseMessage(t, sourceDB, "assistant", `[
		{"type":"toolRequest","id":"call-commit","toolCall":{"status":"success","value":{"name":"shell","arguments":{"command":"git commit -m 'Goose commit'"}}}}
	]`, 1_700_000_002)
	insertSyncGooseMessage(t, sourceDB, "user", fmt.Sprintf(`[
		{"type":"toolResponse","id":"call-commit","toolResult":{"status":"success","value":{"content":[{"type":"text","text":"[main %s] Goose commit"}]}}}
	]`, fullSHA[:7]), 1_700_000_003)

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentGoose: {pathRoot}},
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	list, err := database.SessionCommitLinks(t.Context(), "goose:session-001")
	require.NoError(t, err)
	require.Len(t, list.Commits, 1)
	assert.Equal(t, fullSHA, list.Commits[0].SHA)
	assert.Equal(t, "github.com/example/goose-app", list.Commits[0].Origin)
}

func TestReconcileProviderRootsResolvesCommitLinks(t *testing.T) {
	testutil.IsolateGit(t)
	database := openTestDB(t)
	rootA, rootB, repo := t.TempDir(), t.TempDir(), t.TempDir()
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "https://github.com/example/reconcile.git")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "First reconciled")
	first := runGit(t, repo, "rev-parse", "HEAD")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Second reconciled")
	second := runGit(t, repo, "rev-parse", "HEAD")

	appendClaudeCommitTurn(t, filepath.Join(rootA, "p", "rec-a.jsonl"), "rec-a", repo, "First", "c1", "git commit -m 'First reconciled'", fmt.Sprintf("[main %s] First reconciled", first[:7]), "2026-10-30T10:00:00Z")
	appendClaudeCommitTurn(t, filepath.Join(rootB, "p", "rec-b.jsonl"), "rec-b", repo, "Second", "c1", "git commit -m 'Second reconciled'", fmt.Sprintf("[main %s] Second reconciled", second[:7]), "2026-10-30T10:05:00Z")

	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {rootA, rootB}},
	})
	t.Cleanup(engine.Close)

	require.NoError(t, engine.ReconcileProviderRoots(t.Context(), parser.AgentClaude, []string{rootA}))
	listA, err := database.SessionCommitLinks(t.Context(), "rec-a")
	require.NoError(t, err)
	require.Len(t, listA.Commits, 1)
	assert.Equal(t, first, listA.Commits[0].SHA)
	assert.Equal(t, "github.com/example/reconcile", listA.Commits[0].Origin)

	require.NoError(t, engine.ReconcileProviderRootsGrouped(t.Context(), []ProviderRootsGroup{
		{Agent: parser.AgentClaude, Roots: []string{rootB}},
	}))
	listB, err := database.SessionCommitLinks(t.Context(), "rec-b")
	require.NoError(t, err)
	require.Len(t, listB.Commits, 1)
	assert.Equal(t, second, listB.Commits[0].SHA)
	assert.Equal(t, "github.com/example/reconcile", listB.Commits[0].Origin)
}

func TestResolveTranscriptCommitLinksCwdFilter(t *testing.T) {
	testutil.IsolateGit(t)
	database := openTestDB(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	allowed, blocked := filepath.Join(root, "allowed"), filepath.Join(root, "blocked")
	for _, dir := range []string{allowed, blocked} {
		require.NoError(t, os.Mkdir(dir, 0o700))
		runGit(t, dir, "init", "-q", "-b", "main")
		runGit(t, dir, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Filtered")
	}
	allowedSHA := runGit(t, allowed, "rev-parse", "HEAD")
	blockedSHA := runGit(t, blocked, "rev-parse", "HEAD")

	for _, item := range []struct{ id, repo, sha string }{{"s-ok", allowed, allowedSHA}, {"s-no", blocked, blockedSHA}} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: item.id, Agent: "claude", Project: "p", Machine: "local", Cwd: item.repo}))
		require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
			{SessionID: item.id, Ordinal: 0, Role: "user", Content: "Commit"},
			{SessionID: item.id, Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{SessionID: item.id, ToolName: "Bash", Category: "Bash", ToolUseID: "c1", InputJSON: `{"command":"git commit -m Filtered"}`, ResultContent: fmt.Sprintf("[main %s] Filtered", item.sha[:7])}}},
		}))
	}

	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local", IncludeCwdPrefixes: []string{allowed}})
	t.Cleanup(engine.Close)
	assert.Equal(t, 1, engine.resolvePendingCommitLinksLocked(t.Context()))

	okList, err := database.SessionCommitLinks(t.Context(), "s-ok")
	require.NoError(t, err)
	require.Len(t, okList.Commits, 1)
	assert.Equal(t, allowedSHA, okList.Commits[0].SHA)

	noList, err := database.SessionCommitLinks(t.Context(), "s-no")
	require.NoError(t, err)
	assert.Empty(t, noList.Commits)
}
