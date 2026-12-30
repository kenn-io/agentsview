package sync_test

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/testjsonl"
)

const checkpointTestUUID = "019eb791-cf7d-75c1-8439-9ed74c122c01"

func writeCheckpointCodexSession(
	t *testing.T, env *syncenv.Env, content string,
) string {
	t.Helper()
	return env.WriteCodexSession(
		t,
		filepath.Join("2024", "01", "01"),
		"rollout-2024-01-01T10-00-00-"+checkpointTestUUID+".jsonl",
		content,
	)
}

func checkpointCodexInitial() string {
	return testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			checkpointTestUUID, "/tmp/proj", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON(
			"user", "run command", "2024-01-01T10:00:01Z",
		),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_cp", nil, "2024-01-01T10:00:02Z",
		),
	)
}

func TestCodexCheckpointFullParsePersistsCheckpoint(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	initial := checkpointCodexInitial()
	writeCheckpointCodexSession(t, env, initial)

	env.Engine.SyncAll(t.Context(), nil)

	cp, ok, err := env.DB.GetParserCheckpoint(t.Context(), "codex:"+checkpointTestUUID)
	require.NoError(t, err)
	require.True(t, ok, "a full Codex parse must persist a checkpoint")
	blobs, ok, err := env.DB.GetParserCheckpointBlobs(t.Context(), "codex:"+checkpointTestUUID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, int64(len(initial)), cp.Offset)
	assert.NotEmpty(t, blobs.Cursor)
	assert.NotEmpty(t, blobs.HashState)
	assert.NotEmpty(t, cp.Hash)
	assert.NotEmpty(t, cp.TailAnchorDigest)
	assert.Equal(t, 2, cp.NextOrdinal)
	assert.Equal(t, db.ParserCheckpointVersion, cp.Version)
}

func TestCodexCheckpointIncrementalResumeAdvancesCheckpoint(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	ctx := t.Context()
	initial := checkpointCodexInitial()
	path := writeCheckpointCodexSession(t, env, initial)
	env.Engine.SyncAll(ctx, nil)
	before, ok, err := env.DB.GetParserCheckpoint(ctx, "codex:"+checkpointTestUUID)
	require.NoError(t, err)
	require.True(t, ok)
	beforeBlobs, ok, err := env.DB.GetParserCheckpointBlobs(ctx, "codex:"+checkpointTestUUID)
	require.NoError(t, err)
	require.True(t, ok)

	appended := testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallOutputJSON(
			"call_cp", "done", "2024-01-01T10:00:03Z",
		),
		testjsonl.CodexTokenCountJSON(
			"2024-01-01T10:00:04Z", 100_000, 250, 64_000,
		),
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	stats := env.Engine.SyncAll(ctx, nil)
	require.Equal(t, 1, stats.Synced)

	sess, err := env.DB.GetSessionFull(ctx, "codex:"+checkpointTestUUID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.True(t, sess.LastWriteIncremental,
		"a checkpoint-resumed append must stay incremental")

	msgs := syncenv.FetchMessages(t, env.DB, "codex:"+checkpointTestUUID)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "done", msgs[1].ToolCalls[0].ResultContent)
	require.Len(t, msgs[1].ToolCalls[0].ResultEvents, 1)
	assert.Equal(t, 100_000, msgs[1].ContextTokens)
	assert.Equal(t, 250, msgs[1].OutputTokens)
	assert.NotEmpty(t, msgs[1].TokenUsage,
		"the token_count following a late result must update the committed assistant")

	after, ok, err := env.DB.GetParserCheckpoint(ctx, "codex:"+checkpointTestUUID)
	require.NoError(t, err)
	require.True(t, ok)
	afterBlobs, ok, err := env.DB.GetParserCheckpointBlobs(ctx, "codex:"+checkpointTestUUID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, before.Offset+int64(len(appended)), after.Offset)
	assert.NotEqual(t, beforeBlobs.Cursor, afterBlobs.Cursor)
	assert.NotEqual(t, beforeBlobs.HashState, afterBlobs.HashState)
	assert.NotEqual(t, before.Hash, after.Hash,
		"the checkpointed hash must advance to the new full-file hash")
	require.NotNil(t, sess.FileHash)
	assert.Equal(t, after.Hash, *sess.FileHash,
		"stored hash must equal the checkpointed full-file hash")
}

func TestCodexCheckpointTruncationFallsBackToFullParse(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	ctx := t.Context()
	initial := checkpointCodexInitial()
	path := writeCheckpointCodexSession(t, env, initial)
	env.Engine.SyncAll(ctx, nil)
	_, ok, err := env.DB.GetParserCheckpoint(ctx, "codex:"+checkpointTestUUID)
	require.NoError(t, err)
	require.True(t, ok)

	// Truncate at a safe line boundary (drop the final function_call line,
	// keeping the newline-terminated user message) so the rebuilt checkpoint
	// is a legal resume offset.
	truncated := int64(strings.LastIndex(strings.TrimSuffix(initial, "\n"), "\n") + 1)
	require.NoError(t, os.Truncate(path, truncated))

	stats := env.Engine.SyncAll(ctx, nil)
	require.Equal(t, 1, stats.Synced,
		"a truncated transcript must be authoritatively reparsed")
	cp, ok, err := env.DB.GetParserCheckpoint(ctx, "codex:"+checkpointTestUUID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, truncated, cp.Offset,
		"the checkpoint must be rebuilt for the truncated file")
}

func TestCodexCheckpointAnchorMismatchFallsBackToFullParse(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	ctx := t.Context()
	initial := checkpointCodexInitial()
	path := writeCheckpointCodexSession(t, env, initial)
	env.Engine.SyncAll(ctx, nil)
	info, err := os.Stat(path)
	require.NoError(t, err)
	origMtime := info.ModTime()

	// Corrupt one byte inside the anchor region while keeping the JSON valid
	// (call_cp -> call_cX), then append a real message so the size grows and
	// EOF stays a safe boundary. Restoring the mtime isolates the anchor
	// check: stat and identity look safe, the anchor must not.
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	idx := bytes.Index(raw, []byte(`"call_cp"`))
	require.Positive(t, idx)
	raw[idx+7] = 'X'
	raw = append(raw, []byte(testjsonl.JoinJSONL(testjsonl.CodexMsgJSON(
		"user", "after corruption", "2024-01-01T10:00:04Z",
	)))...)
	require.NoError(t, os.WriteFile(path, raw, 0o644))
	require.NoError(t, os.Chtimes(path, time.Now(), origMtime))

	env.Engine.SyncPaths([]string{path})
	cp, ok, err := env.DB.GetParserCheckpoint(ctx, "codex:"+checkpointTestUUID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, int64(len(raw)), cp.Offset)
	msgs := syncenv.FetchMessages(t, env.DB, "codex:"+checkpointTestUUID)
	require.Len(t, msgs, 3)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "call_cX", msgs[1].ToolCalls[0].ToolUseID,
		"the corrupted call id must come from the authoritative full parse")
}

func TestCodexCheckpointInPlaceRewriteSameSizeSameMtimeIsRejected(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	ctx := t.Context()
	initial := checkpointCodexInitial()
	path := writeCheckpointCodexSession(t, env, initial)
	env.Engine.SyncAll(ctx, nil)
	info, err := os.Stat(path)
	require.NoError(t, err)
	origMtime := info.ModTime()

	// In-place rewrite with restored size and mtime: the stored
	// change-time no longer matches, so the checkpoint no-op path must
	// decline and the engine must re-parse the rewritten bytes instead of
	// trusting the stale checkpoint.
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	// Flip the final character of the user message's text so the JSON
	// stays valid and the re-parse must produce different content.
	textEnd := bytes.Index(raw, []byte("run command")) + len("run command")
	require.Greater(t, textEnd, len("run command"))
	raw[textEnd-1] ^= 0x01
	require.NoError(t, os.WriteFile(path, raw, 0o644))
	require.NoError(t, os.Chtimes(path, time.Now(), origMtime))

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "codex:"+checkpointTestUUID)
	require.Len(t, msgs, 2)
	assert.NotEqual(t, "run command", msgs[0].Content,
		"a same-stat rewrite must be re-parsed, not trusted")
	cp, ok, err := env.DB.GetParserCheckpoint(ctx, "codex:"+checkpointTestUUID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, int64(len(initial)), cp.Offset,
		"the rewritten bytes are the same length, so the checkpoint offset stays")
}

func TestReconcileAfterLostEventsReparsesOnlyChangedCodexSessions(t *testing.T) {
	env := syncenv.Setup(t)
	ctx := t.Context()
	// The padding puts the rewritten text beyond the checkpoint tail anchor.
	path := writeCheckpointCodexSession(t, env, checkpointCodexInitial()+
		testjsonl.JoinJSONL(testjsonl.CodexMsgJSON(
			"assistant", strings.Repeat("x", 200<<10), "2024-01-01T10:00:03Z",
		)))
	env.Engine.SyncAll(ctx, nil)
	info, err := os.Stat(path)
	require.NoError(t, err)

	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })

	require.NoError(t, env.Engine.ReconcileWatchRootsAfterLostEvents(ctx, nil, true))
	assert.NotContains(t, logs.String(), "full parse codex",
		"an unchanged session must not be re-parsed")

	require.NoError(t, os.Chtimes(path, time.Now(), info.ModTime().Add(time.Hour)))
	require.NoError(t, env.Engine.ReconcileWatchRootsAfterLostEvents(ctx, nil, true))
	assert.NotContains(t, logs.String(), "full parse codex",
		"a modified-time change alone must not re-parse")

	// A lost event can hide a rewrite that keeps the size and modified time.
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	raw = bytes.Replace(raw, []byte("run command"), []byte("run commanc"), 1)
	require.NoError(t, os.WriteFile(path, raw, 0o644))
	require.NoError(t, os.Chtimes(path, time.Now(), info.ModTime()))

	require.NoError(t, env.Engine.ReconcileWatchRootsAfterLostEvents(ctx, nil, true))
	msgs := syncenv.FetchMessages(t, env.DB, "codex:"+checkpointTestUUID)
	require.Len(t, msgs, 3)
	assert.Equal(t, "run commanc", msgs[0].Content)

	// A rewrite can also grow the file, which looks like an append.
	raw = bytes.Replace(raw, []byte("run commanc"), []byte("run commanx"), 1)
	raw = append(raw, testjsonl.JoinJSONL(testjsonl.CodexMsgJSON(
		"user", "one more", "2024-01-01T10:00:04Z",
	))...)
	require.NoError(t, os.WriteFile(path, raw, 0o644))
	require.NoError(t, os.Chtimes(path, time.Now(), info.ModTime()))

	require.NoError(t, env.Engine.ReconcileWatchRootsAfterLostEvents(ctx, nil, true))
	msgs = syncenv.FetchMessages(t, env.DB, "codex:"+checkpointTestUUID)
	require.Len(t, msgs, 4)
	assert.Equal(t, "run commanx", msgs[0].Content)
}

func TestCodexIncrementalRetentionMatchesCursorAvailability(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		cursor       string
		warmCursor   bool
		wantPressure bool
	}{
		{name: "missing checkpoint", cursor: "missing", wantPressure: true},
		{name: "empty cursor", cursor: "empty", wantPressure: true},
		{name: "saved cursor", cursor: "saved"},
		{name: "warm cursor with missing checkpoint", warmCursor: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := syncenv.SetupAgent(t, parser.AgentCodex)
			initial := strings.Replace(checkpointCodexInitial(), "run command", strings.Repeat("x", 300<<10), 1)
			path := writeCheckpointCodexSession(t, env, initial)
			require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
			sessionID := "codex:" + checkpointTestUUID
			engine := env.Engine
			if tt.warmCursor {
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
				require.NoError(t, err)
				_, err = f.WriteString(testjsonl.JoinJSONL(testjsonl.CodexMsgJSON(
					"user", "warm", "2024-01-01T10:00:04Z",
				)))
				require.NoError(t, err)
				require.NoError(t, f.Close())
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
				session, err := env.DB.GetSessionFull(t.Context(), sessionID)
				require.NoError(t, err)
				require.NotNil(t, session)
				require.True(t, session.LastWriteIncremental)
				require.NoError(t, env.DB.DeleteParserCheckpoint(t.Context(), sessionID))
			} else {
				engine.Close()
				cp, found, err := env.DB.GetParserCheckpoint(t.Context(), sessionID)
				require.NoError(t, err)
				require.True(t, found)
				blobs, found, err := env.DB.GetParserCheckpointBlobs(t.Context(), sessionID)
				require.NoError(t, err)
				require.True(t, found)
				require.NotEmpty(t, blobs.Cursor)
				switch tt.cursor {
				case "missing":
					require.NoError(t, env.DB.DeleteParserCheckpoint(t.Context(), sessionID))
				case "empty":
					blobs.Cursor = []byte{}
					require.NoError(t, env.DB.UpsertParserCheckpoint(t.Context(), *cp, blobs))
				}
				engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {env.CodexDir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
			}
			sync.SetParseRetentionCapacity(engine, 1<<20)
			syncAppendWhileRetentionIsHeld(
				t, engine, path,
				testjsonl.JoinJSONL(testjsonl.CodexMsgJSON(
					"user", "after", "2024-01-01T10:00:04Z",
				)),
				tt.wantPressure, false,
			)
			msgs := syncenv.FetchMessages(t, env.DB, sessionID)
			wantMessages := 3
			if tt.warmCursor {
				wantMessages = 4
			}
			require.Len(t, msgs, wantMessages)
			assert.Equal(t, "after", msgs[wantMessages-1].Content)
			session, err := env.DB.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			require.NotNil(t, session)
			require.True(t, session.LastWriteIncremental)
		})
	}
}
