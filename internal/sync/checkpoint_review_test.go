package sync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func clearGeneratedMessageIDs(messages []db.Message) {
	for i := range messages {
		messages[i].ID = 0
		for j := range messages[i].ToolCalls {
			messages[i].ToolCalls[j].MessageID = 0
		}
	}
}

func clearGeneratedUsageIDs(events []db.UsageEvent) {
	for i := range events {
		events[i].ID = 0
	}
}

func appendCodexTestLines(path, lines string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(lines)
	return errors.Join(err, f.Close())
}

func requireFreshImportParity(t *testing.T, database *archivedb.DB, cfg EngineConfig, id string, terms ...string) {
	t.Helper()
	freshDB := openTestDB(t)
	fresh := NewEngine(t.Context(), freshDB, cfg)
	t.Cleanup(fresh.Close)
	require.Equal(t, 1, fresh.SyncAll(t.Context(), nil).Synced)
	got, err := database.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	want, err := freshDB.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	clearGeneratedMessageIDs(got)
	clearGeneratedMessageIDs(want)
	require.Equal(t, want, got)
	gotUsage, err := database.GetUsageEvents(t.Context(), id)
	require.NoError(t, err)
	wantUsage, err := freshDB.GetUsageEvents(t.Context(), id)
	require.NoError(t, err)
	clearGeneratedUsageIDs(gotUsage)
	clearGeneratedUsageIDs(wantUsage)
	require.Equal(t, wantUsage, gotUsage)
	gotTotals, err := database.GetSessionUsage(t.Context(), id, true)
	require.NoError(t, err)
	wantTotals, err := freshDB.GetSessionUsage(t.Context(), id, true)
	require.NoError(t, err)
	require.Equal(t, wantTotals, gotTotals)
	if len(terms) == 0 {
		return
	}
	check := func(d *archivedb.DB) *db.Session {
		s, err := d.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, s)
		return s
	}
	wantSession, gotSession := check(freshDB), check(database)
	require.Equal(t, wantSession.MessageCount, gotSession.MessageCount)
	require.Equal(t, wantSession.UserMessageCount, gotSession.UserMessageCount)
	require.Equal(t, wantSession.StartedAt, gotSession.StartedAt)
	require.Equal(t, wantSession.EndedAt, gotSession.EndedAt)
	require.Equal(t, wantSession.PRLinks, gotSession.PRLinks)
	require.Equal(t, snapshotSessionSignals(wantSession), snapshotSessionSignals(gotSession))
	for _, term := range terms {
		hits := func(d *archivedb.DB) []int {
			rows, err := d.Reader().Query(t.Context(), `SELECT m.ordinal FROM messages_fts f
				JOIN messages m ON m.id = f.rowid WHERE messages_fts MATCH ? AND m.session_id = ?
				ORDER BY m.ordinal`, term, id)
			require.NoError(t, err)
			defer rows.Close()
			var found []int
			for rows.Next() {
				var ordinal int
				require.NoError(t, rows.Scan(&ordinal))
				found = append(found, ordinal)
			}
			require.NoError(t, rows.Err())
			return found
		}
		wantHits := hits(freshDB)
		require.NotEmpty(t, wantHits, term)
		require.Equal(t, wantHits, hits(database), term)
	}
}

type appendAtCodexCallContext struct {
	context.Context
	append         func() error
	functionSuffix string
	fired          atomic.Bool
}

func (c *appendAtCodexCallContext) Err() error {
	if !c.fired.Load() && codexFunctionOnStack(c.functionSuffix) &&
		c.fired.CompareAndSwap(false, true) {
		if err := c.append(); err != nil {
			return err
		}
	}
	return c.Context.Err()
}

func codexFunctionOnStack(functionSuffix string) bool {
	var pcs [64]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, functionSuffix) {
			return true
		}
		if !more {
			return false
		}
	}
}

func TestCodexSyncResumesAppendDuringFullRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		staged bool
	}{
		{name: "collecting"},
		{name: "staged", staged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const uuid = "019eb791-cf7d-75c1-8439-9ed74c122c97"
			root := t.TempDir()
			path := filepath.Join(
				root, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
			)
			initial := testjsonl.JoinJSONL(
				testjsonl.CodexSessionMetaJSON(
					uuid, "/workspace/project", "codex_cli_rs",
					"2024-01-01T10:00:00Z",
				),
				testjsonl.CodexMsgJSON("user", "hello", "2024-01-01T10:00:01Z"),
			)
			require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
			beforeParse := testjsonl.JoinJSONL(testjsonl.CodexMsgJSON(
				"user", "another request", "2024-01-01T10:00:02Z",
			))
			duringParse := testjsonl.JoinJSONL(
				testjsonl.CodexMsgJSON(
					"assistant", "later", "2024-01-01T10:00:03Z",
				),
				testjsonl.CodexTokenCountJSON(
					"2024-01-01T10:00:04Z", 100, 10, 80,
				),
			)
			cfg := EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentCodex: {root},
				},
				Machine: "local",
			}
			if tc.staged {
				cfg.StagedCodexParseMinBytes = 1
				cfg.CodexStagingDir = t.TempDir()
			}
			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			beforeSnapshot := &appendAtCodexCallContext{
				Context: t.Context(), functionSuffix: ".openCodexRollout",
				append: func() error {
					return appendCodexTestLines(path, beforeParse)
				},
			}
			duringSnapshot := &appendAtCodexCallContext{
				Context:        beforeSnapshot,
				functionSuffix: ".parseCodexSessionSnapshotStreaming",
				append: func() error {
					return appendCodexTestLines(path, duringParse)
				},
			}
			require.Equal(
				t, 1, engine.SyncAllForceParse(duringSnapshot, nil).Synced,
			)
			require.True(t, beforeSnapshot.fired.Load(),
				"append after fingerprint and before snapshot open")
			require.True(t, duringSnapshot.fired.Load(),
				"append after the bounded snapshot opens")

			id := "codex:" + uuid
			checkpoint, found, err := database.GetParserCheckpoint(
				t.Context(), id,
			)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(
				t, int64(len(initial)+len(beforeParse)), checkpoint.Offset,
			)

			commits := 0
			engine.writer.IncrementalCommittedHook = func(string) { commits++ }
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			require.Equal(t, 1, commits)

			parityCfg := cfg
			parityCfg.StagedCodexParseMinBytes = 0
			requireFreshImportParity(t, database, parityCfg, id)
		})
	}
}

// Regression tests for the review findings on checkpoint consistency:
//  1. a checkpoint persisted for a committed prefix must hash exactly that
//     prefix, even when the live file kept growing (append-during-checkpoint);
//  2. TraeX must load the checkpoint it persisted (no codex: prefix hardcode);
//  3. a stale checkpoint (crash after full replacement commit, before its
//     checkpoint upsert) must never seed a resume against a newer DB prefix;
//  4. a cold restart (new engine, fresh cursor cache) must resume from the
//     persisted checkpoint with full parity;
//  5. the checkpoint-bypassing audit must repair same-stat in-place rewrites.

func TestCodexCheckpointHashStateBoundedToCommittedOffset(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122c99"
	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(day, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl")
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "run command", "2024-01-01T10:00:01Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_race", nil, "2024-01-01T10:00:02Z",
		),
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	before, ok, err := database.GetParserCheckpoint(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(len(initial)), before.Offset)

	// Appending after the atomic content/checkpoint commit leaves the stored
	// checkpoint anchored to the original committed prefix. The next sync
	// resumes from that state and advances both content and checkpoint in one
	// transaction.
	tail := testjsonl.JoinJSONL(testjsonl.CodexFunctionCallOutputJSON(
		"call_race", "done", "2024-01-01T10:00:03Z",
	))
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(tail)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	afterAppend, ok, err := database.GetParserCheckpoint(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(len(initial)), afterAppend.Offset)

	beforeBlobs, ok, err := database.GetParserCheckpointBlobs(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.True(t, ok)
	info, err := os.Stat(path)
	require.NoError(t, err)
	_, resumedHash, err := sourcefile.CodexResumeHash(
		path, afterAppend.Offset, info.Size(), beforeBlobs.HashState,
	)
	require.NoError(t, err)
	actualHash, err := sourcefile.ComputeFileHash(path)
	require.NoError(t, err)
	require.Equal(t, actualHash, resumedHash,
		"resuming the persisted state must reproduce the real source hash")

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	stored, err := database.GetSessionFull(
		t.Context(), "codex:"+uuid,
	)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.NotNil(t, stored.FileHash)
	require.Equal(t, actualHash, *stored.FileHash,
		"a normal append resume must persist the real source hash")
}

func TestCodexCheckpointTraeXLoadsPersistedCheckpoint(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122d99"
	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(day, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl")
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "hello", "2024-01-01T10:00:01Z"),
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentTraeX: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	_, ok, err := database.GetParserCheckpoint(t.Context(), "traex:"+uuid)
	require.NoError(t, err)
	require.True(t, ok, "full TraeX parse persists a traex checkpoint")

	provider, ok := providers.New(parser.AgentTraeX, parser.ProviderConfig{
		Roots: []string{root}, Machine: "local",
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	result, err := engine.files.CodexCheckpointFingerprint(
		t.Context(), sources[0], parser.DiscoveredFile{
			Agent:          parser.AgentTraeX,
			Path:           path,
			ProviderSource: &sources[0],
		},
	)
	require.NoError(t, err)
	require.Equal(t, sourcefile.CodexCheckpointUnchanged, result.Decision,
		"a cold TraeX worker should reuse the checkpoint it persisted")
}

func TestCodexCheckpointStaleCannotResumeFromNewerDBOffset(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122e99"
	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(day, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl")
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "hello", "2024-01-01T10:00:01Z"),
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	oldCheckpoint, ok, err := database.GetParserCheckpoint(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.True(t, ok)
	oldBlobs, ok, err := database.GetParserCheckpointBlobs(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.True(t, ok)

	appendLine := func(line string) {
		t.Helper()
		f, openErr := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, openErr)
		_, writeErr := f.WriteString(testjsonl.JoinJSONL(line))
		require.NoError(t, writeErr)
		require.NoError(t, f.Close())
	}
	appendLine(testjsonl.CodexTurnContextJSON(
		"gpt-5.5", "2024-01-01T10:00:02Z",
	))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()
	engine = NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	// Recreate the state left by a crash after a full replacement commits its
	// newer file_size/next_ordinal but before its out-of-transaction checkpoint
	// upsert: the DB prefix is newer than the surviving checkpoint seed.
	require.NoError(t, database.UpsertParserCheckpoint(t.Context(), *oldCheckpoint, oldBlobs))
	appendLine(testjsonl.CodexMsgJSON(
		"assistant", "new reply", "2024-01-01T10:00:03Z",
	))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	messages, err := database.GetAllMessages(
		t.Context(), "codex:"+uuid,
	)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Equal(t, "gpt-5.5", messages[1].Model,
		"resume seed must describe the same prefix as the DB byte offset")
}

func TestCodexCommandFailures(t *testing.T) {
	t.Parallel()
	const uuid = "11111111-2222-4333-8444-555555555501"
	const id = "codex:" + uuid
	const file = "rollout-2026-12-28T10-00-00-" + uuid + ".jsonl"
	data, err := os.ReadFile("../parser/testdata/data-version-corpus/codex/2026/12/28/" + file)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, lines, 8)
	root := t.TempDir()
	path := filepath.Join(root, file)
	d := openTestDB(t)
	cfg := EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}}
	check := func(want int) *db.Session {
		t.Helper()
		e := NewEngine(t.Context(), d, cfg)
		defer e.Close()
		require.Equal(t, 1, e.SyncAll(t.Context(), nil).Synced)
		e.FlushSignals()
		s, err := d.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, s)
		require.Equal(t, want, s.ToolFailureSignalCount)
		return s
	}
	contextLine := `{"type":"turn_context","payload":{"model":"gpt-5.5"}}`
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(lines[0], contextLine, lines[1], lines[2], lines[3])), 0o600))
	check(1)
	// Replay the first exit and fail the same command under a new ID.
	require.NoError(t, appendCodexTestLines(path, testjsonl.JoinJSONL(lines[4:6]...)))
	require.True(t, check(2).LastWriteIncremental)
	// Resume the successful command and script output from the on-disk checkpoint.
	archive := d.Path()
	require.NoError(t, d.Close())
	d = dbtest.OpenTestDBAt(t, archive)
	require.NoError(t, appendCodexTestLines(path, testjsonl.JoinJSONL(lines[6:]...)))
	resumed := check(2)
	require.True(t, resumed.LastWriteIncremental)
	require.Zero(t, resumed.FinalFailureStreak)
	msgs, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, msgs, 4)
	require.Len(t, msgs[1].ToolCalls, 1)
	require.Len(t, msgs[1].ToolCalls[0].ResultEvents, 1)
	require.Equal(t, "completed", msgs[1].ToolCalls[0].ResultEvents[0].Status)
	for i, command := range []string{"first", "second"} {
		require.Len(t, msgs[i+2].ToolCalls, 1)
		call := msgs[i+2].ToolCalls[0]
		require.Equal(t, command, call.ToolUseID)
		require.Equal(t, new("errored"), call.ObservedOutcome)
		require.Equal(t, "gpt-5.5", msgs[i+2].Model)
		require.Equal(t, "[Bash]\n$ sh -c 'make check'", msgs[i+2].Content)
	}
	requireFreshImportParity(t, d, cfg, id)
	// A background command finishes after the successful command and script.
	// The three identical failures are not consecutive model calls.
	late := strings.Replace(lines[5], `"second"`, `"third"`, 1)
	require.NoError(t, appendCodexTestLines(path, testjsonl.JoinJSONL(late)))
	s := check(3)
	require.True(t, s.LastWriteIncremental)
	require.Zero(t, s.ToolRetryCount)
	require.Zero(t, s.ConsecutiveFailureMax)
	requireFreshImportParity(t, d, cfg, id, "check")
}

func TestCodexExitAfterStoredCommandOutput(t *testing.T) {
	t.Parallel()
	const uuid = "11111111-2222-4333-8444-555555555501"
	const id = "codex:" + uuid
	const ts = "2026-12-28T10:00:00Z"
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-12-28T10-00-00-"+uuid+".jsonl")
	dbtest.WriteTestFile(t, path, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(uuid, "/workspace/project", "codex_cli_rs", ts),
		testjsonl.CodexMsgJSON("user", "startcheck", ts),
		testjsonl.CodexFunctionCallJSON("exec_command", "make test", ts),
		testjsonl.CodexFunctionCallOutputJSON("call_test", "failed", ts),
	)))
	d := openTestDB(t)
	cfg := EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}}
	e := NewEngine(t.Context(), d, cfg)
	t.Cleanup(e.Close)
	require.Equal(t, 1, e.SyncAll(t.Context(), nil).Synced)
	const exit = `{"timestamp":"2026-12-28T10:00:03Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"call_test","command":["make","test"],"status":"completed","exit_code":1}}}`
	require.NoError(t, appendCodexTestLines(path, testjsonl.JoinJSONL(exit)))
	require.NoError(t, e.SyncPathsContext(t.Context(), []string{path}))
	e.FlushSignals()
	s, err := d.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, s)
	require.True(t, s.LastWriteIncremental)
	requireFreshImportParity(t, d, cfg, id, "startcheck")
}

func TestCodexCheckpointColdRestartResumeParity(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122f99"
	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(day, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl")
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "hello", "2024-01-01T10:00:01Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_restart", nil, "2024-01-01T10:00:02Z",
		),
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine: "local",
	})
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()

	// Cold restart: a fresh engine has an empty cursor cache and must resume
	// entirely from the persisted checkpoint.
	engine = NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	appended := testjsonl.JoinJSONL(testjsonl.CodexFunctionCallOutputJSON(
		"call_restart", "done", "2024-01-01T10:00:03Z",
	))
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	sess, err := database.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.True(t, sess.LastWriteIncremental,
		"a cold restart must resume incrementally from the checkpoint")
	msgs, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	require.Equal(t, "done", msgs[1].ToolCalls[0].ResultContent)
}

func TestCodexCheckpointAuditRepairsSameStatRewrite(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122a99"
	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(day, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl")
	original := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "alpha request", "2024-01-01T10:00:01Z"),
	)
	rewritten := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "bravo request", "2024-01-01T10:00:01Z"),
	)
	require.Len(t, rewritten, len(original))
	require.NoError(t, os.WriteFile(path, []byte(original), 0o644))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	before, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(rewritten), 0o644))
	require.NoError(t, os.Chtimes(path, before.ModTime(), before.ModTime()))

	engine.SetCheckpointAudit(true)
	stats, tombstoned, err := engine.ReconcileWatchRootsWithStats(
		t.Context(), []string{root}, false, nil,
	)
	require.NoError(t, err)
	require.Zero(t, tombstoned)
	require.Equal(t, 1, stats.Synced,
		"the audit must detect and repair the same-stat rewrite")
	engine.SetCheckpointAudit(false)

	msgs, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Equal(t, "bravo request", msgs[0].Content)
}

func TestCodexIncrementalDuplicateCallIDTargetsExactOccurrence(t *testing.T) {
	t.Parallel()
	const (
		uuid   = "019eb791-cf7d-75c1-8439-9ed74c122daa"
		callID = "reused-call"
	)
	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(
		day, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
	)
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexTurnContextJSON(
			"gpt-5.4", "2024-01-01T10:00:01Z",
		),
		testjsonl.CodexMsgJSON(
			"user", "run twice", "2024-01-01T10:00:02Z",
		),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", callID, nil, "2024-01-01T10:00:03Z",
		),
		testjsonl.CodexFunctionCallOutputJSON(
			callID, "first result", "2024-01-01T10:00:04Z",
		),
		testjsonl.CodexTokenCountJSON(
			"2024-01-01T10:00:05Z", 100, 10, 80,
		),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", callID, nil, "2024-01-01T10:00:06Z",
		),
	)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	tail := testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallOutputJSON(
			callID, "second result", "2024-01-01T10:00:07Z",
		),
		testjsonl.CodexTokenCountJSON(
			"2024-01-01T10:00:08Z", 200, 20, 160,
		),
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(tail)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	stats := engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)

	sess, err := database.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.True(t, sess.LastWriteIncremental)
	msgs, err := database.GetAllMessages(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	require.Len(t, msgs[1].ToolCalls, 1)
	require.Len(t, msgs[2].ToolCalls, 1)
	require.Equal(t, "first result", msgs[1].ToolCalls[0].ResultContent)
	require.Equal(t, "second result", msgs[2].ToolCalls[0].ResultContent)
	require.NotEmpty(t, msgs[2].TokenUsage)
}

func TestClaudeHookAfterMainDeleted(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"trash", "permanent"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root := t.TempDir()
			path := filepath.Join(root, "project", "helper.jsonl")
			// In a delegated transcript the main session and fork both
			// carry the subagent relationship.
			transcript := newClaudeDAGBuilder(true).String()
			if mode == "permanent" {
				transcript = `{"type":"derived-from","v":1,"sessions":[{"id":"launcher","via":"subprocess","started":"helper"}]}` + "\n" + transcript
			}
			dbtest.WriteTestFile(t, path, []byte(transcript))
			d := openTestDB(t)
			e := NewEngine(ctx, d, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
			t.Cleanup(e.Close)
			require.Equal(t, 2, e.SyncAll(ctx, nil).Synced)
			if mode == "permanent" {
				require.NoError(t, d.DeleteSession(ctx, "helper"))
			} else {
				require.NoError(t, d.SoftDeleteSession(ctx, "helper"))
			}
			before, err := d.GetSessionFull(ctx, "helper-i")
			require.NoError(t, err)
			require.NotNil(t, before)
			require.Nil(t, before.DeletedAt)
			if mode == "permanent" {
				require.Equal(t, string(parser.RelSubagent), before.RelationshipType)
			}
			require.NoError(t, appendCodexTestLines(path, testjsonl.JoinJSONL(
				`{"type":"attachment","timestamp":"2024-01-01T10:02:00Z","attachment":{"type":"hook_success","stdout":"main only"}}`,
				`{"type":"pr-link","timestamp":"2024-01-01T10:02:01Z","prRepository":"example/project","prNumber":1,"prUrl":"https://github.com/example/project/pull/1"}`,
			)))
			require.NoError(t, e.SyncPathsContext(ctx, []string{path}))
			after, err := d.GetSessionFull(ctx, "helper-i")
			require.NoError(t, err)
			require.NotNil(t, after)
			require.Equal(t, before.MessageCount, after.MessageCount)
			require.Equal(t, before.EndedAt, after.EndedAt)
		})
	}
}

func TestClaudeHookTimelineMatchesFreshImport(t *testing.T) {
	t.Parallel()
	const (
		start    = `{"type":"user","uuid":"u","timestamp":"2026-01-01T00:00:00Z","message":{"content":"begin"}}`
		call     = `{"type":"assistant","uuid":"a","parentUuid":"u","timestamp":"2026-01-01T00:00:01Z","message":{"id":"call","content":[{"type":"tool_use","id":"run","name":"Bash","input":{"command":"pwd"}}]}}`
		result   = `{"type":"user","uuid":"r","parentUuid":"a","timestamp":"2026-01-01T00:00:04Z","message":{"content":[{"type":"tool_result","tool_use_id":"run","content":"done"}]}}`
		reply    = `{"type":"assistant","uuid":"b","parentUuid":"r","timestamp":"2026-01-01T00:00:06Z","message":{"id":"reply","content":"ready","stop_reason":"end_turn"}}`
		prompt   = `{"type":"user","uuid":"p","parentUuid":"u","timestamp":"2026-01-01T00:00:02Z","message":{"content":"more"}}`
		progress = `{"type":"progress","timestamp":"2026-01-01T00:00:09Z"}`
		hook     = `{"type":"attachment","uuid":"h","parentUuid":"u","timestamp":"2026-01-01T00:00:03Z","attachment":{"type":"hook_success","stdout":"hookoutput"}}`
	)
	for _, tc := range []struct {
		name           string
		initial, added []string
	}{
		{"before omitted result", []string{start, call, result, reply}, []string{hook}},
		{"clock skew after result", []string{start, call, result, strings.Replace(prompt, `"parentUuid":"u"`, `"parentUuid":"r"`, 1), strings.Replace(reply, `"parentUuid":"r"`, `"parentUuid":"p"`, 1)}, []string{hook}},
		{"before first message", []string{strings.Replace(start, "00:00:00", "00:00:05", 1)}, []string{hook}},
		{"prompt before stored hook", []string{start, hook}, []string{prompt}},
		{"progress past append", []string{start, progress}, []string{prompt, hook}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root := t.TempDir()
			const id = "timeline"
			path := filepath.Join(root, "project", id+".jsonl")
			dbtest.WriteTestFile(t, path, []byte(testjsonl.JoinJSONL(tc.initial...)))
			d := openTestDB(t)
			cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"}
			e := NewEngine(ctx, d, cfg)
			t.Cleanup(e.Close)
			require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
			sync := func(lines ...string) {
				t.Helper()
				require.NoError(t, appendCodexTestLines(path, testjsonl.JoinJSONL(lines...)))
				require.NoError(t, e.SyncPathsContext(ctx, []string{path}))
				e.FlushSignals()
				requireFreshImportParity(t, d, cfg, id, "hookoutput")
			}
			sync(tc.added...)
			if tc.name == "before omitted result" {
				sync(`{"type":"user","uuid":"follow","parentUuid":"b","timestamp":"2026-01-01T00:00:07Z","message":{"content":"again"}}`)
			}
		})
	}
}

func TestClaudeLateHookBranchOwnership(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		parent string
		keep   bool
	}{
		{"discarded", false},
		{"bridge", false},
		{"retained", true},
		{"hidden", true},
		{"unresolved", true},
	} {
		t.Run(tc.parent, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root := t.TempDir()
			const id = "retry"
			path := filepath.Join(root, "project", id+".jsonl")
			dbtest.WriteTestFile(t, path, []byte(testjsonl.JoinJSONL(
				`{"type":"user","uuid":"u","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"question"}}`,
				`{"type":"assistant","uuid":"discarded","parentUuid":"u","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":"old reply"}}`,
				`{"type":"attachment","uuid":"bridge","parentUuid":"discarded","attachment":{"type":"task_reminder"}}`,
				`{"type":"assistant","uuid":"retained","parentUuid":"u","timestamp":"2026-01-01T00:00:02Z","message":{"role":"assistant","content":"keptreply","stop_reason":"end_turn"}}`,
				`{"type":"user","uuid":"hidden","parentUuid":"retained","isMeta":true,"message":{"role":"user","content":"hidden context"}}`,
				`{"type":"user","uuid":"tail","parentUuid":"hidden","timestamp":"2026-01-01T00:00:04Z","message":{"role":"user","content":"continue"}}`,
			)))
			d := openTestDB(t)
			cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"}
			e := NewEngine(ctx, d, cfg)
			t.Cleanup(e.Close)
			require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
			require.NoError(t, appendCodexTestLines(path, testjsonl.JoinJSONL(
				`{"type":"attachment","uuid":"hook","parentUuid":"`+tc.parent+`","timestamp":"2026-01-01T00:00:03Z","attachment":{"type":"hook_success","stdout":"delayedoutput"}}`,
			)))
			require.NoError(t, e.SyncPathsContext(ctx, []string{path}))
			e.FlushSignals()
			requireFreshImportParity(t, d, cfg, id, "keptreply")
			var hit bool
			require.NoError(t, d.Reader().QueryRow(ctx, `SELECT EXISTS (
				SELECT 1 FROM messages_fts WHERE messages_fts MATCH 'delayedoutput')`).Scan(&hit))
			require.Equal(t, tc.keep, hit)
			if tc.parent == "retained" {
				s, err := d.GetSessionFull(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, s)
				require.True(t, s.LastWriteIncremental)
			}
		})
	}
}

func TestClaudeLateHooksMatchFreshImport(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	const id = "late-hooks"
	path := filepath.Join(root, "project", id+".jsonl")
	dbtest.WriteTestFile(t, path, []byte(testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2026-01-01T00:00:00Z","uuid":"u","message":{"role":"user","content":"initial question"}}`,
		`{"type":"assistant","timestamp":"2026-01-01T00:00:02Z","uuid":"a","parentUuid":"u","message":{"id":"first","role":"assistant","model":"claude-sonnet-4-20250514","content":[{"type":"text","text":"beforetarget"},{"type":"tool_use","id":"tool","name":"Bash","input":{"command":"echo test"}}],"usage":{"input_tokens":100,"output_tokens":14},"stop_reason":"tool_use"}}`,
		`{"type":"assistant","timestamp":"2026-01-01T00:00:04Z","uuid":"b","parentUuid":"a","message":{"id":"second","role":"assistant","content":[{"type":"text","text":"aftertarget"}],"stop_reason":"end_turn"}}`,
	)))
	d := openTestDB(t)
	cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"}
	e := NewEngine(ctx, d, cfg)
	t.Cleanup(e.Close)
	require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
	rows, err := d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	_, err = d.PinMessage(ctx, id, rows[1].ID, nil)
	require.NoError(t, err)
	require.NoError(t, appendCodexTestLines(path, testjsonl.JoinJSONL(
		`{"type":"attachment","uuid":"hook-two","timestamp":"2026-01-01T00:00:02Z","attachment":{"type":"hook_success","toolUseID":"tool","stdout":"laterhook"}}`,
		`{"type":"attachment","uuid":"hook-one","timestamp":"2026-01-01T00:00:01Z","attachment":{"type":"hook_success","stdout":"earlierhook"}}`,
		`{"type":"user","uuid":"r","parentUuid":"b","timestamp":"2026-01-01T00:00:05Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool","content":"result","is_error":true}]}}`,
	)))
	require.NoError(t, e.SyncPathsContext(ctx, []string{path}))
	e.FlushSignals()
	s, err := d.GetSessionFull(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, s)
	require.True(t, s.LastWriteIncremental)
	require.Equal(t, new("clean"), s.TerminationStatus)
	requireFreshImportParity(t, d, cfg, id, "earlierhook", "laterhook", "beforetarget", "aftertarget")
	after, err := d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Equal(t, rows[0].ID, after[0].ID)
	pins, err := d.ListPinnedMessages(ctx, id, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	require.Equal(t, after[2].ID, pins[0].MessageID)

	// The tool result at second five advanced the cursor but has no row.
	// A hook between the visible tail and that result needs the source.
	require.NoError(t, appendCodexTestLines(path, testjsonl.JoinJSONL(
		`{"type":"attachment","uuid":"hook-three","timestamp":"2026-01-01T00:00:04.500Z","attachment":{"type":"hook_success","stdout":"betweenrows"}}`,
	)))
	require.NoError(t, e.SyncPathsContext(ctx, []string{path}))
	e.FlushSignals()
	requireFreshImportParity(t, d, cfg, id, "betweenrows")
}

func TestClaudeSyncAppendedBetweenFingerprintAndParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const id = "growing"
	path := filepath.Join(root, "project", id+".jsonl")
	dbtest.WriteTestFile(t, path, []byte(testjsonl.JoinJSONL(testjsonl.ClaudeUserJSON("first", "2026-01-01T00:00:00Z"))))
	d := openTestDB(t)
	cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"}
	e := NewEngine(t.Context(), d, cfg)
	t.Cleanup(e.Close)
	ctx := &appendAtCodexCallContext{Context: t.Context(), functionSuffix: ".ClaudeParseFile", append: func() error {
		return appendCodexTestLines(path, testjsonl.JoinJSONL(testjsonl.ClaudeAssistantJSON("middle", "2026-01-01T00:00:01Z")))
	}}
	require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
	require.True(t, ctx.fired.Load())
	require.NoError(t, appendCodexTestLines(path, testjsonl.JoinJSONL(testjsonl.ClaudeAssistantJSON("latest", "2026-01-01T00:00:02Z"))))
	require.NoError(t, e.SyncPathsContext(t.Context(), []string{path}))
	e.FlushSignals()
	s, err := d.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, s)
	require.True(t, s.LastWriteIncremental)
	requireFreshImportParity(t, d, cfg, id, "middle", "latest")
}
