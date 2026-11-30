package sync

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testutil"
)

func writeClaudeCommitSession(t *testing.T, path, sessionID, cwd string, commits []struct {
	prompt  string
	toolID  string
	command string
	result  string
	ts      string
},
) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	var lines []byte
	for _, c := range commits {
		userRec := map[string]any{
			"type":      "user",
			"sessionId": sessionID,
			"cwd":       cwd,
			"timestamp": c.ts,
			"message": map[string]any{
				"role":    "user",
				"content": c.prompt,
			},
		}
		assistantRec := map[string]any{
			"type":      "assistant",
			"sessionId": sessionID,
			"cwd":       cwd,
			"timestamp": c.ts,
			"message": map[string]any{
				"role": "assistant",
				"content": []map[string]any{
					{
						"type":  "tool_use",
						"id":    c.toolID,
						"name":  "Bash",
						"input": map[string]any{"command": c.command},
					},
				},
			},
		}
		resultRec := map[string]any{
			"type":      "user",
			"sessionId": sessionID,
			"cwd":       cwd,
			"timestamp": c.ts,
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{
						"type":        "tool_result",
						"tool_use_id": c.toolID,
						"content":     c.result,
					},
				},
			},
		}
		for _, rec := range []map[string]any{userRec, assistantRec, resultRec} {
			b, err := json.Marshal(rec)
			require.NoError(t, err)
			lines = append(lines, b...)
			lines = append(lines, '\n')
		}
	}
	require.NoError(t, os.WriteFile(path, lines, 0o600))
}

func TestSyncResolvesTranscriptCommitLinksToFullSHA(t *testing.T) {
	for _, tc := range []struct {
		name       string
		initArgs   []string
		remoteURL  string
		wantOrigin string
		wantSHALen int
	}{
		{
			name:       "sha1",
			initArgs:   []string{"init", "-q", "-b", "main"},
			remoteURL:  "https://github.com/example/app.git",
			wantOrigin: "github.com/example/app",
			wantSHALen: 40,
		},
		{
			name:       "sha256",
			initArgs:   []string{"init", "--object-format=sha256", "-q", "-b", "main"},
			remoteURL:  "git@github.com:example/sha256-app.git",
			wantOrigin: "github.com/example/sha256-app",
			wantSHALen: 64,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.IsolateGit(t)
			database := openTestDB(t)
			root := t.TempDir()
			repo := t.TempDir()
			runGit(t, repo, tc.initArgs...)
			runGit(t, repo, "remote", "add", "origin", tc.remoteURL)
			runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Fix parser bug")
			firstSHA := runGit(t, repo, "rev-parse", "HEAD")
			require.Len(t, firstSHA, tc.wantSHALen)

			runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Actual second subject")
			secondSHA := runGit(t, repo, "rev-parse", "HEAD")
			require.Len(t, secondSHA, tc.wantSHALen)

			sessionPath := filepath.Join(root, "project-a", "sess-"+tc.name+".jsonl")
			writeClaudeCommitSession(t, sessionPath, "sess-"+tc.name, repo, []struct {
				prompt  string
				toolID  string
				command string
				result  string
				ts      string
			}{
				{
					prompt:  "Fix the parser bug",
					toolID:  "call-1",
					command: "git commit -m 'Fix parser bug'",
					result:  fmt.Sprintf("[main %s] Fix parser bug", firstSHA[:7]),
					ts:      "2026-10-30T10:00:00Z",
				},
				{
					prompt:  "Mismatch commit",
					toolID:  "call-2",
					command: "git commit -m 'Different subject'",
					result:  fmt.Sprintf("[main %s] Different subject", secondSHA[:7]),
					ts:      "2026-10-30T10:05:00Z",
				},
			})

			engine := NewEngine(t.Context(), database, EngineConfig{
				Machine:   "local",
				AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
			})
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(t.Context(), nil)
			require.Equal(t, 1, stats.Synced)

			list, err := database.SessionCommitLinks(t.Context(), "sess-"+tc.name)
			require.NoError(t, err)
			require.Len(t, list.Commits, 1, "only the subject-verified commit should be stored")
			link := list.Commits[0]
			assert.Equal(t, firstSHA, link.SHA)
			assert.Equal(t, "transcript", link.Source)
			assert.Equal(t, tc.wantOrigin, link.Origin)
			assert.Equal(t, "Fix parser bug", link.Subject)
			require.NotNil(t, link.Turn)
			assert.Equal(t, "Fix the parser bug", link.Turn.Text)

			// Full SHA lookup with matching origin succeeds; mismatched origin returns empty.
			byOrigin, err := database.CommitSessionLinks(t.Context(), []string{firstSHA}, tc.remoteURL)
			require.NoError(t, err)
			require.Len(t, byOrigin.Commits, 1)
			require.Len(t, byOrigin.Commits[0].Links, 1)
			assert.Equal(t, firstSHA, byOrigin.Commits[0].Links[0].SHA)

			wrongOrigin, err := database.CommitSessionLinks(t.Context(), []string{firstSHA}, "github.com/other/repo")
			require.NoError(t, err)
			require.Len(t, wrongOrigin.Commits, 1)
			assert.Empty(t, wrongOrigin.Commits[0].Links)

			// Unresolved / mismatched second commit was never stored.
			missing, err := database.CommitSessionLinks(t.Context(), []string{secondSHA, secondSHA[:7]}, "")
			require.NoError(t, err)
			assert.Empty(t, missing.Commits[0].Links)
			assert.Empty(t, missing.Commits[1].Links)
		})
	}
}

func TestSyncPathsResolvesTranscriptCommitLinksIncremental(t *testing.T) {
	testutil.IsolateGit(t)
	database := openTestDB(t)
	root := t.TempDir()
	repo := t.TempDir()
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "https://github.com/example/incremental.git")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "First commit")
	firstSHA := runGit(t, repo, "rev-parse", "HEAD")

	sessionPath := filepath.Join(root, "project-a", "inc-sess.jsonl")
	writeClaudeCommitSession(t, sessionPath, "inc-sess", repo, []struct {
		prompt  string
		toolID  string
		command string
		result  string
		ts      string
	}{
		{
			prompt:  "Make first commit",
			toolID:  "call-1",
			command: "git commit -m 'First commit'",
			result:  fmt.Sprintf("[main %s] First commit", firstSHA[:7]),
			ts:      "2026-10-30T10:00:00Z",
		},
	})

	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
	})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)

	// Append a second commit to the repo and to the existing transcript.
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Second commit")
	secondSHA := runGit(t, repo, "rev-parse", "HEAD")

	extraRecords := []map[string]any{
		{
			"type": "user", "sessionId": "inc-sess", "cwd": repo, "timestamp": "2026-10-30T10:10:00Z",
			"message": map[string]any{"role": "user", "content": "Make second commit"},
		},
		{
			"type": "assistant", "sessionId": "inc-sess", "cwd": repo, "timestamp": "2026-10-30T10:10:01Z",
			"message": map[string]any{
				"role": "assistant",
				"content": []map[string]any{
					{"type": "tool_use", "id": "call-2", "name": "Bash", "input": map[string]any{"command": "git commit -m 'Second commit'"}},
				},
			},
		},
		{
			"type": "user", "sessionId": "inc-sess", "cwd": repo, "timestamp": "2026-10-30T10:10:02Z",
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{"type": "tool_result", "tool_use_id": "call-2", "content": fmt.Sprintf("[main %s] Second commit", secondSHA[:7])},
				},
			},
		},
	}
	f, err := os.OpenFile(sessionPath, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	for _, rec := range extraRecords {
		b, err := json.Marshal(rec)
		require.NoError(t, err)
		_, err = f.Write(append(b, '\n'))
		require.NoError(t, err)
	}
	require.NoError(t, f.Close())

	engine.SyncPaths([]string{sessionPath})

	list, err := database.SessionCommitLinks(t.Context(), "inc-sess")
	require.NoError(t, err)
	require.Len(t, list.Commits, 2)
	assert.Equal(t, []string{firstSHA, secondSHA}, []string{list.Commits[0].SHA, list.Commits[1].SHA})
	for _, c := range list.Commits {
		assert.Equal(t, "github.com/example/incremental", c.Origin)
	}
}

func TestResolvedTranscriptCommitLinksSurviveCheckoutRemovalAcrossRewriteAndResync(t *testing.T) {
	testutil.IsolateGit(t)
	database := openTestDB(t)
	root := t.TempDir()
	repo := t.TempDir()
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "https://github.com/example/survive.git")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Preserved commit")
	fullSHA := runGit(t, repo, "rev-parse", "HEAD")

	sessionPath := filepath.Join(root, "project-a", "survive-sess.jsonl")
	writeClaudeCommitSession(t, sessionPath, "survive-sess", repo, []struct {
		prompt  string
		toolID  string
		command string
		result  string
		ts      string
	}{
		{
			prompt:  "Record commit",
			toolID:  "call-1",
			command: "git commit -m 'Preserved commit'",
			result:  fmt.Sprintf("[main %s] Preserved commit", fullSHA[:7]),
			ts:      "2026-10-30T10:00:00Z",
		},
	})

	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
	})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)

	// Confirm initial resolution succeeded.
	list, err := database.SessionCommitLinks(t.Context(), "survive-sess")
	require.NoError(t, err)
	require.Len(t, list.Commits, 1)
	assert.Equal(t, fullSHA, list.Commits[0].SHA)
	assert.Equal(t, "github.com/example/survive", list.Commits[0].Origin)

	// Delete the checkout completely.
	require.NoError(t, os.RemoveAll(repo))

	// A brand-new session referencing a missing repo must store nothing.
	unreachablePath := filepath.Join(root, "project-a", "missing-repo.jsonl")
	writeClaudeCommitSession(t, unreachablePath, "missing-repo", repo, []struct {
		prompt  string
		toolID  string
		command string
		result  string
		ts      string
	}{
		{
			prompt:  "Unresolvable commit",
			toolID:  "call-1",
			command: "git commit -m 'Preserved commit'",
			result:  fmt.Sprintf("[main %s] Preserved commit", fullSHA[:7]),
			ts:      "2026-10-30T10:01:00Z",
		},
	})

	// Append a trailing message to the surviving session and resync both.
	trailing, err := json.Marshal(map[string]any{
		"type": "user", "sessionId": "survive-sess", "cwd": repo, "timestamp": "2026-10-30T10:05:00Z",
		"message": map[string]any{"role": "user", "content": "Follow-up after checkout removal"},
	})
	require.NoError(t, err)
	f, err := os.OpenFile(sessionPath, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.Write(append(trailing, '\n'))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	engine.SyncPaths([]string{sessionPath, unreachablePath})

	list, err = database.SessionCommitLinks(t.Context(), "survive-sess")
	require.NoError(t, err)
	require.Len(t, list.Commits, 1, "resolved full SHA must survive incremental append after checkout removal")
	assert.Equal(t, fullSHA, list.Commits[0].SHA)
	assert.Equal(t, "github.com/example/survive", list.Commits[0].Origin)

	missingList, err := database.SessionCommitLinks(t.Context(), "missing-repo")
	require.NoError(t, err)
	assert.Empty(t, missingList.Commits, "short SHA from unreachable checkout must not be stored")

	// Full archive ResyncAll must also preserve the already-resolved link.
	stats := engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "warnings: %v", stats.Warnings)

	list, err = database.SessionCommitLinks(t.Context(), "survive-sess")
	require.NoError(t, err)
	require.Len(t, list.Commits, 1, "resolved full SHA must survive ResyncAll after checkout removal")
	assert.Equal(t, fullSHA, list.Commits[0].SHA)
	assert.Equal(t, "github.com/example/survive", list.Commits[0].Origin)
}

func TestReconcileCommitTrailersResolvesPendingBackfill(t *testing.T) {
	testutil.IsolateGit(t)
	database := openTestDB(t)
	repo := t.TempDir()
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "https://github.com/example/legacy.git")
	runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Legacy commit")
	fullSHA := runGit(t, repo, "rev-parse", "HEAD")

	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:      "legacy-sess",
		Agent:   "claude",
		Project: "legacy",
		Machine: "local",
		Cwd:     repo,
	}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{SessionID: "legacy-sess", Ordinal: 0, Role: "user", Content: "Commit legacy fix"},
		{SessionID: "legacy-sess", Ordinal: 1, Role: "assistant", Timestamp: "2026-10-30T10:00:00Z", ToolCalls: []db.ToolCall{
			{
				SessionID:     "legacy-sess",
				ToolName:      "Bash",
				Category:      "Bash",
				ToolUseID:     "legacy-call",
				InputJSON:     `{"command":"git commit -m 'Legacy commit'"}`,
				ResultContent: fmt.Sprintf("[main %s] Legacy commit", fullSHA[:7]),
			},
		}},
	}))

	// Short transcript prefix was not stored on InsertMessages.
	before, err := database.SessionCommitLinks(t.Context(), "legacy-sess")
	require.NoError(t, err)
	assert.Empty(t, before.Commits)

	// Mark the one-time backfill pending as open() does on upgraded archives.
	conn, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(t.Context(), `INSERT OR REPLACE INTO stats(key,value) VALUES ('commit_links_full_sha_resolve_pending',1)`)
	require.NoError(t, err)

	pending, err := database.CommitLinksFullSHAResolvePending(t.Context())
	require.NoError(t, err)
	require.True(t, pending)

	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	engine.ReconcileCommitTrailers(t.Context())

	pending, err = database.CommitLinksFullSHAResolvePending(t.Context())
	require.NoError(t, err)
	assert.False(t, pending, "pending marker should be cleared after reconciliation")

	after, err := database.SessionCommitLinks(t.Context(), "legacy-sess")
	require.NoError(t, err)
	require.Len(t, after.Commits, 1)
	assert.Equal(t, fullSHA, after.Commits[0].SHA)
	assert.Equal(t, "github.com/example/legacy", after.Commits[0].Origin)
}

func TestResolveTranscriptCommitLinksRespectsCwdFilterAndProtectedPaths(t *testing.T) {
	t.Run("cwd filter", func(t *testing.T) {
		testutil.IsolateGit(t)
		database := openTestDB(t)
		root, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		allowedRepo := filepath.Join(root, "allowed")
		blockedRepo := filepath.Join(root, "blocked")
		for _, dir := range []string{allowedRepo, blockedRepo} {
			require.NoError(t, os.Mkdir(dir, 0o700))
			runGit(t, dir, "init", "-q", "-b", "main")
			runGit(t, dir, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Filtered commit")
		}
		allowedSHA := runGit(t, allowedRepo, "rev-parse", "HEAD")
		blockedSHA := runGit(t, blockedRepo, "rev-parse", "HEAD")

		for _, item := range []struct{ id, repo, sha string }{
			{"s-allowed", allowedRepo, allowedSHA},
			{"s-blocked", blockedRepo, blockedSHA},
		} {
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: item.id, Agent: "claude", Project: "p", Machine: "local", Cwd: item.repo}))
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
				{SessionID: item.id, Ordinal: 0, Role: "user", Content: "Commit"},
				{SessionID: item.id, Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{
					{SessionID: item.id, ToolName: "Bash", Category: "Bash", ToolUseID: "c1", InputJSON: `{"command":"git commit -m 'Filtered commit'"}`, ResultContent: fmt.Sprintf("[main %s] Filtered commit", item.sha[:7])},
				}},
			}))
		}

		engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local", IncludeCwdPrefixes: []string{allowedRepo}})
		t.Cleanup(engine.Close)
		stored := engine.resolveAllTranscriptCommitLinksLocked(t.Context())
		assert.Equal(t, 1, stored)

		allowedList, err := database.SessionCommitLinks(t.Context(), "s-allowed")
		require.NoError(t, err)
		require.Len(t, allowedList.Commits, 1)
		assert.Equal(t, allowedSHA, allowedList.Commits[0].SHA)

		blockedList, err := database.SessionCommitLinks(t.Context(), "s-blocked")
		require.NoError(t, err)
		assert.Empty(t, blockedList.Commits)
	})

	t.Run("protected git config", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("the probe classifier walks POSIX paths and symlinks")
		}
		for _, allow := range []bool{false, true} {
			name := "blocked"
			if allow {
				name = "allowed"
			}
			t.Run(name, func(t *testing.T) {
				testutil.IsolateGit(t)
				home := t.TempDir()
				repo := filepath.Join(home, "src", "repo")
				require.NoError(t, os.MkdirAll(repo, 0o700))
				runGit(t, repo, "init", "-q", "-b", "main")
				runGit(t, repo, "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Protected commit")
				sha := runGit(t, repo, "rev-parse", "HEAD")

				cfg := filepath.Join(repo, ".git", "config")
				target := filepath.Join(home, "Documents", "config")
				require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o700))
				require.NoError(t, os.Rename(cfg, target))
				require.NoError(t, os.Symlink(target, cfg))

				database := openTestDB(t)
				require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "prot-sess", Agent: "claude", Project: "p", Machine: "local", Cwd: repo}))
				require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
					{SessionID: "prot-sess", Ordinal: 0, Role: "user", Content: "Commit"},
					{SessionID: "prot-sess", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{
						{SessionID: "prot-sess", ToolName: "Bash", Category: "Bash", ToolUseID: "c1", InputJSON: `{"command":"git commit -m 'Protected commit'"}`, ResultContent: fmt.Sprintf("[main %s] Protected commit", sha[:7])},
					}},
				}))

				engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local", ScanProtectedPaths: allow})
				t.Cleanup(engine.Close)
				engine.goos = "darwin"
				engine.homeDir = home
				engine.resolveAllTranscriptCommitLinksLocked(t.Context())

				list, err := database.SessionCommitLinks(t.Context(), "prot-sess")
				require.NoError(t, err)
				if allow {
					require.Len(t, list.Commits, 1)
					assert.Equal(t, sha, list.Commits[0].SHA)
				} else {
					assert.Empty(t, list.Commits)
				}
			})
		}
	})
}
