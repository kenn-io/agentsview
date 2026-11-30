package sync

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	gitlog "go.kenn.io/agentsview/internal/db/git"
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

func TestSyncResolvesSHA256CoreAbbrev40CommitLinks(t *testing.T) {
	testutil.IsolateGit(t)
	database := openTestDB(t)
	root, repo := t.TempDir(), t.TempDir()
	runGit(t, repo, "init", "--object-format=sha256", "-q", "-b", "main")
	runGit(t, repo, "config", "core.abbrev", "40")
	runGit(t, repo, "remote", "add", "origin", "https://github.com/example/sha256-abbrev40.git")
	commitOut := runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "SHA256 abbrev 40")
	fullSHA := runGit(t, repo, "rev-parse", "HEAD")
	require.Len(t, fullSHA, 64)
	require.Contains(t, commitOut, fullSHA[:40])

	path := filepath.Join(root, "p", "sha256-40.jsonl")
	appendClaudeCommitTurn(t, path, "sha256-40", repo, "Commit", "c1", "git commit -m 'SHA256 abbrev 40'", fmt.Sprintf("[main %s] SHA256 abbrev 40", fullSHA[:40]), "2026-10-30T10:00:00Z")
	// Include a non-existent 40-char prefix to confirm SHA-256 repos do not retain
	// unresolvable 40-character prefixes as if they were full SHA-1 IDs.
	missing40 := strings.Repeat("a", 40)
	appendClaudeCommitTurn(t, path, "sha256-40", repo, "Missing", "c2", "git commit -m 'Missing'", fmt.Sprintf("[main %s] Missing", missing40), "2026-10-30T10:01:00Z")

	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	list, err := database.SessionCommitLinks(t.Context(), "sha256-40")
	require.NoError(t, err)
	require.Len(t, list.Commits, 1)
	assert.Equal(t, fullSHA, list.Commits[0].SHA)
	assert.Equal(t, "github.com/example/sha256-abbrev40", list.Commits[0].Origin)

	byFull, err := database.CommitSessionLinks(t.Context(), []string{fullSHA}, "https://github.com/example/sha256-abbrev40.git")
	require.NoError(t, err)
	require.Len(t, byFull.Commits[0].Links, 1)
	assert.Equal(t, "sha256-40", byFull.Commits[0].Links[0].SessionID)

	by40, err := database.CommitSessionLinks(t.Context(), []string{fullSHA[:40]}, "")
	require.NoError(t, err)
	assert.Empty(t, by40.Commits[0].Links, "tentative 40-char SHA-256 prefix must be replaced, not retained")

	// Removing the checkout and triggering a transcript rewrite preserves the 64-char SHA.
	require.NoError(t, os.RemoveAll(repo))
	appendClaudeCommitTurn(t, path, "sha256-40", repo, "After delete", "c3", "git commit -m 'Gone'", "[main 1234567] Gone", "2026-10-30T10:02:00Z")
	engine.SyncPaths([]string{path})

	after, err := database.SessionCommitLinks(t.Context(), "sha256-40")
	require.NoError(t, err)
	require.Len(t, after.Commits, 1)
	assert.Equal(t, fullSHA, after.Commits[0].SHA)
	assert.Equal(t, "github.com/example/sha256-abbrev40", after.Commits[0].Origin)

	// A SHA-256 core.abbrev=40 checkout deleted or blocked before first sync must
	// not publish the unverified 40-character prefix as if it were a full SHA-1.
	goneDB := openTestDB(t)
	goneRoot := t.TempDir()
	appendClaudeCommitTurn(t, filepath.Join(goneRoot, "p", "gone-40.jsonl"), "gone-40", repo, "Commit", "c1", "git commit -m 'SHA256 abbrev 40'", fmt.Sprintf("[main %s] SHA256 abbrev 40", fullSHA[:40]), "2026-10-30T10:00:00Z")
	goneEngine := NewEngine(t.Context(), goneDB, EngineConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {goneRoot}},
	})
	t.Cleanup(goneEngine.Close)
	goneEngine.SyncAll(t.Context(), nil)
	goneList, err := goneDB.SessionCommitLinks(t.Context(), "gone-40")
	require.NoError(t, err)
	assert.Empty(t, goneList.Commits, "unverified 40-char prefix from deleted checkout must not be published")

	// A SHA-1 repository with core.abbrev=40 and no remote verifies object format
	// as sha1, publishes the 40-char ID, and preserves it after checkout removal.
	sha1Repo := t.TempDir()
	runGit(t, sha1Repo, "init", "-q", "-b", "main")
	runGit(t, sha1Repo, "config", "core.abbrev", "40")
	runGit(t, sha1Repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "SHA1 abbrev 40")
	sha1Full := runGit(t, sha1Repo, "rev-parse", "HEAD")
	require.Len(t, sha1Full, 40)

	sha1Root := t.TempDir()
	sha1Path := filepath.Join(sha1Root, "p", "sha1-40.jsonl")
	appendClaudeCommitTurn(t, sha1Path, "sha1-40", sha1Repo, "Commit", "c1", "git commit -m 'SHA1 abbrev 40'", fmt.Sprintf("[main %s] SHA1 abbrev 40", sha1Full), "2026-10-30T10:00:00Z")
	sha1DB := openTestDB(t)
	sha1Engine := NewEngine(t.Context(), sha1DB, EngineConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {sha1Root}},
	})
	t.Cleanup(sha1Engine.Close)
	sha1Engine.SyncAll(t.Context(), nil)
	sha1List, err := sha1DB.SessionCommitLinks(t.Context(), "sha1-40")
	require.NoError(t, err)
	require.Len(t, sha1List.Commits, 1)
	assert.Equal(t, sha1Full, sha1List.Commits[0].SHA)

	// Replacing the SHA-1 checkout (which had no remote) with an UNRELATED SHA-1
	// repository carrying a remote must preserve the original SHA-1 link without
	// misattributing the unrelated repository's remote to it.
	require.NoError(t, os.RemoveAll(sha1Repo))
	require.NoError(t, os.MkdirAll(sha1Repo, 0o700))
	runGit(t, sha1Repo, "init", "-q", "-b", "main")
	runGit(t, sha1Repo, "remote", "add", "origin", "https://github.com/example/unrelated-sha1.git")
	runGit(t, sha1Repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Unrelated SHA1")
	unrelatedSHA1 := runGit(t, sha1Repo, "rev-parse", "HEAD")
	require.Len(t, unrelatedSHA1, 40)

	appendClaudeCommitTurn(t, sha1Path, "sha1-40", sha1Repo, "Unrelated", "c2", "git commit -m 'Unrelated SHA1'", fmt.Sprintf("[main %s] Unrelated SHA1", unrelatedSHA1[:7]), "2026-10-30T10:01:00Z")
	sha1Engine.SyncPaths([]string{sha1Path})
	sha1Mid, err := sha1DB.SessionCommitLinks(t.Context(), "sha1-40")
	require.NoError(t, err)
	require.Len(t, sha1Mid.Commits, 2)
	assert.Equal(t, sha1Full, sha1Mid.Commits[0].SHA)
	assert.Empty(t, sha1Mid.Commits[0].Origin, "verified SHA-1 link must not adopt an unrelated same-format repository's remote")
	assert.Equal(t, unrelatedSHA1, sha1Mid.Commits[1].SHA)
	assert.Equal(t, "github.com/example/unrelated-sha1", sha1Mid.Commits[1].Origin)

	// Replacing the checkout with a SHA-256 repo and appending again must still
	// preserve both earlier verified SHA-1 links and resolve the new SHA-256 commit.
	require.NoError(t, os.RemoveAll(sha1Repo))
	require.NoError(t, os.MkdirAll(sha1Repo, 0o700))
	runGit(t, sha1Repo, "init", "--object-format=sha256", "-q", "-b", "main")
	runGit(t, sha1Repo, "remote", "add", "origin", "https://github.com/example/replaced-sha256.git")
	runGit(t, sha1Repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Replacement SHA256")
	replacedSHA256 := runGit(t, sha1Repo, "rev-parse", "HEAD")
	require.Len(t, replacedSHA256, 64)

	appendClaudeCommitTurn(t, sha1Path, "sha1-40", sha1Repo, "Later", "c3", "git commit -m 'Replacement SHA256'", fmt.Sprintf("[main %s] Replacement SHA256", replacedSHA256[:7]), "2026-10-30T10:02:00Z")
	sha1Engine.SyncPaths([]string{sha1Path})
	sha1After, err := sha1DB.SessionCommitLinks(t.Context(), "sha1-40")
	require.NoError(t, err)
	require.Len(t, sha1After.Commits, 3)
	assert.Equal(t, sha1Full, sha1After.Commits[0].SHA)
	assert.Empty(t, sha1After.Commits[0].Origin, "verified SHA-1 link must not adopt replacement SHA-256 remote")
	assert.Equal(t, unrelatedSHA1, sha1After.Commits[1].SHA)
	assert.Equal(t, "github.com/example/unrelated-sha1", sha1After.Commits[1].Origin)
	assert.Equal(t, replacedSHA256, sha1After.Commits[2].SHA)
	assert.Equal(t, "github.com/example/replaced-sha256", sha1After.Commits[2].Origin)

	// Conversely, adding a remote to the SAME remote-less checkout verifies the
	// commit exists there and populates origin on the verified link.
	sameRepo := t.TempDir()
	runGit(t, sameRepo, "init", "--object-format=sha256", "-q", "-b", "main")
	runGit(t, sameRepo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Same repo first")
	sameFirst := runGit(t, sameRepo, "rev-parse", "HEAD")
	require.Len(t, sameFirst, 64)

	samePath := filepath.Join(sha1Root, "p", "same-later-remote.jsonl")
	appendClaudeCommitTurn(t, samePath, "same-later-remote", sameRepo, "First", "c1", "git commit -m 'Same repo first'", fmt.Sprintf("[main %s] Same repo first", sameFirst), "2026-10-30T10:03:00Z")
	sha1Engine.SyncPaths([]string{samePath})
	sameBefore, err := sha1DB.SessionCommitLinks(t.Context(), "same-later-remote")
	require.NoError(t, err)
	require.Len(t, sameBefore.Commits, 1)
	assert.Equal(t, sameFirst, sameBefore.Commits[0].SHA)
	assert.Empty(t, sameBefore.Commits[0].Origin)

	runGit(t, sameRepo, "remote", "add", "origin", "https://github.com/example/added-later.git")
	runGit(t, sameRepo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Same repo second")
	sameSecond := runGit(t, sameRepo, "rev-parse", "HEAD")
	appendClaudeCommitTurn(t, samePath, "same-later-remote", sameRepo, "Second", "c2", "git commit -m 'Same repo second'", fmt.Sprintf("[main %s] Same repo second", sameSecond[:7]), "2026-10-30T10:04:00Z")
	sha1Engine.SyncPaths([]string{samePath})
	sameAfter, err := sha1DB.SessionCommitLinks(t.Context(), "same-later-remote")
	require.NoError(t, err)
	require.Len(t, sameAfter.Commits, 2)
	assert.Equal(t, sameFirst, sameAfter.Commits[0].SHA)
	assert.Equal(t, "github.com/example/added-later", sameAfter.Commits[0].Origin)
	assert.Equal(t, sameSecond, sameAfter.Commits[1].SHA)
	assert.Equal(t, "github.com/example/added-later", sameAfter.Commits[1].Origin)
}

func TestResyncResolvesCopiedOrphanedCommitLinks(t *testing.T) {
	testutil.IsolateGit(t)
	database := openTestDB(t)
	root, repo := t.TempDir(), t.TempDir()
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "https://github.com/example/orphan-resync.git")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Orphan commit")
	fullSHA := runGit(t, repo, "rev-parse", "HEAD")

	// Store a session whose source file no longer exists, containing a git commit
	// with an abbreviated SHA and no git push, without pre-resolved commit_links.
	deletedPath := filepath.Join(root, "deleted", "orphan-commit.jsonl")
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "orphan-commit", Agent: "claude", Project: "p", Machine: "local",
		Cwd: repo, FilePath: &deletedPath,
	}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{SessionID: "orphan-commit", Ordinal: 0, Role: "user", Content: "Commit"},
		{SessionID: "orphan-commit", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{
			SessionID: "orphan-commit", ToolName: "Bash", Category: "Bash", ToolUseID: "c1",
			InputJSON:     `{"command":"git commit -m 'Orphan commit'"}`,
			ResultContent: fmt.Sprintf("[main %s] Orphan commit", fullSHA[:7]),
		}}},
	}))

	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
	})
	t.Cleanup(engine.Close)

	stats := engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "resync warnings: %v", stats.Warnings)

	list, err := database.SessionCommitLinks(t.Context(), "orphan-commit")
	require.NoError(t, err)
	require.Len(t, list.Commits, 1)
	assert.Equal(t, fullSHA, list.Commits[0].SHA)
	assert.Equal(t, "github.com/example/orphan-resync", list.Commits[0].Origin)
}

func TestResolvePendingCommitLinksFairBudgetAndRotation(t *testing.T) {
	testutil.IsolateGit(t)
	database := openTestDB(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	mkRepo := func(name, remote, subject string) (string, string) {
		dir := filepath.Join(base, name)
		require.NoError(t, os.Mkdir(dir, 0o700))
		runGit(t, dir, "init", "-q", "-b", "main")
		runGit(t, dir, "remote", "add", "origin", remote)
		runGit(t, dir, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", subject)
		return dir, runGit(t, dir, "rev-parse", "HEAD")
	}
	repoA, shaA := mkRepo("a-slow", "https://github.com/example/a.git", "Commit A")
	repoB, shaB := mkRepo("b-healthy", "https://github.com/example/b.git", "Commit B")
	repoC, shaC := mkRepo("c-healthy", "https://github.com/example/c.git", "Commit C")

	for _, item := range []struct{ id, repo, sha, subj string }{
		{"s-a", repoA, shaA, "Commit A"},
		{"s-b", repoB, shaB, "Commit B"},
		{"s-c", repoC, shaC, "Commit C"},
	} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: item.id, Agent: "claude", Project: "p", Machine: "local", Cwd: item.repo}))
		require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
			{SessionID: item.id, Ordinal: 0, Role: "user", Content: "Commit"},
			{SessionID: item.id, Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{
				SessionID: item.id, ToolName: "Bash", Category: "Bash", ToolUseID: "c1",
				InputJSON:     fmt.Sprintf(`{"command":"git commit -m '%s'"}`, item.subj),
				ResultContent: fmt.Sprintf("[main %s] %s", item.sha[:7], item.subj),
			}}},
		}))
	}

	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)

	var attempted []string
	engine.resolveCommitPrefixesHook = func(ctx context.Context, repo string, candidates []gitlog.CommitPrefixCandidate) (map[gitlog.CommitPrefixCandidate]string, error) {
		attempted = append(attempted, repo)
		dl, ok := ctx.Deadline()
		require.True(t, ok, "each repository attempt must have a bounded deadline")
		if repo == repoA {
			// First of 3 repositories gets ~1/3 of the 60s budget, never the full 60s.
			assert.LessOrEqual(t, time.Until(dl), defaultCommitLinkResolveBudget/2)
			return nil, context.DeadlineExceeded
		}
		require.NoError(t, ctx.Err())
		return gitlog.ResolveCommitPrefixes(ctx, repo, candidates)
	}

	// Pass 1: repoA exhausts its fair slice, while healthy repoB and repoC still
	// resolve within the same pass and clear the queue.
	engine.SyncAll(t.Context(), nil)
	assert.Equal(t, []string{repoA, repoB, repoC}, attempted)

	for _, item := range []struct{ id, sha string }{{"s-b", shaB}, {"s-c", shaC}} {
		list, err := database.SessionCommitLinks(t.Context(), item.id)
		require.NoError(t, err)
		require.Len(t, list.Commits, 1, "healthy repo %s must not be starved by slow repoA", item.id)
		assert.Equal(t, item.sha, list.Commits[0].SHA)
	}
	queued, err := database.PendingCommitLinkSessions(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"s-a"}, queued)

	// Re-queue s-b and force repoA to rotate behind repoB via the cursor.
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "s-b2", Agent: "claude", Project: "p", Machine: "local", Cwd: repoB}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{SessionID: "s-b2", Ordinal: 0, Role: "user", Content: "Commit"},
		{SessionID: "s-b2", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{
			SessionID: "s-b2", ToolName: "Bash", Category: "Bash", ToolUseID: "c1",
			InputJSON:     `{"command":"git commit -m 'Commit B'"}`,
			ResultContent: fmt.Sprintf("[main %s] Commit B", shaB[:7]),
		}}},
	}))
	engine.commitLinkRepoCursor = repoA
	attempted = nil
	engine.resolveCommitPrefixesHook = func(ctx context.Context, repo string, candidates []gitlog.CommitPrefixCandidate) (map[gitlog.CommitPrefixCandidate]string, error) {
		attempted = append(attempted, repo)
		return gitlog.ResolveCommitPrefixes(ctx, repo, candidates)
	}
	engine.SyncAll(t.Context(), nil)
	assert.Equal(t, []string{repoB, repoA}, attempted, "cursor must rotate past the previously slow repository")

	listA, err := database.SessionCommitLinks(t.Context(), "s-a")
	require.NoError(t, err)
	require.Len(t, listA.Commits, 1)
	assert.Equal(t, shaA, listA.Commits[0].SHA)
	queued, err = database.PendingCommitLinkSessions(t.Context())
	require.NoError(t, err)
	assert.Empty(t, queued)
}

func TestPollProviderRootsGroupedRetriesFailedCommitLinkResolution(t *testing.T) {
	testutil.IsolateGit(t)
	database := openTestDB(t)
	root, repo := t.TempDir(), t.TempDir()
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "https://github.com/example/poll-retry.git")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Poll commit")
	fullSHA := runGit(t, repo, "rev-parse", "HEAD")

	sessionPath := filepath.Join(root, "p", "poll-1.jsonl")
	appendClaudeCommitTurn(t, sessionPath, "poll-1", repo, "Commit", "c1", "git commit -m 'Poll commit'", fmt.Sprintf("[main %s] Poll commit", fullSHA[:7]), "2026-10-30T10:00:00Z")

	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
	})
	t.Cleanup(engine.Close)

	failOnce := true
	engine.resolveCommitPrefixesHook = func(ctx context.Context, r string, candidates []gitlog.CommitPrefixCandidate) (map[gitlog.CommitPrefixCandidate]string, error) {
		if failOnce {
			failOnce = false
			return nil, context.DeadlineExceeded
		}
		return gitlog.ResolveCommitPrefixes(ctx, r, candidates)
	}

	groups := []ProviderRootsGroup{{Agent: parser.AgentClaude, Roots: []string{root}}}
	require.NoError(t, engine.PollProviderRootsGrouped(t.Context(), groups, false))

	before, err := database.SessionCommitLinks(t.Context(), "poll-1")
	require.NoError(t, err)
	assert.Empty(t, before.Commits)
	queued, err := database.PendingCommitLinkSessions(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"poll-1"}, queued)

	// Next poll sees no changed files, yet retries and resolves queued commit links.
	require.NoError(t, engine.PollProviderRootsGrouped(t.Context(), groups, false))

	after, err := database.SessionCommitLinks(t.Context(), "poll-1")
	require.NoError(t, err)
	require.Len(t, after.Commits, 1)
	assert.Equal(t, fullSHA, after.Commits[0].SHA)
	assert.Equal(t, "github.com/example/poll-retry", after.Commits[0].Origin)
	queued, err = database.PendingCommitLinkSessions(t.Context())
	require.NoError(t, err)
	assert.Empty(t, queued)
}

func TestSyncResolvesHomeRelativeAndExplicitGitDirCommitLinks(t *testing.T) {
	testutil.IsolateGit(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	fakeHome := filepath.Join(base, "home")
	homeRepo := filepath.Join(fakeHome, "src", "home-repo")
	require.NoError(t, os.MkdirAll(homeRepo, 0o700))
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)

	runGit(t, homeRepo, "init", "-q", "-b", "main")
	runGit(t, homeRepo, "remote", "add", "origin", "https://github.com/example/home-repo.git")
	runGit(t, homeRepo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Home commit")
	homeSHA := runGit(t, homeRepo, "rev-parse", "HEAD")

	explicitRepo := filepath.Join(base, "explicit-repo")
	outside := filepath.Join(base, "outside")
	outsideSub := filepath.Join(outside, "sub")
	workTree := filepath.Join(base, "wt")
	for _, dir := range []string{explicitRepo, outsideSub, workTree} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	runGit(t, explicitRepo, "init", "-q", "-b", "main")
	runGit(t, explicitRepo, "remote", "add", "origin", "https://github.com/example/explicit-gitdir.git")
	runGit(t, explicitRepo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Outside commit")
	explicitSHA := runGit(t, explicitRepo, "rev-parse", "HEAD")

	root := t.TempDir()
	appendClaudeCommitTurn(t, filepath.Join(root, "p", "home-ok.jsonl"), "home-ok", outside, "Commit in home", "c1", "cd ~/src/home-repo && git commit -m 'Home commit'", fmt.Sprintf("[main %s] Home commit", homeSHA[:7]), "2026-10-30T10:00:00Z")
	appendClaudeCommitTurn(t, filepath.Join(root, "p", "home-quoted.jsonl"), "home-quoted", outside, "Quoted tilde", "c1", "cd '~/src/home-repo' && git commit -m 'Home commit'", fmt.Sprintf("[main %s] Home commit", homeSHA[:7]), "2026-10-30T10:01:00Z")
	appendClaudeCommitTurn(t, filepath.Join(root, "p", "gitdir-ok.jsonl"), "gitdir-ok", outside, "Outside commit", "c1", fmt.Sprintf("git --git-dir=../../explicit-repo/.git -C sub --work-tree=%s commit -m 'Outside commit'", workTree), fmt.Sprintf("[main %s] Outside commit", explicitSHA[:7]), "2026-10-30T10:02:00Z")

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)

	homeList, err := database.SessionCommitLinks(t.Context(), "home-ok")
	require.NoError(t, err)
	require.Len(t, homeList.Commits, 1)
	assert.Equal(t, homeSHA, homeList.Commits[0].SHA)
	assert.Equal(t, "github.com/example/home-repo", homeList.Commits[0].Origin)

	quotedList, err := database.SessionCommitLinks(t.Context(), "home-quoted")
	require.NoError(t, err)
	assert.Empty(t, quotedList.Commits, "quoted tilde must not expand to HOME")

	gitdirList, err := database.SessionCommitLinks(t.Context(), "gitdir-ok")
	require.NoError(t, err)
	require.Len(t, gitdirList.Commits, 1)
	assert.Equal(t, explicitSHA, gitdirList.Commits[0].SHA)
	assert.Equal(t, "github.com/example/explicit-gitdir", gitdirList.Commits[0].Origin)

	// Confirm cwd allowlist still blocks expanded ~ and explicit --git-dir targets.
	filteredDB := openTestDB(t)
	filteredEngine := NewEngine(t.Context(), filteredDB, EngineConfig{
		Machine:            "local",
		AgentDirs:          map[parser.AgentType][]string{parser.AgentClaude: {root}},
		IncludeCwdPrefixes: []string{outside},
	})
	t.Cleanup(filteredEngine.Close)
	filteredEngine.SyncAll(t.Context(), nil)
	for _, id := range []string{"home-ok", "gitdir-ok"} {
		blocked, err := filteredDB.SessionCommitLinks(t.Context(), id)
		require.NoError(t, err)
		assert.Empty(t, blocked.Commits, "include_cwd_prefixes must still block %s", id)
	}
}

func TestReconcileCommitTrailersRetriesPendingTranscriptLinksAndEmits(t *testing.T) {
	testutil.IsolateGit(t)
	database := openTestDB(t)
	repo := t.TempDir()
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "https://github.com/example/maint.git")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Untagged commit")
	untaggedSHA := runGit(t, repo, "rev-parse", "HEAD")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Tagged commit\n\nAgent-Session: claude:maint-trailer")
	taggedSHA := runGit(t, repo, "rev-parse", "HEAD")

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "maint-trailer", Agent: "claude", Project: "p", Machine: "local", Cwd: repo}))
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "maint-transcript", Agent: "claude", Project: "p", Machine: "local", Cwd: repo}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{SessionID: "maint-transcript", Ordinal: 0, Role: "user", Content: "Commit"},
		{SessionID: "maint-transcript", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{
			SessionID: "maint-transcript", ToolName: "Bash", Category: "Bash", ToolUseID: "c1",
			InputJSON:     `{"command":"git commit -m 'Untagged commit'"}`,
			ResultContent: fmt.Sprintf("[main %s] Untagged commit", untaggedSHA[:7]),
		}}},
	}))

	emitter := &fakeEmitter{}
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	engine.emitter = emitter

	// First scheduled maintenance pass fails prefix resolution: trailer scan
	// still succeeds and emits, while the transcript session remains queued.
	engine.resolveCommitPrefixesHook = func(context.Context, string, []gitlog.CommitPrefixCandidate) (map[gitlog.CommitPrefixCandidate]string, error) {
		return nil, context.DeadlineExceeded
	}
	engine.ReconcileCommitTrailers(t.Context())

	trailerLinks, err := database.SessionCommitLinks(t.Context(), "maint-trailer")
	require.NoError(t, err)
	require.Len(t, trailerLinks.Commits, 1)
	assert.Equal(t, taggedSHA, trailerLinks.Commits[0].SHA)
	assert.Equal(t, "trailer", trailerLinks.Commits[0].Source)

	queued, err := database.PendingCommitLinkSessions(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"maint-transcript"}, queued)
	assert.Equal(t, []string{"sessions"}, emitter.got())

	// Second scheduled maintenance pass has no new trailers, retries the queued
	// transcript link, clears the queue, and emits "sessions".
	engine.resolveCommitPrefixesHook = nil
	engine.ReconcileCommitTrailers(t.Context())

	transcriptLinks, err := database.SessionCommitLinks(t.Context(), "maint-transcript")
	require.NoError(t, err)
	require.Len(t, transcriptLinks.Commits, 1)
	assert.Equal(t, untaggedSHA, transcriptLinks.Commits[0].SHA)
	assert.Equal(t, "github.com/example/maint", transcriptLinks.Commits[0].Origin)

	queued, err = database.PendingCommitLinkSessions(t.Context())
	require.NoError(t, err)
	assert.Empty(t, queued)
	assert.Equal(t, []string{"sessions", "sessions"}, emitter.got())
}

func TestSyncResolvesCommitAfterGitInitRefreshesCachedMiss(t *testing.T) {
	testutil.IsolateGit(t)
	database := openTestDB(t)
	root, repo := t.TempDir(), t.TempDir()

	// First sync observes the directory before git init and caches a non-repo miss.
	path := filepath.Join(root, "p", "late-init.jsonl")
	appendClaudeCommitTurn(t, path, "late-init", repo, "Inspect dir", "c0", "ls", "empty", "2026-10-30T10:00:00Z")

	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	// Initialize the repository and commit within the cache TTL on the same engine.
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "https://github.com/example/late-init.git")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Initial commit")
	fullSHA := runGit(t, repo, "rev-parse", "HEAD")

	appendClaudeCommitTurn(t, path, "late-init", repo, "Init and commit", "c1", "git commit -m 'Initial commit'", fmt.Sprintf("[main %s] Initial commit", fullSHA[:7]), "2026-10-30T10:00:10Z")
	engine.SyncPaths([]string{path})

	list, err := database.SessionCommitLinks(t.Context(), "late-init")
	require.NoError(t, err)
	require.Len(t, list.Commits, 1)
	assert.Equal(t, fullSHA, list.Commits[0].SHA)
	assert.Equal(t, "github.com/example/late-init", list.Commits[0].Origin)
}

func TestSyncResolvesUpdatedRemoteOriginWithinCacheTTL(t *testing.T) {
	testutil.IsolateGit(t)
	database := openTestDB(t)
	root, repo := t.TempDir(), t.TempDir()
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "https://github.com/example/old-origin.git")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "First commit")
	firstSHA := runGit(t, repo, "rev-parse", "HEAD")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "First trailer\n\nAgent-Session: claude:trailer-remote")
	firstTrailerSHA := runGit(t, repo, "rev-parse", "HEAD")

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "trailer-remote", Agent: "claude", Project: "p", Machine: "local", Cwd: repo}))
	path := filepath.Join(root, "p", "remote-change.jsonl")
	appendClaudeCommitTurn(t, path, "remote-change", repo, "First", "c1", "git commit -m 'First commit'", fmt.Sprintf("[main %s] First commit", firstSHA[:7]), "2026-10-30T10:00:00Z")

	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	// Change the remote URL and make a second transcript commit within the 1-minute cache TTL.
	runGit(t, repo, "remote", "set-url", "origin", "https://github.com/example/new-origin.git")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Second commit")
	secondSHA := runGit(t, repo, "rev-parse", "HEAD")

	appendClaudeCommitTurn(t, path, "remote-change", repo, "Second", "c2", "git commit -m 'Second commit'", fmt.Sprintf("[main %s] Second commit", secondSHA[:7]), "2026-10-30T10:00:10Z")
	engine.SyncPaths([]string{path})

	list, err := database.SessionCommitLinks(t.Context(), "remote-change")
	require.NoError(t, err)
	require.Len(t, list.Commits, 2)
	assert.Equal(t, firstSHA, list.Commits[0].SHA)
	assert.Equal(t, "github.com/example/old-origin", list.Commits[0].Origin, "previously resolved origin must be preserved")
	assert.Equal(t, secondSHA, list.Commits[1].SHA)
	assert.Equal(t, "github.com/example/new-origin", list.Commits[1].Origin, "new commit must pick up updated remote origin")

	// Change the remote URL again and create a commit linked only via its
	// Agent-Session trailer (with no transcript sync) so ReconcileCommitTrailers
	// must refresh the cached identity itself.
	runGit(t, repo, "remote", "set-url", "origin", "https://github.com/example/trailer-only-origin.git")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Second trailer\n\nAgent-Session: claude:trailer-remote")
	secondTrailerSHA := runGit(t, repo, "rev-parse", "HEAD")
	engine.ReconcileCommitTrailers(t.Context())

	trailers, err := database.SessionCommitLinks(t.Context(), "trailer-remote")
	require.NoError(t, err)
	require.Len(t, trailers.Commits, 2)
	trailerOriginBySHA := map[string]string{}
	for _, c := range trailers.Commits {
		trailerOriginBySHA[c.SHA] = c.Origin
	}
	assert.Equal(t, "github.com/example/old-origin", trailerOriginBySHA[firstTrailerSHA], "existing trailer origin must be preserved")
	assert.Equal(t, "github.com/example/trailer-only-origin", trailerOriginBySHA[secondTrailerSHA], "newly scanned trailer must record updated remote origin")
}

func TestUpgradeBackfillVerifiesLegacy40CharSHA256Prefixes(t *testing.T) {
	testutil.IsolateGit(t)
	repoReachable := t.TempDir()
	runGit(t, repoReachable, "init", "--object-format=sha256", "-q", "-b", "main")
	runGit(t, repoReachable, "config", "core.abbrev", "40")
	runGit(t, repoReachable, "remote", "add", "origin", "https://github.com/example/upgraded-sha256.git")
	runGit(t, repoReachable, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Legacy SHA256")
	fullSHA := runGit(t, repoReachable, "rev-parse", "HEAD")
	require.Len(t, fullSHA, 64)

	missingRepo := filepath.Join(t.TempDir(), "deleted-sha256-repo")
	missing40 := strings.Repeat("b", 40)

	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	d, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	for _, item := range []struct{ id, cwd, sha40, subj string }{
		{"legacy-ok", repoReachable, fullSHA[:40], "Legacy SHA256"},
		{"legacy-gone", missingRepo, missing40, "Deleted SHA256"},
	} {
		require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: item.id, Agent: "claude", Project: "p", Machine: "local", Cwd: item.cwd}))
		require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
			{SessionID: item.id, Ordinal: 0, Role: "user", Content: "Commit"},
			{SessionID: item.id, Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{
				SessionID: item.id, ToolName: "Bash", Category: "Bash", ToolUseID: "c1",
				InputJSON:     fmt.Sprintf(`{"command":"git commit -m '%s'"}`, item.subj),
				ResultContent: fmt.Sprintf("[main %s] %s", item.sha40, item.subj),
			}}},
		}))
		// Simulate pre-v3 archive rows storing unverified 40-char SHA-256 abbreviations.
		_, err = d.StoreResolvedCommitLinks(t.Context(), []db.CommitLink{{
			SessionID: item.id, SHA: item.sha40, Branch: "main", Subject: item.subj,
			Repository: item.cwd, MessageOrdinal: 1, CallIndex: 0, ToolUseID: "c1",
		}})
		require.NoError(t, err)
	}
	// Also seed a permanently deleted session carrying both a legacy unverified
	// 40-char transcript row and an independent full trailer link.
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "legacy-deleted", Agent: "claude", Project: "p", Machine: "local", Cwd: missingRepo}))
	_, err = d.StoreResolvedCommitLinks(t.Context(), []db.CommitLink{{
		SessionID: "legacy-deleted", SHA: strings.Repeat("c", 40), Branch: "main", Subject: "Legacy deleted",
		Repository: missingRepo, MessageOrdinal: 1, CallIndex: 0, ToolUseID: "c1",
	}})
	require.NoError(t, err)
	_, err = d.StoreTrailerCommitLinks(t.Context(), missingRepo, "https://github.com/example/upgraded-sha256.git", []gitlog.TrailerCommit{{
		SHA: fullSHA, Branch: "main", Subject: "Independent trailer", CommittedAt: "2026-10-30T10:00:00Z", Sessions: []string{"claude:legacy-deleted"},
	}})
	require.NoError(t, err)
	require.NoError(t, d.DeleteSession(t.Context(), "legacy-deleted"))

	// Reset the v3 backfill marker via raw SQL and reopen to trigger the one-time upgrade backfill.
	require.NoError(t, d.Close())

	rawDB, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = rawDB.ExecContext(t.Context(), `DELETE FROM stats WHERE key='commit_links_backfill_v3'; DELETE FROM commit_link_resolve_queue`)
	require.NoError(t, err)
	require.NoError(t, rawDB.Close())

	upgraded, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })

	// Upgrade backfill must drop unverified legacy 40-char rows (including on
	// permanently deleted sessions) while preserving independent trailer rows.
	for _, id := range []string{"legacy-ok", "legacy-gone"} {
		list, err := upgraded.SessionCommitLinks(t.Context(), id)
		require.NoError(t, err)
		assert.Empty(t, list.Commits, "unverified legacy 40-char row for %s must not stay published on upgrade", id)
	}
	deletedList, err := upgraded.SessionCommitLinks(t.Context(), "legacy-deleted")
	require.NoError(t, err)
	require.Len(t, deletedList.Commits, 1)
	assert.Equal(t, fullSHA, deletedList.Commits[0].SHA)
	assert.Equal(t, "trailer", deletedList.Commits[0].Source)
	queued, err := upgraded.PendingCommitLinkSessions(t.Context())
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"legacy-ok", "legacy-gone"}, queued)

	// Next sync expands the reachable SHA-256 commit to 64 chars and keeps the
	// deleted checkout's unverified 40-char prefix omitted.
	engine := NewEngine(t.Context(), upgraded, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)

	okList, err := upgraded.SessionCommitLinks(t.Context(), "legacy-ok")
	require.NoError(t, err)
	require.Len(t, okList.Commits, 1)
	assert.Equal(t, fullSHA, okList.Commits[0].SHA)
	assert.Equal(t, "github.com/example/upgraded-sha256", okList.Commits[0].Origin)

	goneList, err := upgraded.SessionCommitLinks(t.Context(), "legacy-gone")
	require.NoError(t, err)
	assert.Empty(t, goneList.Commits, "deleted SHA-256 checkout must not publish unverified 40-char prefix")
}
