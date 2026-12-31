package sync_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/usagefacts"
)

func claudeUsageAssistantJSON(
	uuid, parentUUID, msgID, ts, text string, outTokens int,
) string {
	return fmt.Sprintf(
		`{"type":"assistant","timestamp":%q,"uuid":%q,"parentUuid":%q,"message":{"id":%q,"model":"claude-sonnet-4-20250514","content":[{"type":"text","text":%q}],"usage":{"input_tokens":100,"output_tokens":%d}}}`,
		ts, uuid, parentUUID, msgID, text, outTokens,
	)
}

func TestClaudeTruncatedRewritePreservesArchiveAndSurvivesRemovalRestart(t *testing.T) {
	t.Parallel()
	claudeDir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	database, err := archivedb.Wrap(db.Open(t.Context(), dbPath))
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
		testjsonl.ClaudeEntryJSON("user", "first prompt", "2026-01-01T00:00:00Z", "u1", ""),
		claudeUsageAssistantJSON("a1", "u1", "m1", "2026-01-01T00:00:01Z", "first reply", 10),
		testjsonl.ClaudeEntryJSON("user", "second prompt", "2026-01-01T00:00:02Z", "u2", "a1"),
		claudeUsageAssistantJSON("a2", "u2", "m2", "2026-01-01T00:00:03Z", "second reply", 10),
		testjsonl.ClaudeEntryJSON("user", "third prompt", "2026-01-01T00:00:04Z", "u3", "a2"),
		claudeUsageAssistantJSON("a3", "u3", "m3", "2026-01-01T00:00:05Z", "answer with finaleproof", 10),
	}
	projDir := filepath.Join(claudeDir, "proj")
	require.NoError(t, os.MkdirAll(projDir, 0o755))
	path := filepath.Join(projDir, "truncated-keep.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(lines...)), 0o644))

	engine.SyncAll(t.Context(), nil)

	assertArchiveIntact := func(d *archivedb.DB, label string) {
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

	reopened, err := archivedb.Wrap(db.Open(t.Context(), dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	restarted := sync.NewEngine(t.Context(), reopened, cfg)
	t.Cleanup(restarted.Close)
	restarted.SyncAll(t.Context(), nil)

	assertArchiveIntact(reopened, "after removal and restart")
}

func TestClaudeTruncatedRewriteRetriesWhenFileCompletes(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	t.Cleanup(env.Engine.Close)

	lines := []string{
		testjsonl.ClaudeEntryJSON("user", "first", "2026-01-01T00:00:00Z", "u1", ""),
		claudeUsageAssistantJSON("a1", "u1", "m1", "2026-01-01T00:00:01Z", "answer one", 10),
		testjsonl.ClaudeEntryJSON("user", "second", "2026-01-01T00:00:02Z", "u2", "a1"),
		claudeUsageAssistantJSON("a2", "u2", "m2", "2026-01-01T00:00:03Z", "answer two", 10),
	}
	path := env.WriteClaudeSession(t, "proj", "retry-complete.jsonl", testjsonl.JoinJSONL(lines...))
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "retry-complete", 4)

	// Incomplete rewrite is preserved.
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(lines[0], lines[1])+lines[2][:32]), 0o644))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))
	syncenv.AssertSessionMessageCount(t, env.DB, "retry-complete", 4)

	// Completing the rewrite with additional turns updates the archive.
	completed := append(append([]string(nil), lines...),
		testjsonl.ClaudeEntryJSON("user", "third", "2026-01-01T00:00:04Z", "u3", "a2"),
		claudeUsageAssistantJSON("a3", "u3", "m3", "2026-01-01T00:00:05Z", "answer three", 10),
	)
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(completed...)), 0o644))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))

	assertMessageContent(t, env.DB, "retry-complete",
		"first", "answer one", "second", "answer two", "third", "answer three",
	)
	sess, err := env.DB.GetSessionFull(t.Context(), "retry-complete")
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
			database, err := archivedb.Wrap(db.Open(t.Context(), dbPath))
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
				database, err = archivedb.Wrap(db.Open(t.Context(), dbPath))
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
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	t.Cleanup(env.Engine.Close)

	first := testjsonl.ClaudeEntryJSON("user", "question", "2026-01-01T00:00:00Z", "u1", "")
	part := claudeUsageAssistantJSON("a1", "u1", "m1", "2026-01-01T00:00:01Z", "partial", 10)
	last := claudeUsageAssistantJSON("a2", "a1", "m1", "2026-01-01T00:00:02Z", "partial", 20)
	nextUser := testjsonl.ClaudeEntryJSON("user", "later", "2026-01-01T00:00:03Z", "u2", "a2")
	nextReply := claudeUsageAssistantJSON("a3", "u2", "m2", "2026-01-01T00:00:04Z", "reply", 15)

	path := env.WriteClaudeSession(t, "proj", "newer-chunk.jsonl", testjsonl.JoinJSONL(first, part))
	env.Engine.SyncAll(t.Context(), nil)

	usage, err := env.DB.GetSessionUsage(t.Context(), "newer-chunk", false)
	require.NoError(t, err)
	require.Equal(t, 10, usage.TotalOutputTokens)

	// Atomic replacement (new inode) forces a full parse containing the newer
	// 20-token chunk of the same reply plus a half-written next line.
	tmp := path + ".tmp"
	require.NoError(t, os.WriteFile(tmp, []byte(testjsonl.JoinJSONL(first, part, last)+nextUser[:32]), 0o644))
	require.NoError(t, os.Rename(tmp, path))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))

	usage, err = env.DB.GetSessionUsage(t.Context(), "newer-chunk", false)
	require.NoError(t, err)
	assert.Equal(t, 20, usage.TotalOutputTokens)

	// Completing the torn next line must not drop "later".
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(first, part, last, nextUser, nextReply)), 0o644))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))
	assertMessageContent(t, env.DB, "newer-chunk", "question", "partial", "later", "reply")
	usage, err = env.DB.GetSessionUsage(t.Context(), "newer-chunk", false)
	require.NoError(t, err)
	assert.Equal(t, 35, usage.TotalOutputTokens)
}

func TestClaudeTruncatedRewriteAcceptsCompleteEditsAndBranchChanges(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	t.Cleanup(env.Engine.Close)

	orig := []string{
		testjsonl.ClaudeEntryJSON("user", "first", "2026-01-01T00:00:00Z", "u1", ""),
		claudeUsageAssistantJSON("a1", "u1", "m1", "2026-01-01T00:00:01Z", "answer one", 10),
		testjsonl.ClaudeEntryJSON("user", "second", "2026-01-01T00:00:02Z", "u2", "a1"),
		claudeUsageAssistantJSON("a2", "u2", "m2", "2026-01-01T00:00:03Z", "answer two", 10),
		testjsonl.ClaudeEntryJSON("user", "third", "2026-01-01T00:00:04Z", "u3", "a2"),
		claudeUsageAssistantJSON("a3", "u3", "m3", "2026-01-01T00:00:05Z", "answer three", 10),
	}
	path := env.WriteClaudeSession(t, "proj", "edit-branch.jsonl", testjsonl.JoinJSONL(orig...))
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "edit-branch", 6)

	// A complete shorter edit (trailing newline, not truncated) replaces the archive.
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(orig[0], orig[1])), 0o644))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))
	assertMessageContent(t, env.DB, "edit-branch", "first", "answer one")

	// Restore 6 messages, then write a valid branch change.
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(orig...)), 0o644))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))
	syncenv.AssertSessionMessageCount(t, env.DB, "edit-branch", 6)

	branchUser := testjsonl.ClaudeEntryJSON("user", "branch prompt", "2026-01-01T00:00:06Z", "u2-alt", "a1")
	branchReply := claudeUsageAssistantJSON("a2-alt", "u2-alt", "m2-alt", "2026-01-01T00:00:07Z", "branch answer", 12)
	// Even while a4 is half-written, the diverged branch prompt is not an
	// unchanged prefix of the old transcript, so it is accepted.
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(orig[0], orig[1], branchUser)+branchReply[:32]), 0o644))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))
	assertMessageContent(t, env.DB, "edit-branch", "first", "answer one", "branch prompt")

	// Finishing the branch reply completes cleanly without dropping it.
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(orig[0], orig[1], branchUser, branchReply)), 0o644))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))
	assertMessageContent(t, env.DB, "edit-branch", "first", "answer one", "branch prompt", "branch answer")
}

func TestClaudeStoredTruncatedSessionCompletesWithoutDroppingLine(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	t.Cleanup(env.Engine.Close)

	line1 := testjsonl.ClaudeUserJSON("first", "2026-01-01T00:00:00Z")
	line2 := testjsonl.ClaudeAssistantJSON("answer", "2026-01-01T00:00:01Z")
	line3 := testjsonl.ClaudeUserJSON("NEW three", "2026-01-01T00:00:02Z")
	line4 := testjsonl.ClaudeAssistantJSON("NEW four", "2026-01-01T00:00:03Z")

	// First sync sees a brand-new truncated file (no prior archive to preserve).
	path := env.WriteClaudeSession(t, "proj", "new-truncated.jsonl", testjsonl.JoinJSONL(line1, line2)+line3[:32])
	env.Engine.SyncAll(t.Context(), nil)
	assertMessageContent(t, env.DB, "new-truncated", "first", "answer")
	sess, err := env.DB.GetSessionFull(t.Context(), "new-truncated")
	require.NoError(t, err)
	assert.True(t, sess.IsTruncated)

	// Completing line3 and appending line4 must not skip line3 by starting
	// incremental append at the stale byte offset that included line3[:32].
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(line1, line2, line3, line4)), 0o644))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))
	assertMessageContent(t, env.DB, "new-truncated", "first", "answer", "NEW three", "NEW four")
	sess, err = env.DB.GetSessionFull(t.Context(), "new-truncated")
	require.NoError(t, err)
	assert.False(t, sess.IsTruncated)
}

func TestClaudeTruncatedRewriteDoesNotTombstoneDAGForks(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	t.Cleanup(env.Engine.Close)

	// Build a large-gap DAG fork (> forkThreshold turns on the first branch) so
	// Claude emits both the main session and a separate fork session.
	lines := []string{
		testjsonl.ClaudeEntryJSON("user", "root prompt", "2026-01-01T00:00:00Z", "u1", ""),
		claudeUsageAssistantJSON("a1", "u1", "m1", "2026-01-01T00:00:01Z", "root reply", 10),
		testjsonl.ClaudeEntryJSON("user", "main two", "2026-01-01T00:00:02Z", "u2", "a1"),
		claudeUsageAssistantJSON("a2", "u2", "m2", "2026-01-01T00:00:03Z", "main two reply", 10),
		testjsonl.ClaudeEntryJSON("user", "main three", "2026-01-01T00:00:04Z", "u3", "a2"),
		claudeUsageAssistantJSON("a3", "u3", "m3", "2026-01-01T00:00:05Z", "main three reply", 10),
		testjsonl.ClaudeEntryJSON("user", "main four", "2026-01-01T00:00:06Z", "u4", "a3"),
		claudeUsageAssistantJSON("a4", "u4", "m4", "2026-01-01T00:00:07Z", "main four reply", 10),
		testjsonl.ClaudeEntryJSON("user", "main five", "2026-01-01T00:00:08Z", "u5", "a4"),
		claudeUsageAssistantJSON("a5", "u5", "m5", "2026-01-01T00:00:09Z", "main five reply", 10),
		testjsonl.ClaudeEntryJSON("user", "fork prompt", "2026-01-01T00:01:00Z", "f1", "a1"),
		claudeUsageAssistantJSON("fa1", "f1", "mf1", "2026-01-01T00:01:01Z", "fork reply", 10),
	}
	path := env.WriteClaudeSession(t, "proj", "forked.jsonl", testjsonl.JoinJSONL(lines...))
	env.Engine.SyncAll(t.Context(), nil)

	forkID := "forked-f1"
	forkSess, err := env.DB.GetSessionFull(t.Context(), forkID)
	require.NoError(t, err)
	require.NotNil(t, forkSess, "expected DAG fork session")
	assert.Nil(t, forkSess.SourceMissingAt)

	// Demote the fork below CurrentDataVersion so stale-fork cleanup selects
	// it whenever a non-truncated parse omits it. SyncAll above already
	// baselined the active source ownership for both sessions.
	require.NoError(t, env.DB.SetSessionDataVersion(
		t.Context(), forkID, db.CurrentDataVersion()-1,
	))
	require.NotNil(t, forkSess.FilePath)
	staleIDs, err := env.DB.ListStaleForkSessionIDsByFilePath(
		t.Context(), *forkSess.FilePath, forkSess.Agent,
	)
	require.NoError(t, err)
	require.Equal(t, []string{forkID}, staleIDs)

	// Truncated rewrite cuts the file off before the fork branch.
	torn := testjsonl.JoinJSONL(lines[0], lines[1]) + lines[2][:32]
	require.NoError(t, os.WriteFile(path, []byte(torn), 0o644))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))

	// Both main and fork sessions remain intact and active (not tombstoned).
	syncenv.AssertSessionMessageCount(t, env.DB, "forked", 10)
	forkSess, err = env.DB.GetSessionFull(t.Context(), forkID)
	require.NoError(t, err)
	require.NotNil(t, forkSess)
	assert.Nil(t, forkSess.SourceMissingAt)
	assertMessageContent(t, env.DB, forkID, "fork prompt", "fork reply")

	// A complete rewrite omitting the stale fork tombstones it once its source
	// ownership baseline is re-established, confirming the fixture exercises
	// stale-fork cleanup when the parse is not truncated.
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(lines[0], lines[1])), 0o644))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))
	env.Engine.SyncAll(t.Context(), nil)
	forkSess, err = env.DB.GetSessionFull(t.Context(), forkID)
	require.NoError(t, err)
	require.NotNil(t, forkSess)
	assert.NotNil(t, forkSess.SourceMissingAt)
}

func TestClaudeTruncatedRewritePreservesTranscriptsArchiveWithToolCalls(t *testing.T) {
	t.Parallel()
	checkTruncatedClaudeToolHistory(t, config.ArchiveContentTranscripts, 0, 0)
}

func TestClaudeTruncatedRewritePreservesExpiredArchiveWithToolCalls(t *testing.T) {
	t.Parallel()
	checkTruncatedClaudeToolHistory(t, config.ArchiveContentFull, 30, 30)
}

func TestClaudeTruncatedRewriteAfterDisablingRetention(t *testing.T) {
	t.Parallel()
	checkTruncatedClaudeToolHistory(t, config.ArchiveContentFull, 30, 0)
}

func checkTruncatedClaudeToolHistory(t *testing.T, policy config.ArchiveContent, days, rewriteDays int) {
	t.Helper()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	env.DB.SetArchiveContent(policy)
	env.DB.ToolPayloadRetentionDays = days
	t.Cleanup(env.Engine.Close)

	lines := []string{
		testjsonl.ClaudeEntryJSON("user", "run command", "2026-01-01T00:00:00Z", "u1", ""),
		`{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"id":"m1","model":"claude-sonnet-4-20250514","content":[{"type":"tool_use","id":"read","name":"Read","input":{"file_path":"/example/file"}},{"type":"text","text":"Running check."},{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"echo secretarg"}}],"usage":{"input_tokens":100,"output_tokens":10}}}`,
		`{"type":"user","timestamp":"2026-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"tu1","content":"ok"}]}}`,
		testjsonl.ClaudeEntryJSON("user", "follow up", "2026-01-01T00:00:03Z", "u3", "u2"),
		claudeUsageAssistantJSON("a2", "u3", "m2", "2026-01-01T00:00:04Z", "later reply kept", 15),
	}
	path := env.WriteClaudeSession(t, "proj", "transcripts-tools.jsonl", testjsonl.JoinJSONL(lines...))
	env.Engine.SyncAll(t.Context(), nil)

	msgs, err := env.DB.GetAllMessages(t.Context(), "transcripts-tools")
	require.NoError(t, err)
	require.Len(t, msgs, 4)
	if days > 0 {
		assert.Contains(t, msgs[1].Content, "secretarg")
		assert.Contains(t, msgs[1].Content, "[Read: /example/file]")
	} else {
		assert.NotContains(t, msgs[1].Content, "secretarg")
	}
	assert.Equal(t, "later reply kept", msgs[3].Content)

	env.DB.ToolPayloadRetentionDays = rewriteDays
	// Truncated rewrite cuts off after the tool turn; redacted stored prefix
	// must still match the freshly parsed unredacted prefix.
	cut := 3
	if days > 0 {
		// The expired tool turn precedes the last complete message.
		cut = 4
	}
	torn := testjsonl.JoinJSONL(lines[:cut]...) + lines[cut][:24]
	require.NoError(t, os.WriteFile(path, []byte(torn), 0o644))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))

	msgs, err = env.DB.GetAllMessages(t.Context(), "transcripts-tools")
	require.NoError(t, err)
	require.Len(t, msgs, 4)
	assert.Equal(t, "later reply kept", msgs[3].Content)
}

func TestClaudeTruncatedRewriteCutInsideFinalToolResultPreservesOutputAndSearch(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	t.Cleanup(env.Engine.Close)

	lines := []string{
		testjsonl.ClaudeEntryJSON("user", "run build", "2026-01-01T00:00:00Z", "u1", ""),
		`{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"model":"claude-sonnet-4-20250514","content":[{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"make build"}}],"usage":{"input_tokens":100,"output_tokens":10}}}`,
		`{"type":"user","timestamp":"2026-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"tu1","content":"build output with uniqueresultmarker"}]}}`,
	}
	path := env.WriteClaudeSession(t, "proj", "final-tool-result.jsonl", testjsonl.JoinJSONL(lines...))
	env.Engine.SyncAll(t.Context(), nil)

	assertToolResultIntact := func(label string) {
		t.Helper()
		msgs, err := env.DB.GetAllMessages(t.Context(), "final-tool-result")
		require.NoError(t, err, label)
		require.Len(t, msgs, 2, label)
		require.Len(t, msgs[1].ToolCalls, 1, label)
		assert.Contains(t, msgs[1].ToolCalls[0].ResultContent, "uniqueresultmarker", label)

		page, err := env.DB.SearchContent(t.Context(), db.ContentSearchFilter{
			Pattern:        "uniqueresultmarker",
			Sources:        []string{"tool_result"},
			IncludeOneShot: true,
		})
		require.NoError(t, err, label)
		assert.Len(t, page.Matches, 1, label)
	}

	assertToolResultIntact("initial sync")

	// Rewrite cuts off inside the final tool_result line. Pairing keeps
	// message count at 2, while file_size shrinks below the archive.
	torn := testjsonl.JoinJSONL(lines[0], lines[1]) + lines[2][:40]
	require.NoError(t, os.WriteFile(path, []byte(torn), 0o644))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))

	assertToolResultIntact("after rewrite cut inside final tool_result")
}

func TestClaudeTruncatedRewriteCutInsideLaterWebSearchPreservesSearchCount(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	t.Cleanup(env.Engine.Close)

	lines := []string{
		testjsonl.ClaudeEntryJSON("user", "search docs", "2026-01-01T00:00:00Z", "u1", ""),
		`{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"id":"msg_ws","model":"claude-sonnet-4-20250514","content":[{"type":"tool_use","id":"toolu_s1","name":"WebSearch","input":{"query":"first"}}],"usage":{"input_tokens":10,"output_tokens":5,"server_tool_use":{"web_search_requests":0}}}}`,
		`{"type":"user","timestamp":"2026-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_s1","content":"hits one"}]},"toolUseResult":{"query":"first","searchCount":2}}`,
		`{"type":"assistant","timestamp":"2026-01-01T00:00:03Z","uuid":"a2","parentUuid":"u2","message":{"id":"msg_ws","model":"claude-sonnet-4-20250514","content":[{"type":"tool_use","id":"toolu_s2","name":"WebSearch","input":{"query":"second"}}],"usage":{"input_tokens":10,"output_tokens":5,"server_tool_use":{"web_search_requests":0}}}}`,
		`{"type":"user","timestamp":"2026-01-01T00:00:04Z","uuid":"u3","parentUuid":"a2","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_s2","content":"hits two"}]},"toolUseResult":{"query":"second","searchCount":3}}`,
		testjsonl.ClaudeEntryJSON("user", "summarize", "2026-01-01T00:00:05Z", "u4", "u3"),
		claudeUsageAssistantJSON("a3", "u4", "msg_done", "2026-01-01T00:00:06Z", "final search summary", 12),
	}
	path := env.WriteClaudeSession(t, "proj", "split-websearch.jsonl", testjsonl.JoinJSONL(lines...))
	env.Engine.SyncAll(t.Context(), nil)

	assertSearchArchiveIntact := func(label string) {
		t.Helper()
		msgs, err := env.DB.GetAllMessages(t.Context(), "split-websearch")
		require.NoError(t, err, label)
		require.Len(t, msgs, 5, label)
		assert.Equal(t, int64(5), usagefacts.ParseTokenUsage(string(msgs[1].TokenUsage)).WebSearchRequests, label)
		assert.Equal(t, int64(5), usagefacts.ParseTokenUsage(string(msgs[2].TokenUsage)).WebSearchRequests, label)
		assert.Equal(t, "final search summary", msgs[4].Content, label)
	}

	assertSearchArchiveIntact("initial sync")

	// Cut inside the second WebSearch tool_result line: the parser lowers
	// response-wide web_search_requests from 5 to 2 on a1 and a2.
	torn := testjsonl.JoinJSONL(lines[0], lines[1], lines[2], lines[3]) + lines[4][:40]
	require.NoError(t, os.WriteFile(path, []byte(torn), 0o644))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))

	assertSearchArchiveIntact("after rewrite cut inside second WebSearch result")
}

func TestClaudeTruncatedRewriteStartingWithUsagePreservesArchive(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	t.Cleanup(env.Engine.Close)

	lines := []string{
		testjsonl.ClaudeEntryJSON("user", "/usage", "2026-01-01T00:00:00Z", "u1", ""),
		testjsonl.ClaudeEntryJSON("user", "real prompt after usage", "2026-01-01T00:00:01Z", "u2", "u1"),
		claudeUsageAssistantJSON("a1", "u2", "m1", "2026-01-01T00:00:02Z", "real reply", 10),
	}
	path := env.WriteClaudeSession(t, "proj", "usage-prefix.jsonl", testjsonl.JoinJSONL(lines...))
	env.Engine.SyncAll(t.Context(), nil)
	assertMessageContent(t, env.DB, "usage-prefix", "/usage", "real prompt after usage", "real reply")

	// Rewrite stops inside the second prompt: must not exclude/delete the
	// archived session as a /usage-only probe.
	torn := testjsonl.JoinJSONL(lines[0]) + lines[1][:24]
	require.NoError(t, os.WriteFile(path, []byte(torn), 0o644))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))
	assertMessageContent(t, env.DB, "usage-prefix", "/usage", "real prompt after usage", "real reply")

	// A complete rewrite containing only /usage still excludes the session.
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(lines[0])), 0o644))
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path}))
	sess, err := env.DB.GetSessionFull(t.Context(), "usage-prefix")
	require.NoError(t, err)
	assert.Nil(t, sess)
}

func TestClaudeTruncatedReturnAfterExpiredOrphanCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	t.Cleanup(env.Engine.Close)
	env.DB.ToolPayloadRetentionDays = 30
	lines := []string{
		testjsonl.ClaudeEntryJSON("user", "start", "2026-01-01T00:00:00Z", "u1", ""),
		`{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"id":"m1","model":"claude-sonnet-4-20250514","content":[{"type":"text","text":"Before call."},{"type":"tool_use","id":"tool1","name":"Glob","input":{"path":"/example","pattern":"private-*.go"}},{"type":"text","text":"Following explanation."}],"usage":{"input_tokens":100,"output_tokens":10}}}`,
		`{"type":"user","timestamp":"2026-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"tool1","content":"private-output"}]}}`,
		testjsonl.ClaudeEntryJSON("user", "more", "2026-01-01T00:00:03Z", "u3", "u2"),
		claudeUsageAssistantJSON("a2", "u3", "m2", "2026-01-01T00:00:04Z", "tail reply", 10),
	}
	path := env.WriteClaudeSession(t, "project", "orphan.jsonl", testjsonl.JoinJSONL(lines...))
	env.WriteClaudeSession(t, "project", "other.jsonl", testjsonl.JoinJSONL(testjsonl.ClaudeUserJSON("different", "2026-01-01T00:00:00Z")))
	require.Equal(t, 2, env.Engine.SyncAll(ctx, nil).Synced)
	inspect := func(label string) {
		ms, err := env.DB.GetAllMessages(ctx, "orphan")
		require.NoError(t, err)
		require.Len(t, ms, 4, label)
		require.Len(t, ms[1].ToolCalls, 1)
		assert.Empty(t, ms[1].ToolCalls[0].InputJSON)
		assert.Empty(t, ms[1].ToolCalls[0].ResultContent)
		assert.Contains(t, ms[1].Content, "Following explanation.")
		assert.Contains(t, ms[1].Content, "private-*.go")
		assert.Equal(t, "tail reply", ms[3].Content)
	}
	inspect("initial")
	require.NoError(t, os.Rename(path, filepath.Join(t.TempDir(), "saved.jsonl")))
	stats := env.Engine.ResyncAll(ctx, nil)
	require.True(t, stats.ArchiveRebuilt, "%v", stats.Warnings)
	inspect("copy")
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(lines[:4]...)+lines[4][:24]), 0o600))
	require.NoError(t, env.Engine.SyncPathsContext(ctx, []string{path}))
	inspect("partial return")
}
