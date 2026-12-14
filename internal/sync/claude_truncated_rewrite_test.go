package sync_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func claudeUsageAssistantJSON(
	uuid, parentUUID, msgID, ts, text string, outTokens int,
) string {
	return fmt.Sprintf(
		`{"type":"assistant","timestamp":%q,"uuid":%q,"parentUuid":%q,"message":{"id":%q,"model":"claude-sonnet-4-20250514","content":[{"type":"text","text":%q}],"usage":{"input_tokens":100,"output_tokens":%d}}}`,
		ts, uuid, parentUUID, msgID, text, outTokens,
	)
}

func claudeUUIDUserJSON(uuid, parentUUID, ts, text string) string {
	if parentUUID == "" {
		return fmt.Sprintf(
			`{"type":"user","timestamp":%q,"uuid":%q,"message":{"content":%q}}`,
			ts, uuid, text,
		)
	}
	return fmt.Sprintf(
		`{"type":"user","timestamp":%q,"uuid":%q,"parentUuid":%q,"message":{"content":%q}}`,
		ts, uuid, parentUUID, text,
	)
}

func TestClaudeTruncatedRewritePreservesArchiveAndSurvivesRemovalRestart(t *testing.T) {
	t.Parallel()
	claudeDir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	database, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	dbOpen := true
	t.Cleanup(func() {
		if dbOpen {
			_ = database.Close()
		}
	})

	cfg := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeDir},
		},
		Machine: "local",
	}
	engine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)

	lines := []string{
		claudeUUIDUserJSON("u1", "", "2026-01-01T00:00:00Z", "first prompt"),
		claudeUsageAssistantJSON("a1", "u1", "m1", "2026-01-01T00:00:01Z", "first reply", 10),
		claudeUUIDUserJSON("u2", "a1", "2026-01-01T00:00:02Z", "second prompt"),
		claudeUsageAssistantJSON("a2", "u2", "m2", "2026-01-01T00:00:03Z", "second reply", 10),
		claudeUUIDUserJSON("u3", "a2", "2026-01-01T00:00:04Z", "third prompt"),
		claudeUsageAssistantJSON("a3", "u3", "m3", "2026-01-01T00:00:05Z", "answer with finaleproof", 10),
	}
	projDir := filepath.Join(claudeDir, "proj")
	require.NoError(t, os.MkdirAll(projDir, 0o755))
	path := filepath.Join(projDir, "truncated-keep.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(lines...)), 0o644))

	engine.SyncAll(t.Context(), nil)

	assertArchiveIntact := func(d *db.DB, label string) {
		t.Helper()
		sess, err := d.GetSessionFull(t.Context(), "truncated-keep")
		require.NoError(t, err, label)
		require.NotNil(t, sess, label)
		assert.False(t, sess.IsTruncated, label)
		assert.Equal(t, 6, sess.MessageCount, label)

		msgs, err := d.GetAllMessages(t.Context(), "truncated-keep")
		require.NoError(t, err, label)
		require.Len(t, msgs, 6, label)
		assert.Equal(t, "answer with finaleproof", msgs[5].Content, label)

		usage, err := d.GetSessionUsage(t.Context(), "truncated-keep", false)
		require.NoError(t, err, label)
		assert.Equal(t, 30, usage.TotalOutputTokens, label)

		page, err := d.Search(t.Context(), db.SearchFilter{Query: "finaleproof"})
		require.NoError(t, err, label)
		assert.Len(t, page.Results, 1, label)
	}

	assertArchiveIntact(database, "initial sync")

	// Rewrite in place with first two lines plus 32 unfinished bytes of line 3
	// (no trailing newline), matching the watcher scenario in issue #3961.
	torn := testjsonl.JoinJSONL(lines[0], lines[1]) + lines[2][:32]
	require.NoError(t, os.WriteFile(path, []byte(torn), 0o644))

	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
	assertArchiveIntact(database, "after watched truncated rewrite")

	// A full sync while the file is still truncated keeps the archive intact.
	engine.SyncAll(t.Context(), nil)
	assertArchiveIntact(database, "after SyncAll while still truncated")

	// Rewriting down to only a half-written first line (0 complete messages)
	// also preserves the archive.
	require.NoError(t, os.WriteFile(path, []byte(lines[0][:32]), 0o644))
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
	assertArchiveIntact(database, "after zero-message truncated rewrite")

	// Remove the incomplete file and restart with the same database directory.
	require.NoError(t, os.Remove(path))
	engine.Close()
	require.NoError(t, database.Close())
	dbOpen = false

	reopened, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	restarted := sync.NewEngine(t.Context(), reopened, cfg)
	t.Cleanup(restarted.Close)
	restarted.SyncAll(t.Context(), nil)

	assertArchiveIntact(reopened, "after removal and restart")
}

func TestClaudeTruncatedRewriteRetriesWhenFileCompletes(t *testing.T) {
	t.Parallel()
	env := setupSingleAgentTestEnv(t, parser.AgentClaude)
	t.Cleanup(env.engine.Close)

	lines := []string{
		claudeUUIDUserJSON("u1", "", "2026-01-01T00:00:00Z", "first"),
		claudeUsageAssistantJSON("a1", "u1", "m1", "2026-01-01T00:00:01Z", "answer one", 10),
		claudeUUIDUserJSON("u2", "a1", "2026-01-01T00:00:02Z", "second"),
		claudeUsageAssistantJSON("a2", "u2", "m2", "2026-01-01T00:00:03Z", "answer two", 10),
	}
	path := env.writeClaudeSession(t, "proj", "retry-complete.jsonl", testjsonl.JoinJSONL(lines...))
	env.engine.SyncAll(t.Context(), nil)
	assertSessionMessageCount(t, env.db, "retry-complete", 4)

	// Incomplete rewrite is preserved.
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(lines[0], lines[1])+lines[2][:32]), 0o644))
	require.NoError(t, env.engine.SyncPathsContext(t.Context(), []string{path}))
	assertSessionMessageCount(t, env.db, "retry-complete", 4)

	// Completing the rewrite with additional turns updates the archive.
	completed := append(append([]string(nil), lines...),
		claudeUUIDUserJSON("u3", "a2", "2026-01-01T00:00:04Z", "third"),
		claudeUsageAssistantJSON("a3", "u3", "m3", "2026-01-01T00:00:05Z", "answer three", 10),
	)
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(completed...)), 0o644))
	require.NoError(t, env.engine.SyncPathsContext(t.Context(), []string{path}))

	assertMessageContent(t, env.db, "retry-complete",
		"first", "answer one", "second", "answer two", "third", "answer three",
	)
	sess, err := env.db.GetSessionFull(t.Context(), "retry-complete")
	require.NoError(t, err)
	assert.False(t, sess.IsTruncated)
	assert.Equal(t, db.CurrentDataVersion(), sess.DataVersion)
}

func TestClaudeTruncatedRewriteGrowthPastOldSizeDoesNotSplice(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"SyncPaths", "SyncAll", "Restart"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			claudeDir := t.TempDir()
			dbPath := filepath.Join(t.TempDir(), "sessions.db")
			database, err := db.Open(t.Context(), dbPath)
			require.NoError(t, err)
			dbOpen := true
			t.Cleanup(func() {
				if dbOpen {
					_ = database.Close()
				}
			})

			cfg := sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentClaude: {claudeDir},
				},
				Machine: "local",
			}
			engine := sync.NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)

			// Include a system record between lines so Claude parses linearly
			// (matching real CLI transcripts where incremental append does not
			// walk the parentUuid chain).
			orig := []string{
				testjsonl.ClaudeUserJSON("first", "2026-01-01T00:00:00Z"),
				testjsonl.ClaudeAssistantJSON("answer", "2026-01-01T00:00:01Z"),
				testjsonl.ClaudeUserJSON("old three", "2026-01-01T00:00:02Z"),
				testjsonl.ClaudeAssistantJSON("old four", "2026-01-01T00:00:03Z"),
				testjsonl.ClaudeUserJSON("old five", "2026-01-01T00:00:04Z"),
			}
			projDir := filepath.Join(claudeDir, "proj")
			require.NoError(t, os.MkdirAll(projDir, 0o755))
			path := filepath.Join(projDir, "splice.jsonl")
			require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(orig...)), 0o644))
			engine.SyncAll(t.Context(), nil)

			// Append one more message incrementally so a Claude parser checkpoint
			// is bootstrapped before the truncated rewrite.
			sixth := testjsonl.ClaudeAssistantJSON("old six", "2026-01-01T00:00:05Z") + "\n"
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
			require.NoError(t, err)
			_, err = f.WriteString(sixth)
			require.NoError(t, err)
			require.NoError(t, f.Close())
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
			assertMessageContent(t, database, "splice",
				"first", "answer", "old three", "old four", "old five", "old six",
			)
			origInfo, err := os.Stat(path)
			require.NoError(t, err)

			// Rewrite in place (same inode) to a truncated prefix: archive is preserved.
			torn := testjsonl.JoinJSONL(orig[0], orig[1]) + orig[2][:32]
			require.NoError(t, os.WriteFile(path, []byte(torn), 0o644))
			if mode == "SyncAll" {
				engine.SyncAll(t.Context(), nil)
			} else {
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
			}
			assertMessageContent(t, database, "splice",
				"first", "answer", "old three", "old four", "old five", "old six",
			)

			// Finish the rewrite in place (same inode) with different later
			// messages that exceed the original file size.
			rewritten := testjsonl.JoinJSONL(
				orig[0],
				orig[1],
				testjsonl.ClaudeUserJSON("NEW three with extra padding to pass old size", "2026-01-01T00:00:02Z"),
				testjsonl.ClaudeAssistantJSON("NEW four with extra padding", "2026-01-01T00:00:03Z"),
				testjsonl.ClaudeUserJSON("NEW five with extra padding", "2026-01-01T00:00:04Z"),
				testjsonl.ClaudeAssistantJSON("NEW six with extra padding", "2026-01-01T00:00:05Z"),
				testjsonl.ClaudeUserJSON("NEW seven", "2026-01-01T00:00:06Z"),
			)
			require.Greater(t, int64(len(rewritten)), origInfo.Size())
			require.NoError(t, os.WriteFile(path, []byte(rewritten), 0o644))

			switch mode {
			case "SyncPaths":
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
			case "SyncAll":
				engine.SyncAll(t.Context(), nil)
			case "Restart":
				engine.Close()
				require.NoError(t, database.Close())
				dbOpen = false
				database, err = db.Open(t.Context(), dbPath)
				require.NoError(t, err)
				dbOpen = true
				engine = sync.NewEngine(t.Context(), database, cfg)
				t.Cleanup(engine.Close)
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
			}

			assertMessageContent(t, database, "splice",
				"first",
				"answer",
				"NEW three with extra padding to pass old size",
				"NEW four with extra padding",
				"NEW five with extra padding",
				"NEW six with extra padding",
				"NEW seven",
			)
			sess, err := database.GetSessionFull(t.Context(), "splice")
			require.NoError(t, err)
			assert.False(t, sess.IsTruncated)
			assert.Equal(t, db.CurrentDataVersion(), sess.DataVersion)
		})
	}
}

func TestClaudeTruncatedFullParseAcceptsNewerStreamingUsage(t *testing.T) {
	t.Parallel()
	env := setupSingleAgentTestEnv(t, parser.AgentClaude)
	t.Cleanup(env.engine.Close)

	first := claudeUUIDUserJSON("u1", "", "2026-01-01T00:00:00Z", "question")
	part := claudeUsageAssistantJSON("a1", "u1", "m1", "2026-01-01T00:00:01Z", "partial", 10)
	last := claudeUsageAssistantJSON("a2", "a1", "m1", "2026-01-01T00:00:02Z", "partial", 20)
	nextUser := claudeUUIDUserJSON("u2", "a2", "2026-01-01T00:00:03Z", "later")
	nextReply := claudeUsageAssistantJSON("a3", "u2", "m2", "2026-01-01T00:00:04Z", "reply", 15)

	path := env.writeClaudeSession(t, "proj", "newer-chunk.jsonl", testjsonl.JoinJSONL(first, part))
	env.engine.SyncAll(t.Context(), nil)

	usage, err := env.db.GetSessionUsage(t.Context(), "newer-chunk", false)
	require.NoError(t, err)
	require.Equal(t, 10, usage.TotalOutputTokens)

	// Atomic replacement (new inode) forces a full parse containing the newer
	// 20-token chunk of the same reply plus a half-written next line.
	tmp := path + ".tmp"
	require.NoError(t, os.WriteFile(tmp, []byte(testjsonl.JoinJSONL(first, part, last)+nextUser[:32]), 0o644))
	require.NoError(t, os.Rename(tmp, path))
	require.NoError(t, env.engine.SyncPathsContext(t.Context(), []string{path}))

	usage, err = env.db.GetSessionUsage(t.Context(), "newer-chunk", false)
	require.NoError(t, err)
	assert.Equal(t, 20, usage.TotalOutputTokens)

	// Completing the torn next line must not drop "later".
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(first, part, last, nextUser, nextReply)), 0o644))
	require.NoError(t, env.engine.SyncPathsContext(t.Context(), []string{path}))
	assertMessageContent(t, env.db, "newer-chunk", "question", "partial", "later", "reply")
	usage, err = env.db.GetSessionUsage(t.Context(), "newer-chunk", false)
	require.NoError(t, err)
	assert.Equal(t, 35, usage.TotalOutputTokens)
}

func TestClaudeTruncatedRewriteAcceptsCompleteEditsAndBranchChanges(t *testing.T) {
	t.Parallel()
	env := setupSingleAgentTestEnv(t, parser.AgentClaude)
	t.Cleanup(env.engine.Close)

	orig := []string{
		claudeUUIDUserJSON("u1", "", "2026-01-01T00:00:00Z", "first"),
		claudeUsageAssistantJSON("a1", "u1", "m1", "2026-01-01T00:00:01Z", "answer one", 10),
		claudeUUIDUserJSON("u2", "a1", "2026-01-01T00:00:02Z", "second"),
		claudeUsageAssistantJSON("a2", "u2", "m2", "2026-01-01T00:00:03Z", "answer two", 10),
		claudeUUIDUserJSON("u3", "a2", "2026-01-01T00:00:04Z", "third"),
		claudeUsageAssistantJSON("a3", "u3", "m3", "2026-01-01T00:00:05Z", "answer three", 10),
	}
	path := env.writeClaudeSession(t, "proj", "edit-branch.jsonl", testjsonl.JoinJSONL(orig...))
	env.engine.SyncAll(t.Context(), nil)
	assertSessionMessageCount(t, env.db, "edit-branch", 6)

	// A complete shorter edit (trailing newline, not truncated) replaces the archive.
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(orig[0], orig[1])), 0o644))
	require.NoError(t, env.engine.SyncPathsContext(t.Context(), []string{path}))
	assertMessageContent(t, env.db, "edit-branch", "first", "answer one")

	// Restore 6 messages, then write a valid branch change.
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(orig...)), 0o644))
	require.NoError(t, env.engine.SyncPathsContext(t.Context(), []string{path}))
	assertSessionMessageCount(t, env.db, "edit-branch", 6)

	branchUser := claudeUUIDUserJSON("u2-alt", "a1", "2026-01-01T00:00:06Z", "branch prompt")
	branchReply := claudeUsageAssistantJSON("a2-alt", "u2-alt", "m2-alt", "2026-01-01T00:00:07Z", "branch answer", 12)
	// Even while a4 is half-written, the diverged branch prompt is not an
	// unchanged prefix of the old transcript, so it is accepted.
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(orig[0], orig[1], branchUser)+branchReply[:32]), 0o644))
	require.NoError(t, env.engine.SyncPathsContext(t.Context(), []string{path}))
	assertMessageContent(t, env.db, "edit-branch", "first", "answer one", "branch prompt")

	// Finishing the branch reply completes cleanly without dropping it.
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(orig[0], orig[1], branchUser, branchReply)), 0o644))
	require.NoError(t, env.engine.SyncPathsContext(t.Context(), []string{path}))
	assertMessageContent(t, env.db, "edit-branch", "first", "answer one", "branch prompt", "branch answer")
}

func TestClaudeStoredTruncatedSessionCompletesWithoutDroppingLine(t *testing.T) {
	t.Parallel()
	env := setupSingleAgentTestEnv(t, parser.AgentClaude)
	t.Cleanup(env.engine.Close)

	line1 := testjsonl.ClaudeUserJSON("first", "2026-01-01T00:00:00Z")
	line2 := testjsonl.ClaudeAssistantJSON("answer", "2026-01-01T00:00:01Z")
	line3 := testjsonl.ClaudeUserJSON("NEW three", "2026-01-01T00:00:02Z")
	line4 := testjsonl.ClaudeAssistantJSON("NEW four", "2026-01-01T00:00:03Z")

	// First sync sees a brand-new truncated file (no prior archive to preserve).
	path := env.writeClaudeSession(t, "proj", "new-truncated.jsonl", testjsonl.JoinJSONL(line1, line2)+line3[:32])
	env.engine.SyncAll(t.Context(), nil)
	assertMessageContent(t, env.db, "new-truncated", "first", "answer")
	sess, err := env.db.GetSessionFull(t.Context(), "new-truncated")
	require.NoError(t, err)
	assert.True(t, sess.IsTruncated)

	// Completing line3 and appending line4 must not skip line3 by starting
	// incremental append at the stale byte offset that included line3[:32].
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(line1, line2, line3, line4)), 0o644))
	require.NoError(t, env.engine.SyncPathsContext(t.Context(), []string{path}))
	assertMessageContent(t, env.db, "new-truncated", "first", "answer", "NEW three", "NEW four")
	sess, err = env.db.GetSessionFull(t.Context(), "new-truncated")
	require.NoError(t, err)
	assert.False(t, sess.IsTruncated)
}

func TestClaudeTruncatedRewriteDoesNotTombstoneDAGForks(t *testing.T) {
	t.Parallel()
	env := setupSingleAgentTestEnv(t, parser.AgentClaude)
	t.Cleanup(env.engine.Close)

	// Build a large-gap DAG fork (> forkThreshold turns on the first branch) so
	// Claude emits both the main session and a separate fork session.
	lines := []string{
		claudeUUIDUserJSON("u1", "", "2026-01-01T00:00:00Z", "root prompt"),
		claudeUsageAssistantJSON("a1", "u1", "m1", "2026-01-01T00:00:01Z", "root reply", 10),
		claudeUUIDUserJSON("u2", "a1", "2026-01-01T00:00:02Z", "main two"),
		claudeUsageAssistantJSON("a2", "u2", "m2", "2026-01-01T00:00:03Z", "main two reply", 10),
		claudeUUIDUserJSON("u3", "a2", "2026-01-01T00:00:04Z", "main three"),
		claudeUsageAssistantJSON("a3", "u3", "m3", "2026-01-01T00:00:05Z", "main three reply", 10),
		claudeUUIDUserJSON("u4", "a3", "2026-01-01T00:00:06Z", "main four"),
		claudeUsageAssistantJSON("a4", "u4", "m4", "2026-01-01T00:00:07Z", "main four reply", 10),
		claudeUUIDUserJSON("u5", "a4", "2026-01-01T00:00:08Z", "main five"),
		claudeUsageAssistantJSON("a5", "u5", "m5", "2026-01-01T00:00:09Z", "main five reply", 10),
		claudeUUIDUserJSON("f1", "a1", "2026-01-01T00:01:00Z", "fork prompt"),
		claudeUsageAssistantJSON("fa1", "f1", "mf1", "2026-01-01T00:01:01Z", "fork reply", 10),
	}
	path := env.writeClaudeSession(t, "proj", "forked.jsonl", testjsonl.JoinJSONL(lines...))
	env.engine.SyncAll(t.Context(), nil)

	forkID := "forked-f1"
	forkSess, err := env.db.GetSessionFull(t.Context(), forkID)
	require.NoError(t, err)
	require.NotNil(t, forkSess, "expected DAG fork session")
	assert.Nil(t, forkSess.SourceMissingAt)

	// Truncated rewrite cuts the file off before the fork branch.
	torn := testjsonl.JoinJSONL(lines[0], lines[1]) + lines[2][:32]
	require.NoError(t, os.WriteFile(path, []byte(torn), 0o644))
	require.NoError(t, env.engine.SyncPathsContext(t.Context(), []string{path}))

	// Both main and fork sessions remain intact and active (not tombstoned).
	assertSessionMessageCount(t, env.db, "forked", 10)
	forkSess, err = env.db.GetSessionFull(t.Context(), forkID)
	require.NoError(t, err)
	require.NotNil(t, forkSess)
	assert.Nil(t, forkSess.SourceMissingAt)
	assertMessageContent(t, env.db, forkID, "fork prompt", "fork reply")
}
