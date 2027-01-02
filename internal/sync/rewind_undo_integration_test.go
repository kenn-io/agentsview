package sync_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/hermesfixture"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
)

func TestGptmeUndoReplacesMessagesOnOrdinarySync(t *testing.T) {
	t.Parallel()
	const sessionID = "gptme:2026-10-20-undo-chat"
	root := t.TempDir()
	path := filepath.Join(root, "2026-10-20-undo-chat", "conversation.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

	initial := `{"role":"user","content":"Keep this first question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"Keep this first answer","timestamp":"2026-10-20T10:00:01.000000"}
{"role":"user","content":"Retracted old question","timestamp":"2026-10-20T10:01:00.000000"}
{"role":"assistant","content":"Retracted old answer","timestamp":"2026-10-20T10:01:01.000000"}
`
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	assert.Equal(t, []string{
		"Keep this first question",
		"Keep this first answer",
		"Retracted old question",
		"Retracted old answer",
	}, messageContents(t, database, sessionID))

	// Simulate /undo followed by a new turn (same message count of 4).
	rewritten := `{"role":"user","content":"Keep this first question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"Keep this first answer","timestamp":"2026-10-20T10:00:01.000000"}
{"role":"user","content":"Replacement new question","timestamp":"2026-10-20T10:02:00.000000"}
{"role":"assistant","content":"Replacement new answer","timestamp":"2026-10-20T10:02:01.000000"}
`
	require.NoError(t, os.WriteFile(path, []byte(rewritten), 0o600))

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	assert.Equal(t, []string{
		"Keep this first question",
		"Keep this first answer",
		"Replacement new question",
		"Replacement new answer",
	}, messageContents(t, database, sessionID))

	foundNew, err := database.Search(t.Context(), db.SearchFilter{Query: "Replacement", Limit: 10})
	require.NoError(t, err)
	require.Len(t, foundNew.Results, 1)
	assert.Equal(t, sessionID, foundNew.Results[0].SessionID)
	foundOld, err := database.Search(t.Context(), db.SearchFilter{Query: "Retracted", Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, foundOld.Results)
}

func TestCodeWhaleUndoReplacesMessagesOnOrdinarySync(t *testing.T) {
	t.Parallel()
	const sessionID = "deepseek-tui:garden"
	dir := t.TempDir()
	writeCodeWhaleSession(t, dir,
		codeWhaleText("user", "Keep this first question"),
		codeWhaleText("assistant", "Keep this first answer"),
		codeWhaleText("user", "Retracted branch question"),
		codeWhaleText("assistant", "Retracted branch answer"),
	)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	assert.Equal(t, []string{
		"Keep this first question",
		"Keep this first answer",
		"Retracted branch question",
		"Retracted branch answer",
	}, messageContents(t, database, sessionID))

	// Undo/switch branch without compaction (4 messages replaced by 4 messages).
	writeCodeWhaleSession(t, dir,
		codeWhaleText("user", "Keep this first question"),
		codeWhaleText("assistant", "Keep this first answer"),
		codeWhaleText("user", "Replacement branch question"),
		codeWhaleText("assistant", "Replacement branch answer"),
	)

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	assert.Equal(t, []string{
		"Keep this first question",
		"Keep this first answer",
		"Replacement branch question",
		"Replacement branch answer",
	}, messageContents(t, database, sessionID))

	foundNew, err := database.Search(t.Context(), db.SearchFilter{Query: "Replacement", Limit: 10})
	require.NoError(t, err)
	require.Len(t, foundNew.Results, 1)
	assert.Equal(t, sessionID, foundNew.Results[0].SessionID)
	foundOld, err := database.Search(t.Context(), db.SearchFilter{Query: "Retracted", Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, foundOld.Results)
}

func TestOpenCodeUndoPreservesPinnedReplyAndNoteInTrash(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	oc := syncenv.CreateOpenCodeLikeDB(t, filepath.Join(root, "opencode.db"), "opencode")
	const (
		rawID     = "ses_undo_pin_1"
		sessionID = "opencode:" + rawID
	)
	oc.AddProject(t, "prj_1", "/repos/demo")
	oc.AddSession(t, rawID, "prj_1", 1735732800000, 1735732900000)
	insertTurn := func(msgID, role, text string, ts int64) {
		t.Helper()
		oc.MustExec(t, "insert message",
			`INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES (?, ?, ?, ?, ?)`,
			msgID, rawID, fmt.Sprintf(`{"role":%q}`, role), ts, ts)
		oc.MustExec(t, "insert part",
			`INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES (?, ?, ?, ?, ?, ?)`,
			"prt_"+msgID, rawID, msgID, fmt.Sprintf(`{"type":"text","text":%q}`, text), ts, ts)
	}
	insertTurn("msg_u1", "user", "First prompt", 1735732800000)
	insertTurn("msg_a1", "assistant", "First reply", 1735732810000)
	insertTurn("msg_u2", "user", "Turn to undo", 1735732820000)
	insertTurn("msg_a2", "assistant", "Pinned important answer", 1735732830000)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	before := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, before, 4)
	note := "architecture decision rationale"
	_, err := database.PinMessage(ctx, sessionID, before[3].ID, &note)
	require.NoError(t, err)

	// Undo turn 2 in OpenCode (deletes msg_u2/msg_a2 and writes new turn 2').
	oc.MustExec(t, "delete undone parts", `DELETE FROM part WHERE message_id IN ('msg_u2', 'msg_a2')`)
	oc.MustExec(t, "delete undone messages", `DELETE FROM message WHERE id IN ('msg_u2', 'msg_a2')`)
	insertTurn("msg_u2_new", "user", "New replacement prompt", 1735732850000)
	insertTurn("msg_a2_new", "assistant", "New replacement answer", 1735732860000)
	oc.MustExec(t, "bump session updated", `UPDATE session SET time_updated = 1735732990000 WHERE id = ?`, rawID)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	// Live session has the replacement turn.
	assert.Equal(t, []string{
		"First prompt",
		"First reply",
		"New replacement prompt",
		"New replacement answer",
	}, messageContents(t, database, sessionID))

	// Trashed copy preserves the previous transcript, pin, and note.
	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1, "undoing a pinned OpenCode reply must keep a copy in Trash")
	copyID := trashed[0].ID
	assert.Contains(t, copyID, sessionID+":replaced:")
	assert.Equal(t, []string{
		"First prompt",
		"First reply",
		"Turn to undo",
		"Pinned important answer",
	}, messageContents(t, database, copyID))

	pins, err := database.ListPinnedMessages(ctx, copyID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, 3, pins[0].Ordinal)
	require.NotNil(t, pins[0].Note)
	assert.Equal(t, note, *pins[0].Note)

	// Undoing an unpinned turn must not create a second Trash copy.
	oc.MustExec(t, "delete second undone parts", `DELETE FROM part WHERE message_id IN ('msg_u2_new', 'msg_a2_new')`)
	oc.MustExec(t, "delete second undone messages", `DELETE FROM message WHERE id IN ('msg_u2_new', 'msg_a2_new')`)
	insertTurn("msg_u2_third", "user", "Third prompt", 1735732910000)
	insertTurn("msg_a2_third", "assistant", "Third answer", 1735732920000)
	oc.MustExec(t, "bump session updated again", `UPDATE session SET time_updated = 1735733050000 WHERE id = ?`, rawID)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	trashedAfter, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	assert.Len(t, trashedAfter, 1, "undoing without pin loss must not create a Trash copy")
}

func TestVSCodeCopilotRewindRestoreDoesNotDoubleCountSharedUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	const uuid = "11111111-2222-3333-4444-555555555555"
	const sessionID = "vscode-copilot:" + uuid
	path := filepath.Join(root, "workspaceStorage", "ws1", "chatSessions", uuid+".json")

	t1 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	t2 := time.Date(2026, 10, 1, 10, 1, 0, 0, time.UTC).UnixMilli()
	t3 := time.Date(2026, 10, 1, 10, 2, 0, 0, time.UTC).UnixMilli()

	// Turn 1: 1000 prompt / 1000 output; Turn 2 (pinned): 2000 prompt / 2000 output.
	initial := fmt.Sprintf(`{"version":3,"sessionId":%q,"creationDate":%d,"requests":[`+
		`{"requestId":"req-1","timestamp":%d,"message":{"text":"first question"},"response":[{"value":"first answer"}],"result":{"metadata":{"promptTokens":1000,"outputTokens":1000,"resolvedModel":"claude-sonnet-4-6"}}},`+
		`{"requestId":"req-2","timestamp":%d,"message":{"text":"second question"},"response":[{"value":"pinned answer"}],"result":{"metadata":{"promptTokens":2000,"outputTokens":2000,"resolvedModel":"claude-sonnet-4-6"}}}`+
		`]}`, uuid, t1, t1, t2)
	dbtest.WriteTestFile(t, path, []byte(initial))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentVSCodeCopilot: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	before := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, before, 4)
	note := "keep pinned answer"
	_, err := database.PinMessage(ctx, sessionID, before[3].ID, &note)
	require.NoError(t, err)

	// Rewind turn 2 and ask a new turn (1000 prompt / 1000 output).
	rewound := fmt.Sprintf(`{"version":3,"sessionId":%q,"creationDate":%d,"requests":[`+
		`{"requestId":"req-1","timestamp":%d,"message":{"text":"first question"},"response":[{"value":"first answer"}],"result":{"metadata":{"promptTokens":1000,"outputTokens":1000,"resolvedModel":"claude-sonnet-4-6"}}},`+
		`{"requestId":"req-3","timestamp":%d,"message":{"text":"replacement question"},"response":[{"value":"replacement answer"}],"result":{"metadata":{"promptTokens":1000,"outputTokens":1000,"resolvedModel":"claude-sonnet-4-6"}}}`+
		`]}`, uuid, t1, t1, t3)
	dbtest.WriteTestFile(t, path, []byte(rewound))

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1)
	copyID := trashed[0].ID

	filter := usagedb.UsageFilter{From: "2026-10-01", To: "2026-10-01", Timezone: "UTC"}
	liveUsage, err := database.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, 2000, liveUsage.Totals.OutputTokens)

	// Restore the trashed copy to recover the pin; shared turn 1 must count once.
	restored, err := database.RestoreSession(ctx, copyID)
	require.NoError(t, err)
	require.Equal(t, int64(1), restored)

	afterRestore, err := database.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, 4000, afterRestore.Totals.OutputTokens,
		"shared turn 1 must count once: 1000 (shared) + 1000 (new) + 2000 (rewound) = 4000")
	assert.Equal(t, 4000, afterRestore.Totals.InputTokens)
}

func TestGptmeUndoDoesNotMigratePinToUnrelatedReply(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		archiveContent config.ArchiveContent
		sameCount      bool
		newReply       string
	}{
		{name: "full", archiveContent: config.ArchiveContentFull, newReply: "Done."},
		{name: "usage-only/longer", archiveContent: config.ArchiveContentUsage, newReply: "Completely different reply."},
		{name: "usage-only/same-count", archiveContent: config.ArchiveContentUsage, sameCount: true, newReply: "Done."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			const sessionID = "gptme:2026-10-20-pin-done"
			root := t.TempDir()
			path := filepath.Join(root, "2026-10-20-pin-done", "conversation.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

			initial := `{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000"}
{"role":"user","content":"Run initial check","timestamp":"2026-10-20T10:01:00.000000"}
{"role":"assistant","content":"Done.","timestamp":"2026-10-20T10:01:01.000000"}
`
			require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

			database := dbtest.OpenTestDB(t)
			database.SetArchiveContent(tc.archiveContent)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			before := syncenv.FetchMessages(t, database, sessionID)
			require.NotEmpty(t, before)
			pinnedMsg := before[len(before)-1]
			note := "important checkpoint"
			_, err := database.PinMessage(ctx, sessionID, pinnedMsg.ID, &note)
			require.NoError(t, err)

			// Undo the pinned reply and produce an unrelated later reply.
			rewritten := fmt.Sprintf(`{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000"}
{"role":"user","content":"Different task","timestamp":"2026-10-20T10:02:00.000000"}
{"role":"assistant","content":"Intermediate step","timestamp":"2026-10-20T10:02:01.000000"}
{"role":"user","content":"Final check","timestamp":"2026-10-20T10:03:00.000000"}
{"role":"assistant","content":%q,"timestamp":"2026-10-20T10:03:01.000000"}
`, tc.newReply)
			if tc.sameCount {
				rewritten = fmt.Sprintf(`{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000"}
{"role":"user","content":"Different task","timestamp":"2026-10-20T10:02:00.000000"}
{"role":"assistant","content":%q,"timestamp":"2026-10-20T10:02:01.000000"}
`, tc.newReply)
			}
			require.NoError(t, os.WriteFile(path, []byte(rewritten), 0o600))

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			livePins, err := database.ListPinnedMessages(ctx, sessionID, "")
			require.NoError(t, err)
			assert.Empty(t, livePins, "pin must not migrate to an unrelated later reply")

			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1, "undoing the pinned reply must keep a Trash copy")

			copyPins, err := database.ListPinnedMessages(ctx, trashed[0].ID, "")
			require.NoError(t, err)
			require.Len(t, copyPins, 1)
			assert.Equal(t, pinnedMsg.Ordinal, copyPins[0].Ordinal)
		})
	}
}

func TestGptmeEditPinnedReplyRestoreDoesNotDoubleCountUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const sessionID = "gptme:2026-10-20-edit-pin"
	root := t.TempDir()
	path := filepath.Join(root, "2026-10-20-edit-pin", "conversation.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

	initial := `{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":50,"output_tokens":100}}}
{"role":"user","content":"Second question","timestamp":"2026-10-20T10:01:00.000000"}
{"role":"assistant","content":"Original pinned reply","timestamp":"2026-10-20T10:01:01.000000","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":80,"output_tokens":200}}}
`
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	before := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, before, 4)
	note := "keep original wording"
	_, err := database.PinMessage(ctx, sessionID, before[3].ID, &note)
	require.NoError(t, err)

	// Edit only the pinned reply text while keeping its timestamp and usage metadata.
	edited := `{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":50,"output_tokens":100}}}
{"role":"user","content":"Second question","timestamp":"2026-10-20T10:01:00.000000"}
{"role":"assistant","content":"Edited pinned reply","timestamp":"2026-10-20T10:01:01.000000","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":80,"output_tokens":200}}}
`
	require.NoError(t, os.WriteFile(path, []byte(edited), 0o600))

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1, "editing a pinned reply must keep the prior version in Trash")

	restored, err := database.RestoreSession(ctx, trashed[0].ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), restored)

	filter := usagedb.UsageFilter{From: "2026-10-19", To: "2026-10-21", Timezone: "UTC"}
	afterRestore, err := database.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, 300, afterRestore.Totals.OutputTokens,
		"restoring the trashed copy after editing a pinned reply must keep total output at 300")
	assert.Equal(t, 130, afterRestore.Totals.InputTokens)
}

func TestCodeWhaleUndoDoesNotMigratePinToUnrelatedReply(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		archiveContent config.ArchiveContent
		resync         bool
		initial        []map[string]any
		replacement    []map[string]any
	}{
		{
			name:           "full/sync/same-ordinal",
			archiveContent: config.ArchiveContentFull,
			initial:        []map[string]any{codeWhaleText("user", "Run tests"), codeWhaleText("assistant", "Done.")},
			replacement:    []map[string]any{codeWhaleText("user", "Update the release notes"), codeWhaleText("assistant", "Done.")},
		},
		{
			name:           "full/sync/extended-prompt",
			archiveContent: config.ArchiveContentFull,
			initial:        []map[string]any{codeWhaleText("user", "Run tests"), codeWhaleText("assistant", "Done.")},
			replacement:    []map[string]any{codeWhaleText("user", "Run tests on a different project"), codeWhaleText("assistant", "Done.")},
		},
		{
			name:           "full/sync/shared-followup",
			archiveContent: config.ArchiveContentFull,
			initial: []map[string]any{
				codeWhaleText("user", "Prepare tests"), codeWhaleText("assistant", "Confirm tests?"),
				codeWhaleText("user", "continue"), codeWhaleText("assistant", "Done."),
			},
			replacement: []map[string]any{
				codeWhaleText("user", "Prepare docs"), codeWhaleText("assistant", "Publish docs now?"),
				codeWhaleText("user", "continue"), codeWhaleText("assistant", "Done."),
			},
		},
		{
			name:           "full/resync/shared-followup",
			archiveContent: config.ArchiveContentFull,
			resync:         true,
			initial: []map[string]any{
				codeWhaleText("user", "Prepare tests"), codeWhaleText("assistant", "Confirm tests?"),
				codeWhaleText("user", "continue"), codeWhaleText("assistant", "Done."),
			},
			replacement: []map[string]any{
				codeWhaleText("user", "Prepare docs"), codeWhaleText("assistant", "Publish docs now?"),
				codeWhaleText("user", "continue"), codeWhaleText("assistant", "Done."),
			},
		},
		{
			name:           "full/sync/inserted-earlier-turn",
			archiveContent: config.ArchiveContentFull,
			initial: []map[string]any{
				codeWhaleText("user", "Prepare tests"), codeWhaleText("assistant", "Confirm tests?"),
				codeWhaleText("user", "continue"), codeWhaleText("assistant", "Done."),
			},
			replacement: []map[string]any{
				codeWhaleText("user", "New first turn"), codeWhaleText("assistant", "Acknowledged."),
				codeWhaleText("user", "Prepare tests"), codeWhaleText("assistant", "Confirm tests?"),
				codeWhaleText("user", "continue"), codeWhaleText("assistant", "Done."),
			},
		},
		{
			name:           "full/sync/shifted-ordinal",
			archiveContent: config.ArchiveContentFull,
			initial: []map[string]any{
				codeWhaleText("user", "Initial setup"), codeWhaleText("assistant", "Ready."),
				codeWhaleText("user", "Run tests"), codeWhaleText("assistant", "Done."),
			},
			replacement: []map[string]any{codeWhaleText("user", "Update the release notes"), codeWhaleText("assistant", "Done.")},
		},
		{
			name:           "full/resync/same-ordinal",
			archiveContent: config.ArchiveContentFull,
			resync:         true,
			initial:        []map[string]any{codeWhaleText("user", "Run tests"), codeWhaleText("assistant", "Done.")},
			replacement:    []map[string]any{codeWhaleText("user", "Update the release notes"), codeWhaleText("assistant", "Done.")},
		},
		{
			name:           "full/resync/shifted-ordinal",
			archiveContent: config.ArchiveContentFull,
			resync:         true,
			initial: []map[string]any{
				codeWhaleText("user", "Initial setup"), codeWhaleText("assistant", "Ready."),
				codeWhaleText("user", "Run tests"), codeWhaleText("assistant", "Done."),
			},
			replacement: []map[string]any{codeWhaleText("user", "Update the release notes"), codeWhaleText("assistant", "Done.")},
		},
		{
			name:           "usage-only/sync/same-ordinal",
			archiveContent: config.ArchiveContentUsage,
			initial:        []map[string]any{codeWhaleText("user", "Run tests"), codeWhaleText("assistant", "Done.")},
			replacement:    []map[string]any{codeWhaleText("user", "Update the release notes"), codeWhaleText("assistant", "Updated the notes.")},
		},
		{
			name:           "usage-only/sync/extended-prompt",
			archiveContent: config.ArchiveContentUsage,
			initial:        []map[string]any{codeWhaleText("user", "Run tests"), codeWhaleText("assistant", "Done.")},
			replacement:    []map[string]any{codeWhaleText("user", "Run tests on a different project"), codeWhaleText("assistant", "Done.")},
		},
		{
			name:           "usage-only/sync/shared-followup",
			archiveContent: config.ArchiveContentUsage,
			initial: []map[string]any{
				codeWhaleText("user", "Prepare tests"), codeWhaleText("assistant", "Confirm tests?"),
				codeWhaleText("user", "continue"), codeWhaleText("assistant", "Done."),
			},
			replacement: []map[string]any{
				codeWhaleText("user", "Prepare docs"), codeWhaleText("assistant", "Publish docs now?"),
				codeWhaleText("user", "continue"), codeWhaleText("assistant", "Done."),
			},
		},
		{
			name:           "usage-only/resync/same-ordinal",
			archiveContent: config.ArchiveContentUsage,
			resync:         true,
			initial:        []map[string]any{codeWhaleText("user", "Run tests"), codeWhaleText("assistant", "Done.")},
			replacement:    []map[string]any{codeWhaleText("user", "Update the release notes"), codeWhaleText("assistant", "Updated the notes.")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			const sessionID = "deepseek-tui:garden"
			dir := t.TempDir()
			writeCodeWhaleSession(t, dir, tc.initial...)

			database := dbtest.OpenTestDB(t)
			database.SetArchiveContent(tc.archiveContent)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			before := syncenv.FetchMessages(t, database, sessionID)
			require.NotEmpty(t, before)
			pinnedMsg := before[len(before)-1]
			note := "The tests passed."
			_, err := database.PinMessage(ctx, sessionID, pinnedMsg.ID, &note)
			require.NoError(t, err)

			writeCodeWhaleSession(t, dir, tc.replacement...)

			if tc.resync {
				stats := engine.ResyncAll(ctx, nil)
				require.True(t, stats.ArchiveRebuilt)
				require.Equal(t, 1, stats.Synced)
			} else {
				require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			}

			livePins, err := database.ListPinnedMessages(ctx, sessionID, "")
			require.NoError(t, err)
			assert.Empty(t, livePins, "undated CodeWhale pin must not migrate onto an unrelated reply")

			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1, "replacing the pinned CodeWhale turn must keep a Trash copy")

			copyPins, err := database.ListPinnedMessages(ctx, trashed[0].ID, "")
			require.NoError(t, err)
			require.Len(t, copyPins, 1)
			assert.Equal(t, pinnedMsg.Ordinal, copyPins[0].Ordinal)
			if tc.archiveContent == config.ArchiveContentFull {
				require.NotNil(t, copyPins[0].Note)
				assert.Equal(t, note, *copyPins[0].Note)
			}
		})
	}
}

func TestCodeWhaleUsageOnlyPreservesLivePinAcrossUnchangedRebuildAndAppend(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const sessionID = "deepseek-tui:garden"
	dir := t.TempDir()
	writeCodeWhaleSession(t, dir,
		codeWhaleText("user", "Run tests"),
		codeWhaleText("assistant", "Done."),
	)

	database := dbtest.OpenTestDB(t)
	database.SetArchiveContent(config.ArchiveContentUsage)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	before := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, before, 1)
	assert.True(t, strings.HasPrefix(before[0].SourceUUID, db.UsageTurnIdentityPrefix))
	_, err := database.PinMessage(ctx, sessionID, before[0].ID, nil)
	require.NoError(t, err)

	// Unchanged ResyncAll must install cleanly, keep the live pin, and create no Trash copy.
	firstRebuild := engine.ResyncAll(ctx, nil)
	require.True(t, firstRebuild.ArchiveRebuilt)
	require.Equal(t, 1, firstRebuild.Synced)
	require.Zero(t, firstRebuild.Failed)
	require.Empty(t, firstRebuild.RebuildRefused)
	livePins, err := database.ListPinnedMessages(ctx, sessionID, "")
	require.NoError(t, err)
	require.Len(t, livePins, 1)
	assert.Equal(t, before[0].Ordinal, livePins[0].Ordinal)
	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	assert.Empty(t, trashed)

	// Appending a second turn on ordinary sync must keep the live pin and create no Trash copy.
	writeCodeWhaleSession(t, dir,
		codeWhaleText("user", "Run tests"),
		codeWhaleText("assistant", "Done."),
		codeWhaleText("user", "Ship release"),
		codeWhaleText("assistant", "Shipped."),
	)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	livePins, err = database.ListPinnedMessages(ctx, sessionID, "")
	require.NoError(t, err)
	require.Len(t, livePins, 1)
	assert.Equal(t, before[0].Ordinal, livePins[0].Ordinal)
	trashed, err = database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	assert.Empty(t, trashed)

	// Simulate a pre-PR legacy usage-only archive row (empty source_uuid) and verify
	// unchanged ResyncAll preserves the live pin and upgrades its identity.
	_, err = database.Writer().Exec(ctx, `UPDATE messages SET source_uuid = '' WHERE session_id = ?`, sessionID)
	require.NoError(t, err)
	legacyRebuild := engine.ResyncAll(ctx, nil)
	require.True(t, legacyRebuild.ArchiveRebuilt)
	require.Equal(t, 1, legacyRebuild.Synced)
	livePins, err = database.ListPinnedMessages(ctx, sessionID, "")
	require.NoError(t, err)
	require.Len(t, livePins, 1)
	assert.Equal(t, before[0].Ordinal, livePins[0].Ordinal)
	trashed, err = database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	assert.Empty(t, trashed)
	afterLegacy := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, afterLegacy, 2)
	assert.True(t, strings.HasPrefix(afterLegacy[0].SourceUUID, db.UsageTurnIdentityPrefix))
}

func TestCodeWhaleUndatedPinDoesNotMigrateToDatedUnrelatedReply(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const sessionID = "deepseek-tui:garden"
	dir := t.TempDir()
	writeCodeWhaleSession(t, dir,
		codeWhaleText("user", "Run tests"),
		codeWhaleText("assistant", "Done."),
	)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	before := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, before, 2)
	note := "tests passed"
	_, err := database.PinMessage(ctx, sessionID, before[1].ID, &note)
	require.NoError(t, err)

	// Replace the undated conversation with an unrelated dated conversation
	// whose reply happens to share the text "Done.".
	datedUser := codeWhaleText("user", "Write release notes")
	datedUser["timestamp"] = "2026-10-21T10:00:00Z"
	datedReply := codeWhaleText("assistant", "Done.")
	datedReply["timestamp"] = "2026-10-21T10:00:05Z"
	writeCodeWhaleSession(t, dir, datedUser, datedReply)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	livePins, err := database.ListPinnedMessages(ctx, sessionID, "")
	require.NoError(t, err)
	assert.Empty(t, livePins, "gaining a timestamp on an unrelated replacement must not inherit an undated pin")

	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1, "original pinned conversation must be preserved in Trash")
	copyPins, err := database.ListPinnedMessages(ctx, trashed[0].ID, "")
	require.NoError(t, err)
	require.Len(t, copyPins, 1)
	require.NotNil(t, copyPins[0].Note)
	assert.Equal(t, note, *copyPins[0].Note)
}

func TestCodeWhalePolicySwitchFullToUsageOnlyPreservesLivePinOnUnchangedRebuild(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const sessionID = "deepseek-tui:garden"
	dir := t.TempDir()
	writeCodeWhaleSession(t, dir,
		codeWhaleText("user", "Run tests"),
		codeWhaleText("assistant", "Done."),
	)

	archivePath := filepath.Join(t.TempDir(), "archive.db")
	fullDB, err := archivedb.Wrap(db.Open(ctx, archivePath))
	require.NoError(t, err)
	fullEngine := sync.NewEngine(ctx, fullDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
		Machine:   "local",
	})
	require.Equal(t, 1, fullEngine.SyncAll(ctx, nil).Synced)
	before := syncenv.FetchMessages(t, fullDB, sessionID)
	require.Len(t, before, 2)
	_, err = fullDB.PinMessage(ctx, sessionID, before[1].ID, nil)
	require.NoError(t, err)
	fullEngine.Close()
	require.NoError(t, fullDB.Close())

	// Reopen the archive under usage-only storage and rebuild the unchanged source.
	usageDB, err := archivedb.Wrap(db.Open(ctx, archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = usageDB.Close() })
	usageDB.SetArchiveContent(config.ArchiveContentUsage)
	usageEngine := sync.NewEngine(ctx, usageDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
		Machine:   "local",
	})
	t.Cleanup(usageEngine.Close)

	res := usageEngine.ResyncAll(ctx, nil)
	require.True(t, res.ArchiveRebuilt)
	require.Equal(t, 1, res.Synced)
	require.Empty(t, res.RebuildRefused)
	livePins, err := usageDB.ListPinnedMessages(ctx, sessionID, "")
	require.NoError(t, err)
	require.Len(t, livePins, 1, "unchanged policy switch from full to usage-only must keep the live pin")
	assert.Equal(t, before[1].Ordinal, livePins[0].Ordinal)
	trashed, err := usageDB.ListTrashedSessions(ctx)
	require.NoError(t, err)
	assert.Empty(t, trashed, "unchanged policy switch must not create an unnecessary Trash copy")
}

func TestOpenCodeRewindRestoreDoesNotInflateAnalyticsTokens(t *testing.T) {
	t.Parallel()
	const model = "gpt-5.4"
	for _, tc := range []struct {
		name           string
		archiveContent config.ArchiveContent
		preV100        bool
		reasoning      int
		resync         bool
	}{
		{name: "full", archiveContent: config.ArchiveContentFull},
		{name: "usage-only", archiveContent: config.ArchiveContentUsage},
		{name: "pre-v100/full/sync", archiveContent: config.ArchiveContentFull, preV100: true},
		{name: "pre-v100/usage-only/sync", archiveContent: config.ArchiveContentUsage, preV100: true},
		{name: "pre-v100/full/resync", archiveContent: config.ArchiveContentFull, preV100: true, resync: true},
		{name: "pre-v100-reasoning/full/sync", archiveContent: config.ArchiveContentFull, preV100: true, reasoning: 20},
		{name: "pre-v100-reasoning/full/resync", archiveContent: config.ArchiveContentFull, preV100: true, reasoning: 20, resync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root := t.TempDir()
			oc := syncenv.CreateOpenCodeLikeDB(t, filepath.Join(root, "opencode.db"), "opencode")
			const (
				rawID     = "ses_analytics_1"
				sessionID = "opencode:" + rawID
			)
			t0 := time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC).UnixMilli()
			oc.AddProject(t, "prj_1", "/repos/demo")
			oc.AddSession(t, rawID, "prj_1", t0, t0+60000)
			insertUser := func(msgID, text string, ts int64) {
				t.Helper()
				oc.MustExec(t, "insert user message",
					`INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES (?, ?, '{"role":"user"}', ?, ?)`,
					msgID, rawID, ts, ts)
				oc.MustExec(t, "insert user part",
					`INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES (?, ?, ?, ?, ?, ?)`,
					"prt_"+msgID, rawID, msgID, fmt.Sprintf(`{"type":"text","text":%q}`, text), ts, ts)
			}
			insertAssistant := func(msgID, text string, outTokens, reasoning int, ts int64) {
				t.Helper()
				data := fmt.Sprintf(`{"role":"assistant","modelID":%q,"providerID":"openai","tokens":{"input":50,"output":%d,"reasoning":%d,"cache":{"read":0,"write":0}}}`, model, outTokens, reasoning)
				oc.MustExec(t, "insert assistant message",
					`INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES (?, ?, ?, ?, ?)`,
					msgID, rawID, data, ts, ts)
				oc.MustExec(t, "insert assistant part",
					`INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES (?, ?, ?, ?, ?, ?)`,
					"prt_"+msgID, rawID, msgID, fmt.Sprintf(`{"type":"text","text":%q}`, text), ts, ts)
			}
			insertUser("msg_u1", "First prompt", t0)
			insertAssistant("msg_a1", "First reply", 100, tc.reasoning, t0+10000)
			insertUser("msg_u2", "Second prompt", t0+20000)
			insertAssistant("msg_a2", "Pinned reply", 200, tc.reasoning, t0+30000)

			database := dbtest.OpenTestDB(t)
			database.SetArchiveContent(tc.archiveContent)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			before := syncenv.FetchMessages(t, database, sessionID)
			require.NotEmpty(t, before)
			note := "keep me"
			_, err := database.PinMessage(ctx, sessionID, before[len(before)-1].ID, &note)
			require.NoError(t, err)
			if tc.preV100 {
				// Pre-v100 OpenCode rows lacked source_uuid and either stored
				// explicit-zero JSON fields differently or omitted reasoning_tokens.
				if tc.reasoning > 0 {
					_, err = database.Writer().Exec(ctx, fmt.Sprintf(`
						UPDATE messages
						SET source_uuid = '',
							token_usage = REPLACE(token_usage, ',"reasoning_tokens":%d', '')
						WHERE session_id = ?`, tc.reasoning), sessionID)
				} else {
					_, err = database.Writer().Exec(ctx, `
						UPDATE messages
						SET source_uuid = '',
							token_usage = CASE
								WHEN length(token_usage) > 0 THEN REPLACE(token_usage, '}', ',"reasoning_tokens":0}')
								ELSE token_usage
							END
						WHERE session_id = ?`, sessionID)
				}
				require.NoError(t, err)
				_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 99 WHERE id = ?`, sessionID)
				require.NoError(t, err)
			}

			// Replace turn 2 (200 output tokens) with a 400-token reply.
			oc.MustExec(t, "delete undone parts", `DELETE FROM part WHERE message_id IN ('msg_u2', 'msg_a2')`)
			oc.MustExec(t, "delete undone messages", `DELETE FROM message WHERE id IN ('msg_u2', 'msg_a2')`)
			insertUser("msg_u3", "Replacement prompt", t0+40000)
			insertAssistant("msg_a3", "Replacement reply", 400, tc.reasoning, t0+50000)
			oc.MustExec(t, "bump session updated", `UPDATE session SET time_updated = ? WHERE id = ?`, t0+90000, rawID)

			if tc.resync {
				stats := engine.ResyncAll(ctx, nil)
				require.True(t, stats.ArchiveRebuilt)
				require.Equal(t, 1, stats.Synced)
			} else {
				require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			}
			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1)

			restored, err := database.RestoreSession(ctx, trashed[0].ID)
			require.NoError(t, err)
			require.Equal(t, int64(1), restored)

			usageFilter := usagedb.UsageFilter{From: "2026-10-20", To: "2026-10-20", Timezone: "UTC"}
			daily, err := database.GetDailyUsage(ctx, usageFilter)
			require.NoError(t, err)
			assert.Equal(t, 700, daily.Totals.OutputTokens)

			unfiltered, err := database.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
				From: "2026-10-20", To: "2026-10-20", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 700, unfiltered.TotalOutputTokens)

			filtered, err := database.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
				From: "2026-10-20", To: "2026-10-20", Timezone: "UTC", Model: model,
			})
			require.NoError(t, err)
			assert.Equal(t, 700, filtered.TotalOutputTokens)
		})
	}
}

func TestGptmeProviderPricedRewindAndEditRestoreDoesNotInflateAnalyticsTokens(t *testing.T) {
	t.Parallel()
	const model = "openrouter/deepseek/deepseek-v4.1-flash@cloudflare"
	for _, tc := range []struct {
		name           string
		archiveContent config.ArchiveContent
		editOnly       bool
		fromV140       bool
		wantOutput     int
	}{
		{name: "full/rewind", archiveContent: config.ArchiveContentFull, wantOutput: 700},
		{name: "usage-only/rewind", archiveContent: config.ArchiveContentUsage, wantOutput: 700},
		{name: "full/edit", archiveContent: config.ArchiveContentFull, editOnly: true, wantOutput: 300},
		{name: "full/v140-edit", archiveContent: config.ArchiveContentFull, editOnly: true, fromV140: true, wantOutput: 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			const sessionID = "gptme:2026-10-20-provider-analytics"
			root := t.TempDir()
			path := filepath.Join(root, "2026-10-20-provider-analytics", "conversation.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

			initial := fmt.Sprintf(`{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":%q,"cost":0.001,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
{"role":"user","content":"Second question","timestamp":"2026-10-20T10:01:00.000000"}
{"role":"assistant","content":"Pinned answer","timestamp":"2026-10-20T10:01:01.000000","metadata":{"model":%q,"cost":0.002,"cost_source":"provider","usage":{"input_tokens":80,"output_tokens":200}}}
`, model, model)
			require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

			database := dbtest.OpenTestDB(t)
			database.SetArchiveContent(tc.archiveContent)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			before := syncenv.FetchMessages(t, database, sessionID)
			require.NotEmpty(t, before)
			storedModel := before[len(before)-1].Model
			require.NotEmpty(t, storedModel)
			note := "keep provider reply"
			_, err := database.PinMessage(ctx, sessionID, before[len(before)-1].ID, &note)
			require.NoError(t, err)
			if tc.fromV140 {
				// Simulate a v140 archive that billed gptme replies via
				// messages.token_usage instead of provider-priced usage_events
				// and parsed naive wall-clock timestamps as UTC without
				// modern timestamp-evidence metadata.
				_, err = database.Writer().Exec(ctx, `DELETE FROM usage_events WHERE session_id = ?`, sessionID)
				require.NoError(t, err)
				_, err = database.Writer().Exec(ctx, `DELETE FROM archive_metadata WHERE key = ?`, db.GptmeTimestampEvidenceMetadataPrefix+sessionID)
				require.NoError(t, err)
				_, err = database.Writer().Exec(ctx, `
					UPDATE messages
					SET timestamp = CASE ordinal
							WHEN 0 THEN '2026-10-20T10:00:00Z'
							WHEN 1 THEN '2026-10-20T10:00:01Z'
							WHEN 2 THEN '2026-10-20T10:01:00Z'
							WHEN 3 THEN '2026-10-20T10:01:01Z'
							ELSE timestamp
						END,
						token_usage = CASE ordinal
							WHEN 1 THEN '{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":50,"output_tokens":100}'
							WHEN 3 THEN '{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":80,"output_tokens":200}'
							ELSE token_usage
						END
					WHERE session_id = ?`, sessionID)
				require.NoError(t, err)
				_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 140 WHERE id = ?`, sessionID)
				require.NoError(t, err)
			}

			var updated string
			if tc.editOnly {
				updated = fmt.Sprintf(`{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":%q,"cost":0.001,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
{"role":"user","content":"Second question","timestamp":"2026-10-20T10:01:00.000000"}
{"role":"assistant","content":"Edited pinned answer","timestamp":"2026-10-20T10:01:01.000000","metadata":{"model":%q,"cost":0.002,"cost_source":"provider","usage":{"input_tokens":80,"output_tokens":200}}}
`, model, model)
			} else {
				updated = fmt.Sprintf(`{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":%q,"cost":0.001,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
{"role":"user","content":"Replacement question","timestamp":"2026-10-20T10:02:00.000000"}
{"role":"assistant","content":"Replacement answer","timestamp":"2026-10-20T10:02:01.000000","metadata":{"model":%q,"cost":0.004,"cost_source":"provider","usage":{"input_tokens":90,"output_tokens":400}}}
`, model, model)
			}
			require.NoError(t, os.WriteFile(path, []byte(updated), 0o600))

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1)

			restored, err := database.RestoreSession(ctx, trashed[0].ID)
			require.NoError(t, err)
			require.Equal(t, int64(1), restored)

			usageFilter := usagedb.UsageFilter{From: "2026-10-19", To: "2026-10-21", Timezone: "UTC"}
			daily, err := database.GetDailyUsage(ctx, usageFilter)
			require.NoError(t, err)
			assert.Equal(t, tc.wantOutput, daily.Totals.OutputTokens)

			unfiltered, err := database.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
				From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantOutput, unfiltered.TotalOutputTokens)

			filtered, err := database.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
				From: "2026-10-19", To: "2026-10-21", Timezone: "UTC", Model: storedModel,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantOutput, filtered.TotalOutputTokens)
		})
	}
}

func TestGptmeIncompleteLinePreservesArchivedMessages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const (
		sessionID = "gptme:2026-10-20-partial-record"
		model     = "openrouter/deepseek/deepseek-v4.1-flash"
	)
	root := t.TempDir()
	path := filepath.Join(root, "2026-10-20-partial-record", "conversation.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

	initial := fmt.Sprintf(`{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":%q,"cost":0.001,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
{"role":"user","content":"Second question","timestamp":"2026-10-20T10:01:00.000000"}
{"role":"assistant","content":"Second answer","timestamp":"2026-10-20T10:01:01.000000","metadata":{"model":%q,"cost":0.002,"cost_source":"provider","usage":{"input_tokens":80,"output_tokens":200}}}
`, model, model)
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	assert.Equal(t, []string{"First question", "First answer", "Second question", "Second answer"},
		messageContents(t, database, sessionID))
	usageFilter := usagedb.UsageFilter{From: "2026-10-19", To: "2026-10-21", Timezone: "UTC"}
	daily, err := database.GetDailyUsage(ctx, usageFilter)
	require.NoError(t, err)
	assert.Equal(t, 300, daily.Totals.OutputTokens)

	// A damaged/incomplete tail record during an active rewrite must preserve
	// both archived messages and provider-priced usage on ordinary sync AND on
	// a full ResyncAll rebuild.
	damaged := fmt.Sprintf(`{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":%q,"cost":0.001,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
{"role":"user","content":"truncated mid-write`, model)
	require.NoError(t, os.WriteFile(path, []byte(damaged), 0o600))
	engine.SyncAll(ctx, nil)
	assert.Equal(t, []string{"First question", "First answer", "Second question", "Second answer"},
		messageContents(t, database, sessionID),
		"incomplete final record must preserve archived messages on ordinary sync")
	daily, err = database.GetDailyUsage(ctx, usageFilter)
	require.NoError(t, err)
	assert.Equal(t, 300, daily.Totals.OutputTokens,
		"incomplete final record must preserve provider-priced usage on ordinary sync")

	resyncStats := engine.ResyncAll(ctx, nil)
	require.True(t, resyncStats.ArchiveRebuilt)
	require.Empty(t, resyncStats.RebuildRefused)
	assert.Equal(t, []string{"First question", "First answer", "Second question", "Second answer"},
		messageContents(t, database, sessionID),
		"incomplete final record must preserve archived messages across ResyncAll")
	daily, err = database.GetDailyUsage(ctx, usageFilter)
	require.NoError(t, err)
	assert.Equal(t, 300, daily.Totals.OutputTokens,
		"incomplete final record must preserve provider-priced usage across ResyncAll")

	// A trailing non-object JSON value (such as `null`) must also be treated as
	// a damaged rewrite rather than shrinking the archived transcript or usage.
	nullTail := fmt.Sprintf(`{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":%q,"cost":0.001,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
null
`, model)
	require.NoError(t, os.WriteFile(path, []byte(nullTail), 0o600))
	engine.SyncAll(ctx, nil)
	assert.Equal(t, []string{"First question", "First answer", "Second question", "Second answer"},
		messageContents(t, database, sessionID),
		"trailing null record must preserve archived messages on ordinary sync")
	daily, err = database.GetDailyUsage(ctx, usageFilter)
	require.NoError(t, err)
	assert.Equal(t, 300, daily.Totals.OutputTokens,
		"trailing null record must preserve provider-priced usage on ordinary sync")

	// Once the shorter valid rewrite finishes cleanly, ordinary sync replaces it.
	validShorter := fmt.Sprintf(`{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":%q,"cost":0.001,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`, model)
	require.NoError(t, os.WriteFile(path, []byte(validShorter), 0o600))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	assert.Equal(t, []string{"First question", "First answer"},
		messageContents(t, database, sessionID),
		"clean shorter rewrite must replace the archived transcript")
	daily, err = database.GetDailyUsage(ctx, usageFilter)
	require.NoError(t, err)
	assert.Equal(t, 100, daily.Totals.OutputTokens)
}

func TestGptmeUsageOnlyPinnedUserPromptTrashSurvivesRepeatedRebuilds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const sessionID = "gptme:2026-10-20-usage-only-user-pin"
	root := t.TempDir()
	path := filepath.Join(root, "2026-10-20-usage-only-user-pin", "conversation.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

	transcript := `{"role":"user","content":"Important prompt","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":"gpt-5.4","usage":{"input_tokens":50,"output_tokens":100}}}
`
	require.NoError(t, os.WriteFile(path, []byte(transcript), 0o600))

	dbPath := filepath.Join(t.TempDir(), "archive.db")
	fullDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
	require.NoError(t, err)
	fullEngine := sync.NewEngine(ctx, fullDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	})
	require.Equal(t, 1, fullEngine.SyncAll(ctx, nil).Synced)
	before := syncenv.FetchMessages(t, fullDB, sessionID)
	require.Len(t, before, 2)
	note := "pinned prompt"
	_, err = fullDB.PinMessage(ctx, sessionID, before[0].ID, &note)
	require.NoError(t, err)
	fullEngine.Close()
	require.NoError(t, fullDB.Close())

	usageDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = usageDB.Close() })
	usageDB.SetArchiveContent(config.ArchiveContentUsage)
	usageEngine := sync.NewEngine(ctx, usageDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	})
	t.Cleanup(usageEngine.Close)

	// First rebuild under usage-only drops the gptme user prompt from the live
	// session and preserves its pin on a content-free placeholder in Trash.
	res1 := usageEngine.ResyncAll(ctx, nil)
	require.True(t, res1.ArchiveRebuilt)
	require.Empty(t, res1.RebuildRefused)
	trashed1, err := usageDB.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed1, 1)
	pins1, err := usageDB.ListPinnedMessages(ctx, trashed1[0].ID, "")
	require.NoError(t, err)
	require.Len(t, pins1, 1)
	assert.Equal(t, 0, pins1[0].Ordinal)
	assert.Nil(t, pins1[0].Note)

	// Second rebuild must keep the trashed placeholder row and its pin intact.
	res2 := usageEngine.ResyncAll(ctx, nil)
	require.True(t, res2.ArchiveRebuilt)
	require.Empty(t, res2.RebuildRefused)
	trashed2, err := usageDB.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed2, 1)
	pins2, err := usageDB.ListPinnedMessages(ctx, trashed2[0].ID, "")
	require.NoError(t, err)
	require.Len(t, pins2, 1, "second usage-only rebuild must keep the trashed pinned placeholder")
	assert.Equal(t, 0, pins2[0].Ordinal)
	msgs2 := syncenv.FetchMessages(t, usageDB, trashed2[0].ID)
	require.NotEmpty(t, msgs2)
	assert.Empty(t, msgs2[0].Content)
}

func TestCodeWhalePolicySwitchUsageOnlyToFullPreservesLivePin(t *testing.T) {
	t.Parallel()
	for _, resync := range []bool{false, true} {
		name := "sync"
		if resync {
			name = "resync"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			dir := t.TempDir()
			const sessionID = "deepseek-tui:garden"
			writeCodeWhaleSession(t, dir,
				codeWhaleText("user", "Run tests"),
				codeWhaleText("assistant", "Done."),
			)

			dbPath := filepath.Join(t.TempDir(), "archive.db")
			usageDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			usageDB.SetArchiveContent(config.ArchiveContentUsage)
			usageEngine := sync.NewEngine(ctx, usageDB, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
				Machine:   "local",
			})
			require.Equal(t, 1, usageEngine.SyncAll(ctx, nil).Synced)
			before := syncenv.FetchMessages(t, usageDB, sessionID)
			require.Len(t, before, 1)
			require.True(t, strings.HasPrefix(before[0].SourceUUID, db.UsageTurnIdentityPrefix))
			_, err = usageDB.PinMessage(ctx, sessionID, before[0].ID, nil)
			require.NoError(t, err)
			usageEngine.Close()
			require.NoError(t, usageDB.Close())

			// Append a second turn on disk before reopening in full-text mode so
			// both sync and resync exercise derived usage-turn matching when the
			// source file has changed (rather than unchanged-source ordinal match).
			writeCodeWhaleSession(t, dir,
				codeWhaleText("user", "Run tests"),
				codeWhaleText("assistant", "Done."),
				codeWhaleText("user", "Ship release"),
				codeWhaleText("assistant", "Shipped."),
			)

			fullDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			t.Cleanup(func() { _ = fullDB.Close() })
			fullDB.SetArchiveContent(config.ArchiveContentFull)
			fullEngine := sync.NewEngine(ctx, fullDB, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
				Machine:   "local",
			})
			t.Cleanup(fullEngine.Close)

			if resync {
				res := fullEngine.ResyncAll(ctx, nil)
				require.True(t, res.ArchiveRebuilt)
				require.Empty(t, res.RebuildRefused)
			} else {
				require.Equal(t, 1, fullEngine.SyncAll(ctx, nil).Synced)
			}

			assert.Equal(t, []string{"Run tests", "Done.", "Ship release", "Shipped."},
				messageContents(t, fullDB, sessionID))
			livePins, err := fullDB.ListPinnedMessages(ctx, sessionID, "")
			require.NoError(t, err)
			require.Len(t, livePins, 1, "switching from usage-only to full must keep the live pin")
			assert.Equal(t, 1, livePins[0].Ordinal)
			trashed, err := fullDB.ListTrashedSessions(ctx)
			require.NoError(t, err)
			assert.Empty(t, trashed, "switching from usage-only to full must not create a spurious Trash copy")
		})
	}
}

func TestCodeWhaleCompactedPolicySwitchDoesNotMigratePreCompactionPin(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	const sessionID = "deepseek-tui:garden"

	// Initial pre-compaction conversation (ordinals 0..3).
	first := codeWhaleText("user", "Early question 1")
	writeCodeWhaleSession(t, dir,
		first,
		codeWhaleText("assistant", "Early reply 1"),
		codeWhaleText("user", "Early question 2"),
		codeWhaleText("assistant", "Pinned pre-compaction reply"),
	)

	dbPath := filepath.Join(t.TempDir(), "archive.db")
	fullDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
	require.NoError(t, err)
	fullEngine := sync.NewEngine(ctx, fullDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
		Machine:   "local",
	})
	require.Equal(t, 1, fullEngine.SyncAll(ctx, nil).Synced)
	initialMsgs := syncenv.FetchMessages(t, fullDB, sessionID)
	require.Len(t, initialMsgs, 4)
	note := "pre-compaction pin"
	_, err = fullDB.PinMessage(ctx, sessionID, initialMsgs[3].ID, &note)
	require.NoError(t, err)

	// CodeWhale compacts the transcript on disk, keeping the opening prompt
	// ahead of the checkpoint summary + new post-compaction turns. Full archive
	// retains pre-compaction messages (ordinals 0..3) ahead of the checkpoint
	// and post-compaction turns; on disk alone, ordinal 3 is the unrelated
	// post-compaction reply.
	writeCodeWhaleSession(t, dir,
		first,
		codeWhaleCheckpoint("Codewhale handoff note. Earlier discussion summarized."),
		codeWhaleText("user", "New question"),
		codeWhaleText("assistant", "Unrelated post-compaction reply"),
	)
	require.Equal(t, 1, fullEngine.SyncAll(ctx, nil).Synced)
	compactedMsgs := syncenv.FetchMessages(t, fullDB, sessionID)
	require.Greater(t, len(compactedMsgs), 4)
	fullPins, err := fullDB.ListPinnedMessages(ctx, sessionID, "")
	require.NoError(t, err)
	require.Len(t, fullPins, 1, "full-text compaction must retain the pre-compaction pin on ordinal 3")
	assert.Equal(t, 3, fullPins[0].Ordinal)
	fullTrashed, err := fullDB.ListTrashedSessions(ctx)
	require.NoError(t, err)
	assert.Empty(t, fullTrashed, "full-text compaction must not create a Trash copy before the policy switch")
	fullEngine.Close()
	require.NoError(t, fullDB.Close())

	// Switch to usage-only storage and rebuild unchanged. Because usage-only
	// does not retain full pre-compaction history, ordinal 3 now holds an
	// unrelated post-compaction reply. The pin must NOT attach to it and must
	// instead be preserved in Trash.
	usageDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = usageDB.Close() })
	usageDB.SetArchiveContent(config.ArchiveContentUsage)
	usageEngine := sync.NewEngine(ctx, usageDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
		Machine:   "local",
	})
	t.Cleanup(usageEngine.Close)

	res := usageEngine.ResyncAll(ctx, nil)
	require.True(t, res.ArchiveRebuilt)
	require.Empty(t, res.RebuildRefused)
	livePins, err := usageDB.ListPinnedMessages(ctx, sessionID, "")
	require.NoError(t, err)
	assert.Empty(t, livePins, "pre-compaction pin must not migrate to unrelated post-compaction ordinal 3")
	trashed, err := usageDB.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1, "lost pre-compaction pin must be preserved in Trash")
	trashPins, err := usageDB.ListPinnedMessages(ctx, trashed[0].ID, "")
	require.NoError(t, err)
	require.Len(t, trashPins, 1)
	assert.Equal(t, 3, trashPins[0].Ordinal)
}

func TestGptmeV261UpgradeDoesNotMovePinAcrossIdenticalReplies(t *testing.T) {
	origLocal := time.Local                       //nolint:forbidigo // gptme records local wall time.
	time.Local = time.FixedZone("UTC-4", -4*3600) //nolint:forbidigo // gptme records local wall time.
	t.Cleanup(func() { time.Local = origLocal })  //nolint:forbidigo // gptme records local wall time.

	for _, resync := range []bool{false, true} {
		name := "sync"
		if resync {
			name = "resync"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			const sessionID = "gptme:2026-10-20-v261-pin-order"
			root := t.TempDir()
			path := filepath.Join(root, "2026-10-20-v261-pin-order", "conversation.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

			// Two identical replies 4 hours apart: in UTC-4, v261 stored 10:00Z
			// and 14:00Z; v262 shifts them to 14:00Z and 18:00Z. Pinning the
			// second reply (ordinal 3, old 14:00Z) must NOT move the pin onto
			// the first reply (ordinal 1, new 14:00Z).
			transcript := `{"role":"user","content":"Check status","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"All green.","timestamp":"2026-10-20T10:00:01.000000"}
{"role":"user","content":"Check status again","timestamp":"2026-10-20T14:00:00.000000"}
{"role":"assistant","content":"All green.","timestamp":"2026-10-20T14:00:01.000000"}
`
			require.NoError(t, os.WriteFile(path, []byte(transcript), 0o600))

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			// Rewind stored timestamps and data_version back to v261 (naive UTC).
			_, err := database.Writer().Exec(ctx, `
				UPDATE messages
				SET timestamp = CASE ordinal
					WHEN 0 THEN '2026-10-20T10:00:00Z'
					WHEN 1 THEN '2026-10-20T10:00:01Z'
					WHEN 2 THEN '2026-10-20T14:00:00Z'
					WHEN 3 THEN '2026-10-20T14:00:01Z'
				END
				WHERE session_id = ?`, sessionID)
			require.NoError(t, err)
			_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
			require.NoError(t, err)

			before := syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, before, 4)
			note := "second reply"
			_, err = database.PinMessage(ctx, sessionID, before[3].ID, &note)
			require.NoError(t, err)

			if resync {
				res := engine.ResyncAll(ctx, nil)
				require.True(t, res.ArchiveRebuilt)
				require.Empty(t, res.RebuildRefused)
			} else {
				require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			}

			pins, err := database.ListPinnedMessages(ctx, sessionID, "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, 3, pins[0].Ordinal, "pin must stay on the second reply (ordinal 3), not move to ordinal 1")
			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			assert.Empty(t, trashed)
		})
	}
}

func TestGptmePreV262NonUTCProviderPricedRewindAndV140EditRestore(t *testing.T) {
	origLocal := time.Local                       //nolint:forbidigo // gptme records local wall time.
	time.Local = time.FixedZone("UTC-4", -4*3600) //nolint:forbidigo // gptme records local wall time.
	t.Cleanup(func() { time.Local = origLocal })  //nolint:forbidigo // gptme records local wall time.

	const model = "openrouter/deepseek/deepseek-v4.1-flash@cloudflare"
	for _, tc := range []struct {
		name     string
		fromV140 bool
		editOnly bool
	}{
		{name: "v261/provider-priced-rewind", fromV140: false, editOnly: false},
		{name: "v140/provider-priced-edit", fromV140: true, editOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			const sessionID = "gptme:2026-10-20-non-utc-upgrade"
			root := t.TempDir()
			path := filepath.Join(root, "2026-10-20-non-utc-upgrade", "conversation.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

			initial := fmt.Sprintf(`{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":%q,"cost":0.001,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
{"role":"user","content":"Second question","timestamp":"2026-10-20T10:01:00.000000"}
{"role":"assistant","content":"Pinned answer","timestamp":"2026-10-20T10:01:01.000000","metadata":{"model":%q,"cost":0.002,"cost_source":"provider","usage":{"input_tokens":80,"output_tokens":200}}}
`, model, model)
			require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			before := syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, before, 4)
			storedModel := before[3].Model
			note := "keep"
			_, err := database.PinMessage(ctx, sessionID, before[3].ID, &note)
			require.NoError(t, err)

			// Rewind stored timestamps to naive UTC (pre-v262 behavior in UTC-4).
			_, err = database.Writer().Exec(ctx, `
				UPDATE messages
				SET timestamp = CASE ordinal
					WHEN 0 THEN '2026-10-20T10:00:00Z'
					WHEN 1 THEN '2026-10-20T10:00:01Z'
					WHEN 2 THEN '2026-10-20T10:01:00Z'
					WHEN 3 THEN '2026-10-20T10:01:01Z'
				END
				WHERE session_id = ?`, sessionID)
			require.NoError(t, err)
			if tc.fromV140 {
				// Pre-v141/v247/v262 stored usage on messages.token_usage with the
				// raw @cloudflare model suffix and no usage_events.
				_, err = database.Writer().Exec(ctx, `DELETE FROM usage_events WHERE session_id = ?`, sessionID)
				require.NoError(t, err)
				_, err = database.Writer().Exec(ctx, `
					UPDATE messages
					SET model = CASE WHEN role = 'assistant' THEN ? ELSE model END,
						token_usage = CASE ordinal
							WHEN 1 THEN '{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":50,"output_tokens":100}'
							WHEN 3 THEN '{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":80,"output_tokens":200}'
							ELSE token_usage
						END
					WHERE session_id = ?`, model, sessionID)
				require.NoError(t, err)
				_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 140 WHERE id = ?`, sessionID)
				require.NoError(t, err)
			} else {
				_, err = database.Writer().Exec(ctx, `
					UPDATE usage_events
					SET occurred_at = CASE message_ordinal
						WHEN 1 THEN '2026-10-20T10:00:01Z'
						WHEN 3 THEN '2026-10-20T10:01:01Z'
						ELSE occurred_at
					END
					WHERE session_id = ?`, sessionID)
				require.NoError(t, err)
				_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
				require.NoError(t, err)
			}

			var updated string
			if tc.editOnly {
				updated = fmt.Sprintf(`{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":%q,"cost":0.001,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
{"role":"user","content":"Second question","timestamp":"2026-10-20T10:01:00.000000"}
{"role":"assistant","content":"Edited pinned answer","timestamp":"2026-10-20T10:01:01.000000","metadata":{"model":%q,"cost":0.002,"cost_source":"provider","usage":{"input_tokens":80,"output_tokens":200}}}
`, model, model)
			} else {
				// Rewind turn 2 (200 tokens), keeping turn 1 (100 tokens).
				updated = fmt.Sprintf(`{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":%q,"cost":0.001,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`, model)
			}
			require.NoError(t, os.WriteFile(path, []byte(updated), 0o600))
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1)

			restored, err := database.RestoreSession(ctx, trashed[0].ID)
			require.NoError(t, err)
			require.Equal(t, int64(1), restored)

			daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-10-20", To: "2026-10-20", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 300, daily.Totals.OutputTokens)
			assert.Equal(t, int64(3000), daily.Totals.TotalCost.Microdollars)

			filtered, err := database.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
				From: "2026-10-20", To: "2026-10-20", Timezone: "UTC", Model: storedModel,
			})
			require.NoError(t, err)
			assert.Equal(t, 300, filtered.TotalOutputTokens)
		})
	}
}

func messageContents(t *testing.T, database *archivedb.DB, id string) []string {
	t.Helper()
	msgs := syncenv.FetchMessages(t, database, id)
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.Content
	}
	return out
}

func TestRestoreThenReinstateAcrossResyncAllDoesNotDoubleCount(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const sessionID = "gptme:2026-10-20-resync-reinstate"
	root := t.TempDir()
	path := filepath.Join(root, "2026-10-20-resync-reinstate", "conversation.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

	twoTurns := `{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":50,"output_tokens":100}}}
{"role":"user","content":"Second question","timestamp":"2026-10-20T10:01:00.000000"}
{"role":"assistant","content":"Pinned second answer","timestamp":"2026-10-20T10:01:01.000000","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":80,"output_tokens":200}}}
`
	oneTurn := `{"role":"user","content":"First question","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"First answer","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":50,"output_tokens":100}}}
`
	require.NoError(t, os.WriteFile(path, []byte(twoTurns), 0o600))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	before := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, before, 4)
	_, err := database.PinMessage(ctx, sessionID, before[3].ID, nil)
	require.NoError(t, err)

	// Rewind turn 2 -> Trash copy preserves [turn 1, turn 2].
	require.NoError(t, os.WriteFile(path, []byte(oneTurn), 0o600))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1)

	// Restore copy -> total is 300 (100 live + 200 copy).
	copyID := trashed[0].ID
	restoredCount, err := database.RestoreSession(ctx, copyID)
	require.NoError(t, err)
	require.Equal(t, int64(1), restoredCount)

	// Reinstate turn 2 on disk and rebuild with ResyncAll: copy must reconcile
	// against the rebuilt live session so total stays 300 (not 500).
	require.NoError(t, os.WriteFile(path, []byte(twoTurns), 0o600))
	res := engine.ResyncAll(ctx, nil)
	require.True(t, res.ArchiveRebuilt)
	require.Empty(t, res.RebuildRefused)

	restoredCopy, err := database.GetSession(ctx, copyID)
	require.NoError(t, err)
	require.NotNil(t, restoredCopy)
	assert.Nil(t, restoredCopy.DeletedAt, "restored copy must remain active after ResyncAll")
	copyPins, err := database.ListPinnedMessages(ctx, copyID, "")
	require.NoError(t, err)
	require.Len(t, copyPins, 1)
	assert.Equal(t, 3, copyPins[0].Ordinal)
	copyMsgs := syncenv.FetchMessages(t, database, copyID)
	require.Len(t, copyMsgs, 4)
	assert.Empty(t, copyMsgs[1].TokenUsage)
	assert.Equal(t, 0, copyMsgs[1].OutputTokens)
	assert.Empty(t, copyMsgs[3].TokenUsage)
	assert.Equal(t, 0, copyMsgs[3].OutputTokens)

	daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 300, daily.Totals.OutputTokens,
		"reinstating a rewound turn across ResyncAll must reconcile restored copies without double counting")
}

func TestGptmeV261UpgradeChangedFileWithIdenticalReplies(t *testing.T) {
	origLocal := time.Local                       //nolint:forbidigo // gptme records local wall time.
	time.Local = time.FixedZone("UTC-4", -4*3600) //nolint:forbidigo // gptme records local wall time.
	t.Cleanup(func() { time.Local = origLocal })  //nolint:forbidigo // gptme records local wall time.

	for _, tc := range []struct {
		name           string
		resync         bool
		undoSecond     bool
		wantLiveOrd    int
		wantTrashCount int
	}{
		{name: "appended-prompt/sync", resync: false, undoSecond: false, wantLiveOrd: 3, wantTrashCount: 0},
		{name: "appended-prompt/resync", resync: true, undoSecond: false, wantLiveOrd: 3, wantTrashCount: 0},
		{name: "undone-second-reply/sync", resync: false, undoSecond: true, wantLiveOrd: -1, wantTrashCount: 1},
		{name: "undone-second-reply/resync", resync: true, undoSecond: true, wantLiveOrd: -1, wantTrashCount: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			const sessionID = "gptme:2026-10-20-v261-changed-file"
			root := t.TempDir()
			path := filepath.Join(root, "2026-10-20-v261-changed-file", "conversation.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

			initial := `{"role":"user","content":"Check status","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"All green.","timestamp":"2026-10-20T10:00:01.000000"}
{"role":"user","content":"Check status again","timestamp":"2026-10-20T14:00:00.000000"}
{"role":"assistant","content":"All green.","timestamp":"2026-10-20T14:00:01.000000"}
`
			require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			_, err := database.Writer().Exec(ctx, `
				UPDATE messages
				SET timestamp = CASE ordinal
					WHEN 0 THEN '2026-10-20T10:00:00Z'
					WHEN 1 THEN '2026-10-20T10:00:01Z'
					WHEN 2 THEN '2026-10-20T14:00:00Z'
					WHEN 3 THEN '2026-10-20T14:00:01Z'
				END
				WHERE session_id = ?`, sessionID)
			require.NoError(t, err)
			_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
			require.NoError(t, err)

			before := syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, before, 4)
			note := "second reply"
			_, err = database.PinMessage(ctx, sessionID, before[3].ID, &note)
			require.NoError(t, err)

			if tc.undoSecond {
				undone := `{"role":"user","content":"Check status","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"All green.","timestamp":"2026-10-20T10:00:01.000000"}
`
				require.NoError(t, os.WriteFile(path, []byte(undone), 0o600))
			} else {
				appended := initial + `{"role":"user","content":"One more check","timestamp":"2026-10-20T15:00:00.000000"}` + "\n"
				require.NoError(t, os.WriteFile(path, []byte(appended), 0o600))
			}

			if tc.resync {
				res := engine.ResyncAll(ctx, nil)
				require.True(t, res.ArchiveRebuilt)
				require.Empty(t, res.RebuildRefused)
			} else {
				require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			}

			pins, err := database.ListPinnedMessages(ctx, sessionID, "")
			require.NoError(t, err)
			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, tc.wantTrashCount)
			if tc.wantLiveOrd >= 0 {
				require.Len(t, pins, 1)
				assert.Equal(t, tc.wantLiveOrd, pins[0].Ordinal,
					"pin on second identical reply must stay on ordinal 3 after appending during v261 upgrade")
			} else {
				assert.Empty(t, pins,
					"undoing the second identical reply during v261 upgrade must not move its pin onto ordinal 1")
				copyPins, err := database.ListPinnedMessages(ctx, trashed[0].ID, "")
				require.NoError(t, err)
				require.Len(t, copyPins, 1)
				assert.Equal(t, 3, copyPins[0].Ordinal)
			}
		})
	}
}

func TestGptmePreV262UTC4IdenticalReplies4HoursApartRestore(t *testing.T) {
	origLocal := time.Local                       //nolint:forbidigo // gptme records local wall time.
	time.Local = time.FixedZone("UTC-4", -4*3600) //nolint:forbidigo // gptme records local wall time.
	t.Cleanup(func() { time.Local = origLocal })  //nolint:forbidigo // gptme records local wall time.

	const model = "openrouter/deepseek/deepseek-v4.1-flash@cloudflare"
	for _, providerPriced := range []bool{false, true} {
		name := "token-usage"
		if providerPriced {
			name = "provider-priced"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			const sessionID = "gptme:2026-10-20-utc4-4hr-collision"
			root := t.TempDir()
			path := filepath.Join(root, "2026-10-20-utc4-4hr-collision", "conversation.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

			meta := fmt.Sprintf(`{"model":%q,"usage":{"input_tokens":50,"output_tokens":100}}`, model)
			if providerPriced {
				meta = fmt.Sprintf(`{"model":%q,"cost":0.001,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}`, model)
			}
			// Two identical 100-token replies 4 hours apart in UTC-4:
			// v261 stored 10:00:01Z and 14:00:01Z; v262 stores 14:00:01Z and 18:00:01Z.
			initial := fmt.Sprintf(`{"role":"user","content":"Check","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"All green.","timestamp":"2026-10-20T10:00:01.000000","metadata":%s}
{"role":"user","content":"Check again","timestamp":"2026-10-20T14:00:00.000000"}
{"role":"assistant","content":"All green.","timestamp":"2026-10-20T14:00:01.000000","metadata":%s}
`, meta, meta)
			require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			before := syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, before, 4)
			storedModel := before[3].Model
			_, err := database.PinMessage(ctx, sessionID, before[3].ID, nil)
			require.NoError(t, err)

			// Rewind stored timestamps and data_version to pre-v262 naive UTC.
			_, err = database.Writer().Exec(ctx, `
				UPDATE messages
				SET timestamp = CASE ordinal
					WHEN 0 THEN '2026-10-20T10:00:00Z'
					WHEN 1 THEN '2026-10-20T10:00:01Z'
					WHEN 2 THEN '2026-10-20T14:00:00Z'
					WHEN 3 THEN '2026-10-20T14:00:01Z'
				END
				WHERE session_id = ?`, sessionID)
			require.NoError(t, err)
			if providerPriced {
				_, err = database.Writer().Exec(ctx, `
					UPDATE usage_events
					SET occurred_at = CASE message_ordinal
						WHEN 1 THEN '2026-10-20T10:00:01Z'
						WHEN 3 THEN '2026-10-20T14:00:01Z'
					END
					WHERE session_id = ?`, sessionID)
				require.NoError(t, err)
			}
			_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
			require.NoError(t, err)

			// Undo the second reply (14:00 local -> 18:00Z), leaving only the
			// first reply (10:00 local -> 14:00Z) on live.
			undone := fmt.Sprintf(`{"role":"user","content":"Check","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"All green.","timestamp":"2026-10-20T10:00:01.000000","metadata":%s}
`, meta)
			require.NoError(t, os.WriteFile(path, []byte(undone), 0o600))
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1)
			copyID := trashed[0].ID
			restored, err := database.RestoreSession(ctx, copyID)
			require.NoError(t, err)
			require.Equal(t, int64(1), restored)

			// Verify the first reply (ordinal 1, surviving on live) was
			// stripped while the undone second reply (ordinal 3) kept its usage.
			copyMsgs := syncenv.FetchMessages(t, database, copyID)
			require.Len(t, copyMsgs, 4)
			assert.Empty(t, copyMsgs[1].TokenUsage)
			assert.False(t, copyMsgs[1].HasOutputTokens)
			assert.Equal(t, 0, copyMsgs[1].OutputTokens)
			assert.True(t, copyMsgs[3].HasOutputTokens)
			assert.Equal(t, 100, copyMsgs[3].OutputTokens)
			if providerPriced {
				copyEvents, err := db.UsageEventsWithQuerier(ctx, database.Reader(), copyID, 0)
				require.NoError(t, err)
				require.Len(t, copyEvents, 1)
				require.NotNil(t, copyEvents[0].MessageOrdinal)
				assert.Equal(t, 3, *copyEvents[0].MessageOrdinal)
			}

			daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-10-20", To: "2026-10-20", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 200, daily.Totals.OutputTokens,
				"first reply (10:00 local -> 14:00Z) must match live without colliding with undone second reply (14:00 local -> 18:00Z)")

			filtered, err := database.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
				From: "2026-10-20", To: "2026-10-20", Timezone: "UTC", Model: storedModel,
			})
			require.NoError(t, err)
			assert.Equal(t, 200, filtered.TotalOutputTokens,
				"analytics display tokens must also match 200 without retaining stripped provider-priced display counters")
		})
	}
}

func TestCodeWhalePolicySwitchFullToUsageOnlyWithAppendAndPriorCompaction(t *testing.T) {
	t.Parallel()
	for _, resync := range []bool{false, true} {
		name := "sync"
		if resync {
			name = "resync"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			dir := t.TempDir()
			const sessionID = "deepseek-tui:garden"

			opening := codeWhaleText("user", "Opening prompt")
			writeCodeWhaleSession(t, dir,
				opening,
				codeWhaleText("assistant", "Pre-compaction reply"),
			)

			dbPath := filepath.Join(t.TempDir(), "archive.db")
			fullDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			fullEngine := sync.NewEngine(ctx, fullDB, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
				Machine:   "local",
			})
			require.Equal(t, 1, fullEngine.SyncAll(ctx, nil).Synced)

			// Compact on disk and add a post-compaction reply, then pin it.
			writeCodeWhaleSession(t, dir,
				opening,
				codeWhaleCheckpoint("Codewhale handoff note. Earlier discussion summarized."),
				codeWhaleText("user", "Post-compaction question"),
				codeWhaleText("assistant", "Pinned post-compaction reply"),
			)
			require.Equal(t, 1, fullEngine.SyncAll(ctx, nil).Synced)
			compactedMsgs := syncenv.FetchMessages(t, fullDB, sessionID)
			pinnedMsg := compactedMsgs[len(compactedMsgs)-1]
			require.Equal(t, "Pinned post-compaction reply", pinnedMsg.Content)
			_, err = fullDB.PinMessage(ctx, sessionID, pinnedMsg.ID, nil)
			require.NoError(t, err)
			fullEngine.Close()
			require.NoError(t, fullDB.Close())

			// Append another turn on disk and reopen under usage-only storage.
			writeCodeWhaleSession(t, dir,
				opening,
				codeWhaleCheckpoint("Codewhale handoff note. Earlier discussion summarized."),
				codeWhaleText("user", "Post-compaction question"),
				codeWhaleText("assistant", "Pinned post-compaction reply"),
				codeWhaleText("user", "Follow-up question"),
				codeWhaleText("assistant", "Follow-up reply"),
			)

			usageDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			t.Cleanup(func() { _ = usageDB.Close() })
			usageDB.SetArchiveContent(config.ArchiveContentUsage)
			usageEngine := sync.NewEngine(ctx, usageDB, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
				Machine:   "local",
			})
			t.Cleanup(usageEngine.Close)

			if resync {
				res := usageEngine.ResyncAll(ctx, nil)
				require.True(t, res.ArchiveRebuilt)
				require.Empty(t, res.RebuildRefused)
			} else {
				require.Equal(t, 1, usageEngine.SyncAll(ctx, nil).Synced)
			}

			livePins, err := usageDB.ListPinnedMessages(ctx, sessionID, "")
			require.NoError(t, err)
			require.Len(t, livePins, 1,
				"surviving post-compaction pin must stay live across full -> usage-only switch even with appended turns")
			usageMsgs := syncenv.FetchMessages(t, usageDB, sessionID)
			require.GreaterOrEqual(t, len(usageMsgs), 2)
			// Verify the pin targets the post-compaction reply (first post-compaction
			// assistant row, source ordinal 3), NOT the appended follow-up reply.
			assert.Equal(t, 3, livePins[0].Ordinal,
				"pin must stay on the post-compaction reply at source ordinal 3, not the appended follow-up")
			assert.NotEqual(t, usageMsgs[len(usageMsgs)-1].Ordinal, livePins[0].Ordinal)
			trashed, err := usageDB.ListTrashedSessions(ctx)
			require.NoError(t, err)
			assert.Empty(t, trashed)
		})
	}
}

func TestCodeWhaleCompactedUsageOnlyToFullDoesNotPinBlankRow(t *testing.T) {
	t.Parallel()
	for _, resync := range []bool{false, true} {
		name := "sync"
		if resync {
			name = "resync"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			dir := t.TempDir()
			const sessionID = "deepseek-tui:garden"

			opening := codeWhaleText("user", "Opening prompt")
			writeCodeWhaleSession(t, dir,
				opening,
				codeWhaleText("assistant", "Pinned early reply"),
			)

			dbPath := filepath.Join(t.TempDir(), "archive.db")
			usageDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			usageDB.SetArchiveContent(config.ArchiveContentUsage)
			usageEngine := sync.NewEngine(ctx, usageDB, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
				Machine:   "local",
			})
			require.Equal(t, 1, usageEngine.SyncAll(ctx, nil).Synced)
			initial := syncenv.FetchMessages(t, usageDB, sessionID)
			require.Len(t, initial, 1)
			_, err = usageDB.PinMessage(ctx, sessionID, initial[0].ID, nil)
			require.NoError(t, err)
			usageEngine.Close()
			require.NoError(t, usageDB.Close())

			// Compact on disk (dropping the early reply) and switch to full-text mode.
			writeCodeWhaleSession(t, dir,
				opening,
				codeWhaleCheckpoint("Codewhale handoff note. Earlier discussion summarized."),
				codeWhaleText("user", "Post-compaction question"),
				codeWhaleText("assistant", "Post-compaction reply"),
			)

			fullDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			t.Cleanup(func() { _ = fullDB.Close() })
			fullDB.SetArchiveContent(config.ArchiveContentFull)
			fullEngine := sync.NewEngine(ctx, fullDB, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
				Machine:   "local",
			})
			t.Cleanup(fullEngine.Close)

			if resync {
				res := fullEngine.ResyncAll(ctx, nil)
				require.True(t, res.ArchiveRebuilt)
				require.Empty(t, res.RebuildRefused)
			} else {
				require.Equal(t, 1, fullEngine.SyncAll(ctx, nil).Synced)
			}
			livePins, err := fullDB.ListPinnedMessages(ctx, sessionID, "")
			require.NoError(t, err)
			assert.Empty(t, livePins, "compacted-away usage-only pin must move to Trash rather than pinning a blank retained row")
			trashed, err := fullDB.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1)
			trashedPins, err := fullDB.ListPinnedMessages(ctx, trashed[0].ID, "")
			require.NoError(t, err)
			require.Len(t, trashedPins, 1, "trashed usage-only copy must preserve the compacted-away pin")
			assert.Equal(t, initial[0].Ordinal, trashedPins[0].Ordinal)
		})
	}
}

func TestGptmeV261UpgradeThreeIdenticalRepliesUndoThird(t *testing.T) {
	origLocal := time.Local                       //nolint:forbidigo // gptme records local wall time.
	time.Local = time.FixedZone("UTC-4", -4*3600) //nolint:forbidigo // gptme records local wall time.
	t.Cleanup(func() { time.Local = origLocal })  //nolint:forbidigo // gptme records local wall time.

	for _, resync := range []bool{false, true} {
		name := "sync"
		if resync {
			name = "resync"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			const sessionID = "gptme:2026-10-20-v261-three-chain"
			root := t.TempDir()
			path := filepath.Join(root, "2026-10-20-v261-three-chain", "conversation.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

			initial := `{"role":"user","content":"Check 1","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"All green.","timestamp":"2026-10-20T10:00:01.000000"}
{"role":"user","content":"Check 2","timestamp":"2026-10-20T14:00:00.000000"}
{"role":"assistant","content":"All green.","timestamp":"2026-10-20T14:00:01.000000"}
{"role":"user","content":"Check 3","timestamp":"2026-10-20T18:00:00.000000"}
{"role":"assistant","content":"All green.","timestamp":"2026-10-20T18:00:01.000000"}
`
			require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			_, err := database.Writer().Exec(ctx, `
				UPDATE messages
				SET timestamp = CASE ordinal
					WHEN 0 THEN '2026-10-20T10:00:00Z'
					WHEN 1 THEN '2026-10-20T10:00:01Z'
					WHEN 2 THEN '2026-10-20T14:00:00Z'
					WHEN 3 THEN '2026-10-20T14:00:01Z'
					WHEN 4 THEN '2026-10-20T18:00:00Z'
					WHEN 5 THEN '2026-10-20T18:00:01Z'
				END
				WHERE session_id = ?`, sessionID)
			require.NoError(t, err)
			_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
			require.NoError(t, err)

			before := syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, before, 6)
			note := "third reply"
			_, err = database.PinMessage(ctx, sessionID, before[5].ID, &note)
			require.NoError(t, err)

			// Undo the third reply (18:00 local). Under v262, the surviving two
			// replies shift to 14:00Z and 18:00Z; the undone third reply's pin
			// must move to Trash rather than colliding with shifted reply 2 (18:00Z).
			undone := `{"role":"user","content":"Check 1","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"All green.","timestamp":"2026-10-20T10:00:01.000000"}
{"role":"user","content":"Check 2","timestamp":"2026-10-20T14:00:00.000000"}
{"role":"assistant","content":"All green.","timestamp":"2026-10-20T14:00:01.000000"}
`
			require.NoError(t, os.WriteFile(path, []byte(undone), 0o600))
			if resync {
				res := engine.ResyncAll(ctx, nil)
				require.True(t, res.ArchiveRebuilt)
				require.Empty(t, res.RebuildRefused)
			} else {
				require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			}

			livePins, err := database.ListPinnedMessages(ctx, sessionID, "")
			require.NoError(t, err)
			assert.Empty(t, livePins, "undoing the third chained identical reply must not migrate its pin backward")
			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1)
			copyPins, err := database.ListPinnedMessages(ctx, trashed[0].ID, "")
			require.NoError(t, err)
			require.Len(t, copyPins, 1)
			assert.Equal(t, 5, copyPins[0].Ordinal)
		})
	}
}

func TestGptmeUsageOnlyPreV262RestoreDoesNotDoubleCount(t *testing.T) {
	origLocal := time.Local                       //nolint:forbidigo // gptme records local wall time.
	time.Local = time.FixedZone("UTC-4", -4*3600) //nolint:forbidigo // gptme records local wall time.
	t.Cleanup(func() { time.Local = origLocal })  //nolint:forbidigo // gptme records local wall time.

	const model = "openrouter/deepseek/deepseek-v4.1-flash@cloudflare"
	for _, providerPriced := range []bool{false, true} {
		name := "token-usage"
		if providerPriced {
			name = "provider-priced"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			const sessionID = "gptme:2026-10-20-usage-only-v261-restore"
			root := t.TempDir()
			path := filepath.Join(root, "2026-10-20-usage-only-v261-restore", "conversation.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

			meta := fmt.Sprintf(`{"model":%q,"usage":{"input_tokens":50,"output_tokens":100}}`, model)
			if providerPriced {
				meta = fmt.Sprintf(`{"model":%q,"cost":0.001,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}`, model)
			}
			initial := fmt.Sprintf(`{"role":"user","content":"Check","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"Reply 1","timestamp":"2026-10-20T10:00:01.000000","metadata":%s}
{"role":"user","content":"Check 2","timestamp":"2026-10-20T14:00:00.000000"}
{"role":"assistant","content":"Reply 2","timestamp":"2026-10-20T14:00:01.000000","metadata":%s}
`, meta, meta)
			require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

			database := dbtest.OpenTestDB(t)
			database.SetArchiveContent(config.ArchiveContentUsage)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			before := syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, before, 2)
			storedModel := before[1].Model
			_, err := database.PinMessage(ctx, sessionID, before[1].ID, nil)
			require.NoError(t, err)

			// Rewind stored rows to v261 naive-local timestamps.
			_, err = database.Writer().Exec(ctx, `
				UPDATE messages
				SET timestamp = CASE ordinal
					WHEN 1 THEN '2026-10-20T10:00:01Z'
					WHEN 3 THEN '2026-10-20T14:00:01Z'
				END
				WHERE session_id = ?`, sessionID)
			require.NoError(t, err)
			if providerPriced {
				_, err = database.Writer().Exec(ctx, `
					UPDATE usage_events
					SET occurred_at = CASE message_ordinal
						WHEN 1 THEN '2026-10-20T10:00:01Z'
						WHEN 3 THEN '2026-10-20T14:00:01Z'
					END
					WHERE session_id = ?`, sessionID)
				require.NoError(t, err)
			}
			_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
			require.NoError(t, err)

			undone := fmt.Sprintf(`{"role":"user","content":"Check","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"Reply 1","timestamp":"2026-10-20T10:00:01.000000","metadata":%s}
`, meta)
			require.NoError(t, os.WriteFile(path, []byte(undone), 0o600))
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1)
			copyID := trashed[0].ID
			restored, err := database.RestoreSession(ctx, copyID)
			require.NoError(t, err)
			require.Equal(t, int64(1), restored)

			copyMsgs := syncenv.FetchMessages(t, database, copyID)
			byOrd := make(map[int]db.Message, len(copyMsgs))
			for _, m := range copyMsgs {
				byOrd[m.Ordinal] = m
			}
			assert.Empty(t, byOrd[1].TokenUsage, "shared pre-v262 turn at ordinal 1 must be stripped")
			assert.Equal(t, 0, byOrd[1].OutputTokens)
			assert.False(t, byOrd[1].HasOutputTokens)
			assert.Equal(t, 100, byOrd[3].OutputTokens, "removed turn at ordinal 3 must retain its 100 output tokens")
			if providerPriced {
				evs, err := db.UsageEventsWithQuerier(ctx, database.Reader(), copyID, 0)
				require.NoError(t, err)
				require.Len(t, evs, 1)
				require.NotNil(t, evs[0].MessageOrdinal)
				assert.Equal(t, 3, *evs[0].MessageOrdinal)
				assert.Equal(t, 100, evs[0].OutputTokens)
			}

			daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 200, daily.Totals.OutputTokens)

			analytics, err := database.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
				From: "2026-10-19", To: "2026-10-21", Timezone: "UTC", Model: storedModel,
			})
			require.NoError(t, err)
			assert.Equal(t, 200, analytics.TotalOutputTokens)
		})
	}
}

func TestGptmeRestoredCopiesAcrossV261AndV262TrashLiveDoesNotDoubleCount(t *testing.T) {
	origLocal := time.Local                       //nolint:forbidigo // gptme records local wall time.
	time.Local = time.FixedZone("UTC-4", -4*3600) //nolint:forbidigo // gptme records local wall time.
	t.Cleanup(func() { time.Local = origLocal })  //nolint:forbidigo // gptme records local wall time.

	ctx := t.Context()
	const sessionID = "gptme:2026-10-20-two-copies-v261-v262"
	root := t.TempDir()
	path := filepath.Join(root, "2026-10-20-two-copies-v261-v262", "conversation.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

	threeTurns := `{"role":"user","content":"Q1","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"A1","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":50,"output_tokens":100}}}
{"role":"user","content":"Q2","timestamp":"2026-10-20T10:05:00.000000"}
{"role":"assistant","content":"A2","timestamp":"2026-10-20T10:05:01.000000","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":60,"output_tokens":200}}}
{"role":"user","content":"Q3","timestamp":"2026-10-20T10:10:00.000000"}
{"role":"assistant","content":"A3","timestamp":"2026-10-20T10:10:01.000000","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":70,"output_tokens":300}}}
`
	twoTurns := `{"role":"user","content":"Q1","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"A1","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":50,"output_tokens":100}}}
{"role":"user","content":"Q2","timestamp":"2026-10-20T10:05:00.000000"}
{"role":"assistant","content":"A2","timestamp":"2026-10-20T10:05:01.000000","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":60,"output_tokens":200}}}
`
	oneTurn := `{"role":"user","content":"Q1","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"A1","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":50,"output_tokens":100}}}
`
	require.NoError(t, os.WriteFile(path, []byte(threeTurns), 0o600))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	msgs := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 6)
	_, err := database.PinMessage(ctx, sessionID, msgs[5].ID, nil)
	require.NoError(t, err)
	_, err = database.PinMessage(ctx, sessionID, msgs[3].ID, nil)
	require.NoError(t, err)

	// Rewind stored rows to v261 naive-local timestamps, then undo turn 3 ->
	// produces v261 Trash copy A holding turns [1, 2, 3] and v262 live [1, 2].
	_, err = database.Writer().Exec(ctx, `
		UPDATE messages
		SET timestamp = CASE ordinal
			WHEN 0 THEN '2026-10-20T10:00:00Z'
			WHEN 1 THEN '2026-10-20T10:00:01Z'
			WHEN 2 THEN '2026-10-20T10:05:00Z'
			WHEN 3 THEN '2026-10-20T10:05:01Z'
			WHEN 4 THEN '2026-10-20T10:10:00Z'
			WHEN 5 THEN '2026-10-20T10:10:01Z'
		END
		WHERE session_id = ?`, sessionID)
	require.NoError(t, err)
	_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
	require.NoError(t, err)
	_, err = database.Writer().Exec(ctx, `DELETE FROM archive_metadata WHERE key = ?`, db.GptmeTimestampEvidenceMetadataPrefix+sessionID)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(path, []byte(twoTurns), 0o600))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	// Now undo turn 2 at v262 -> produces v262 Trash copy B holding turns [1, 2].
	require.NoError(t, os.WriteFile(path, []byte(oneTurn), 0o600))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 2)
	for _, tr := range trashed {
		n, err := database.RestoreSession(ctx, tr.ID)
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
	}

	// Trash the live session so copy A (v261) and copy B (v262) reconcile
	// directly against each other.
	require.NoError(t, database.SoftDeleteSession(ctx, sessionID))

	daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 600, daily.Totals.OutputTokens,
		"restored v261 and v262 copies must deduplicate shared turns symmetrically after trashing the live session")
}

func TestIncrementalAppendReinstatingTurnReconcilesRestoredCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	projDir := filepath.Join(root, "-tmp-proj")
	require.NoError(t, os.MkdirAll(projDir, 0o755))
	const rawID = "11111111-1111-4111-8111-111111111111"
	const sessionID = rawID
	path := filepath.Join(projDir, rawID+".jsonl")

	turn1 := `{"type":"user","uuid":"u1","sessionId":"` + rawID + `","timestamp":"2026-10-20T10:00:00Z","cwd":"/tmp/proj","message":{"role":"user","content":"First"}}` + "\n" +
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"` + rawID + `","timestamp":"2026-10-20T10:00:01Z","requestId":"r1","message":{"id":"m1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"First reply"}],"usage":{"input_tokens":50,"output_tokens":100}}}` + "\n"
	turn2 := `{"type":"user","uuid":"u2","parentUuid":"a1","sessionId":"` + rawID + `","timestamp":"2026-10-20T10:01:00Z","cwd":"/tmp/proj","message":{"role":"user","content":"Second"}}` + "\n" +
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","sessionId":"` + rawID + `","timestamp":"2026-10-20T10:01:01Z","requestId":"r2","message":{"id":"m2","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"Pinned reply"}],"usage":{"input_tokens":80,"output_tokens":200}}}` + "\n"

	require.NoError(t, os.WriteFile(path, []byte(turn1+turn2), 0o600))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	before := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, before, 4)
	_, err := database.PinMessage(ctx, sessionID, before[3].ID, nil)
	require.NoError(t, err)

	// Rewind turn 2 -> Trash copy keeps turns 1+2.
	require.NoError(t, os.WriteFile(path, []byte(turn1), 0o600))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1)

	copyID := trashed[0].ID
	n, err := database.RestoreSession(ctx, copyID)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	// Append turn 2 back via incremental SyncPaths (file grows at same inode).
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(turn2)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	engine.SyncPaths([]string{path})

	liveAfter, err := database.GetSessionFull(ctx, sessionID)
	require.NoError(t, err)
	require.NotNil(t, liveAfter)
	assert.True(t, liveAfter.LastWriteIncremental,
		"appending a reinstated turn must take the incremental write path")

	daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 300, daily.Totals.OutputTokens,
		"reinstating a turn via incremental append must reconcile restored copies immediately")
	copyMsgs := syncenv.FetchMessages(t, database, copyID)
	require.Len(t, copyMsgs, 4)
	assert.Empty(t, copyMsgs[3].TokenUsage)
	assert.Equal(t, 0, copyMsgs[3].OutputTokens)
}

func TestDatedPolicySwitchWithAppendPreservesLivePin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		fromMode config.ArchiveContent
		toMode   config.ArchiveContent
		resync   bool
	}{
		{name: "full-to-usage/sync", fromMode: config.ArchiveContentFull, toMode: config.ArchiveContentUsage, resync: false},
		{name: "full-to-usage/resync", fromMode: config.ArchiveContentFull, toMode: config.ArchiveContentUsage, resync: true},
		{name: "usage-to-full/sync", fromMode: config.ArchiveContentUsage, toMode: config.ArchiveContentFull, resync: false},
		{name: "usage-to-full/resync", fromMode: config.ArchiveContentUsage, toMode: config.ArchiveContentFull, resync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			const sessionID = "gptme:2026-10-20-dated-policy-append"
			root := t.TempDir()
			path := filepath.Join(root, "2026-10-20-dated-policy-append", "conversation.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

			initial := `{"role":"user","content":"First","timestamp":"2026-10-20T10:00:00.000000Z"}
{"role":"assistant","content":"Pinned reply","timestamp":"2026-10-20T10:00:01.000000Z","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":50,"output_tokens":100}}}
`
			appended := initial + `{"role":"user","content":"Second","timestamp":"2026-10-20T10:05:00.000000Z"}
{"role":"assistant","content":"Follow-up reply","timestamp":"2026-10-20T10:05:01.000000Z","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":60,"output_tokens":150}}}
`
			require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

			dbPath := filepath.Join(t.TempDir(), "archive.db")
			firstDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			firstDB.SetArchiveContent(tc.fromMode)
			firstEngine := sync.NewEngine(ctx, firstDB, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
				Machine:   "local",
			})
			require.Equal(t, 1, firstEngine.SyncAll(ctx, nil).Synced)
			msgs := syncenv.FetchMessages(t, firstDB, sessionID)
			pinnedMsg := msgs[len(msgs)-1]
			require.Equal(t, "assistant", pinnedMsg.Role)
			_, err = firstDB.PinMessage(ctx, sessionID, pinnedMsg.ID, nil)
			require.NoError(t, err)
			firstEngine.Close()
			require.NoError(t, firstDB.Close())

			require.NoError(t, os.WriteFile(path, []byte(appended), 0o600))
			secondDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			t.Cleanup(func() { _ = secondDB.Close() })
			secondDB.SetArchiveContent(tc.toMode)
			secondEngine := sync.NewEngine(ctx, secondDB, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
				Machine:   "local",
			})
			t.Cleanup(secondEngine.Close)

			if tc.resync {
				res := secondEngine.ResyncAll(ctx, nil)
				require.True(t, res.ArchiveRebuilt)
				require.Empty(t, res.RebuildRefused)
			} else {
				require.Equal(t, 1, secondEngine.SyncAll(ctx, nil).Synced)
			}

			livePins, err := secondDB.ListPinnedMessages(ctx, sessionID, "")
			require.NoError(t, err)
			require.Len(t, livePins, 1, "dated UUID-less pin must stay live across policy switch with appended turn")
			assert.Equal(t, pinnedMsg.Ordinal, livePins[0].Ordinal)
			if tc.toMode == config.ArchiveContentFull {
				afterMsgs := syncenv.FetchMessages(t, secondDB, sessionID)
				require.Greater(t, len(afterMsgs), livePins[0].Ordinal)
				assert.Equal(t, "Pinned reply", afterMsgs[livePins[0].Ordinal].Content)
			}
			trashed, err := secondDB.ListTrashedSessions(ctx)
			require.NoError(t, err)
			assert.Empty(t, trashed)
		})
	}
}

func TestForgeUsageOnlyPolicySwitchCopyRestoreDoesNotDoubleCount(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		fromMode config.ArchiveContent
		toMode   config.ArchiveContent
	}{
		{name: "full-to-usage", fromMode: config.ArchiveContentFull, toMode: config.ArchiveContentUsage},
		{name: "usage-to-full", fromMode: config.ArchiveContentUsage, toMode: config.ArchiveContentFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			forgeDir := t.TempDir()
			forge := syncenv.CreateForgeDB(t, forgeDir)
			forge.SaveContext(t, "2026-05-02 10:00:00",
				forgePrompt("First question"),
				forgeReply("Shared billed reply", 50, 100),
				forgePrompt("Second question"),
				forgeReply("Pinned billed reply", 80, 200),
			)

			dbPath := filepath.Join(t.TempDir(), "archive.db")
			firstDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			firstDB.SetArchiveContent(tc.fromMode)
			firstEngine := sync.NewEngine(ctx, firstDB, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
				Machine:   "local",
			})
			require.Equal(t, 1, firstEngine.SyncAll(ctx, nil).Synced)
			require.Equal(t, 300, forgeOutputTokens(t, firstDB))

			before := syncenv.FetchMessages(t, firstDB, forgeCompactionID)
			pinnedMsg := before[len(before)-1]
			require.Equal(t, "assistant", pinnedMsg.Role)
			_, err = firstDB.PinMessage(ctx, forgeCompactionID, pinnedMsg.ID, nil)
			require.NoError(t, err)

			// Undo the pinned second turn under the initial policy so a Trash
			// copy is created before the storage policy switch.
			forge.SaveContext(t, "2026-05-02 10:05:00",
				forgePrompt("First question"),
				forgeReply("Shared billed reply", 50, 100),
			)
			require.Equal(t, 1, firstEngine.SyncAll(ctx, nil).Synced)
			trashedBefore, err := firstDB.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashedBefore, 1)
			copyID := trashedBefore[0].ID

			firstEngine.Close()
			require.NoError(t, firstDB.Close())

			// Switch storage policy and run a full ResyncAll rebuild, then
			// restore the pre-existing Trash copy.
			secondDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			t.Cleanup(func() { _ = secondDB.Close() })
			secondDB.SetArchiveContent(tc.toMode)
			secondEngine := sync.NewEngine(ctx, secondDB, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
				Machine:   "local",
			})
			t.Cleanup(secondEngine.Close)

			res := secondEngine.ResyncAll(ctx, nil)
			require.True(t, res.ArchiveRebuilt)
			require.Empty(t, res.RebuildRefused)

			n, err := secondDB.RestoreSession(ctx, copyID)
			require.NoError(t, err)
			require.Equal(t, int64(1), n)

			daily, err := secondDB.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-05-01", To: "2026-05-03", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 300, daily.Totals.OutputTokens,
				"switching storage policy via ResyncAll and restoring a Trash copy must not double-count shared undated turns")

			reconciledCopyMsgs := syncenv.FetchMessages(t, secondDB, copyID)
			var assistantMsgs []db.Message
			for _, m := range reconciledCopyMsgs {
				if m.Role == "assistant" {
					assistantMsgs = append(assistantMsgs, m)
				}
			}
			require.Len(t, assistantMsgs, 2)
			assert.Empty(t, assistantMsgs[0].TokenUsage, "shared undated turn must be stripped on restore")
			assert.Equal(t, 0, assistantMsgs[0].OutputTokens)
			assert.Equal(t, 200, assistantMsgs[1].OutputTokens)
		})
	}
}

func TestLiteralTimestampReplacedSessionIDNotTreatedAsCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	const (
		baseDirName = "2026-10-20-garden"
		baseID      = "gptme:" + baseDirName
		otherID     = "gptme:2026-10-20-garden:replaced:20261020T110000.000000000Z"
	)
	content := `{"role":"user","content":"Question","timestamp":"2026-10-20T10:00:00.000000Z"}
{"role":"assistant","content":"Answer","timestamp":"2026-10-20T10:00:01.000000Z","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":50,"output_tokens":100}}}
`
	basePath := filepath.Join(root, baseDirName, "conversation.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(basePath), 0o755))
	require.NoError(t, os.WriteFile(basePath, []byte(content), 0o600))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	// Seed an independent file-backed session whose literal ID happens to match
	// the :replaced:<timestamp> shape using a Windows-safe non-empty file_path.
	otherPath := filepath.Join(root, "independent-other", "conversation.jsonl")
	otherFileSize := int64(len(content))
	otherMtime := int64(1760954401000000000)
	baseMsgs := syncenv.FetchMessages(t, database, baseID)
	require.Len(t, baseMsgs, 2)
	otherMsgs := make([]db.Message, len(baseMsgs))
	for i, m := range baseMsgs {
		m.ID = 0
		m.SessionID = otherID
		otherMsgs[i] = m
	}
	baseSess, err := database.GetSessionFull(ctx, baseID)
	require.NoError(t, err)
	require.NotNil(t, baseSess)
	otherSess := *baseSess
	otherSess.ID = otherID
	otherSess.FilePath = &otherPath
	otherSess.FileSize = &otherFileSize
	otherSess.FileMtime = &otherMtime
	_, err = database.WriteSessionBatch([]db.SessionBatchWrite{{
		Session:         otherSess,
		Messages:        otherMsgs,
		DataVersion:     baseSess.DataVersion,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)

	// Editing and re-syncing baseID while keeping its shared billed reply must
	// not misclassify file-backed otherID as a replaced copy of baseID.
	editedBase := content + `{"role":"user","content":"Follow-up","timestamp":"2026-10-20T10:02:00.000000Z"}
{"role":"assistant","content":"Follow-up answer","timestamp":"2026-10-20T10:02:01.000000Z"}
`
	require.NoError(t, os.WriteFile(basePath, []byte(editedBase), 0o600))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 200, daily.Totals.OutputTokens,
		"re-syncing baseID must not strip independent file-backed session with literal :replaced:<timestamp> ID")
	gotOtherMsgs := syncenv.FetchMessages(t, database, otherID)
	require.Len(t, gotOtherMsgs, 2)
	assert.Equal(t, 100, gotOtherMsgs[1].OutputTokens)

	// Trashing and restoring otherID must also preserve its usage intact.
	require.NoError(t, database.SoftDeleteSession(ctx, otherID))
	n, err := database.RestoreSession(ctx, otherID)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	daily, err = database.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 200, daily.Totals.OutputTokens,
		"independent file-backed session whose ID contains :replaced:<timestamp> must keep its full usage")
	gotOtherMsgs = syncenv.FetchMessages(t, database, otherID)
	require.Len(t, gotOtherMsgs, 2)
	assert.Equal(t, 100, gotOtherMsgs[1].OutputTokens)
}

func TestMalformedGptmeAndCodeWhaleContentPreservesArchivedHistory(t *testing.T) {
	t.Parallel()
	t.Run("gptme-null-and-object-content", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		const sessionID = "gptme:2026-10-20-malformed-content"
		root := t.TempDir()
		path := filepath.Join(root, "2026-10-20-malformed-content", "conversation.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

		valid := `{"role":"user","content":"Summarize","timestamp":"2026-10-20T10:00:00.000000Z"}
{"role":"assistant","content":"Detailed summary","timestamp":"2026-10-20T10:00:01.000000Z","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":50,"output_tokens":100}}}
`
		require.NoError(t, os.WriteFile(path, []byte(valid), 0o600))

		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		for _, badContent := range []string{`null`, `{"nested":"object"}`} {
			damaged := fmt.Sprintf(`{"role":"user","content":"Summarize","timestamp":"2026-10-20T10:00:00.000000Z"}
{"role":"assistant","content":%s,"timestamp":"2026-10-20T10:00:01.000000Z"}
`, badContent)
			require.NoError(t, os.WriteFile(path, []byte(damaged), 0o600))
			engine.SyncAll(ctx, nil)

			msgs := syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, msgs, 2, "sync must preserve archived reply when content is %s", badContent)
			assert.Equal(t, "Detailed summary", msgs[1].Content)
			assert.Equal(t, 100, msgs[1].OutputTokens)

			res := engine.ResyncAll(ctx, nil)
			require.True(t, res.ArchiveRebuilt)
			msgs = syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, msgs, 2, "rebuild must preserve archived reply when content is %s", badContent)
			assert.Equal(t, "Detailed summary", msgs[1].Content)
			assert.Equal(t, 100, msgs[1].OutputTokens)
		}
	})

	t.Run("codewhale-null-message", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		const sessionID = "deepseek-tui:garden"
		dir := t.TempDir()

		writeCodeWhaleSession(t, dir,
			codeWhaleText("user", "Inspect logs"),
			codeWhaleText("assistant", "All green"),
		)
		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		// Corrupt the second entry to JSON null.
		damaged := `{"metadata":{"id":"garden","title":"Garden","workspace":"/tmp/garden","model":"deepseek-chat","created_at":"2026-06-01T10:00:00Z","updated_at":"2026-06-01T10:05:00Z"},"messages":[{"role":"user","content":"Inspect logs"},null]}`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "garden.json"), []byte(damaged), 0o600))
		engine.SyncAll(ctx, nil)

		msgs := syncenv.FetchMessages(t, database, sessionID)
		require.Len(t, msgs, 2, "sync must preserve CodeWhale reply when transcript contains null message")
		assert.Equal(t, "All green", msgs[1].Content)

		res := engine.ResyncAll(ctx, nil)
		require.True(t, res.ArchiveRebuilt)
		msgs = syncenv.FetchMessages(t, database, sessionID)
		require.Len(t, msgs, 2, "rebuild must preserve CodeWhale reply when transcript contains null message")
		assert.Equal(t, "All green", msgs[1].Content)
	})
}

func TestHermesEndedAtChangeDoesNotDoubleCountRestoredCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	conn := hermesfixture.OpenState(t, root)
	_, err := conn.ExecContext(ctx, `
		INSERT INTO sessions (
			id, source, model, title, started_at, ended_at,
			input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
		) VALUES (
			's1', 'cli', 'claude-sonnet-4-6', 'Hermes chat', 1778767200, 1778767220,
			25, 50, 0.01, 'actual', 'provider'
		);
		INSERT INTO messages (session_id, role, content, timestamp) VALUES
			('s1', 'user', 'First prompt', 1778767201),
			('s1', 'assistant', 'Pinned answer', 1778767202);
	`)
	require.NoError(t, err)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentHermes: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	const sessionID = "hermes:s1"
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	msgs := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 2)
	_, err = database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
	require.NoError(t, err)

	// Rewind the pinned assistant reply to create a Trash copy, then restore it.
	_, err = conn.ExecContext(ctx, `DELETE FROM messages WHERE session_id = 's1' AND role = 'assistant'`)
	require.NoError(t, err)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1)
	n, err := database.RestoreSession(ctx, trashed[0].ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	// Change only ended_at on the live Hermes session; cumulative usage must not double-count.
	_, err = conn.ExecContext(ctx, `UPDATE sessions SET ended_at = 1778767300 WHERE id = 's1'`)
	require.NoError(t, err)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-05-01", To: "2026-05-31", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 50, daily.Totals.OutputTokens,
		"changing Hermes ended_at must not double-count restored copy cumulative usage")
	assert.Equal(t, int64(10000), daily.Totals.TotalCost.Microdollars,
		"changing Hermes ended_at must not double-count restored copy cumulative cost")
}

func TestGptmeTimezoneUpgradeExplicitTimestampPinDoesNotJump(t *testing.T) {
	origLocal := time.Local                       //nolint:forbidigo // gptme records local wall time.
	time.Local = time.FixedZone("UTC-4", -4*3600) //nolint:forbidigo // gptme records local wall time.
	t.Cleanup(func() { time.Local = origLocal })  //nolint:forbidigo // gptme records local wall time.

	ctx := t.Context()
	const sessionID = "gptme:2026-10-20-explicit-tz-pin"
	root := t.TempDir()
	path := filepath.Join(root, "2026-10-20-explicit-tz-pin", "conversation.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

	initial := `{"role":"user","content":"Check","timestamp":"2026-10-20T10:00:00Z"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T10:00:01Z"}
`
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	msgs := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 2)
	_, err := database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
	require.NoError(t, err)
	_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
	require.NoError(t, err)
	_, err = database.Writer().Exec(ctx, `DELETE FROM archive_metadata WHERE key = ?`, db.GptmeTimestampEvidenceMetadataPrefix+sessionID)
	require.NoError(t, err)

	appended := initial + `{"role":"user","content":"Check again","timestamp":"2026-10-20T14:00:00Z"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T14:00:01Z"}
`
	require.NoError(t, os.WriteFile(path, []byte(appended), 0o600))

	res := engine.ResyncAll(ctx, nil)
	require.True(t, res.ArchiveRebuilt)
	require.Empty(t, res.RebuildRefused)

	pins, err := database.ListPinnedMessages(ctx, sessionID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, 1, pins[0].Ordinal,
		"explicitly dated v261 pin at 10:00:01Z must stay at ordinal 1 instead of jumping to 14:00:01Z")
	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	assert.Empty(t, trashed)
}

func TestGptmeMixedV140AndProviderPricedRestoredCopiesDoNotDoubleCount(t *testing.T) {
	origLocal := time.Local                       //nolint:forbidigo // gptme records local wall time.
	time.Local = time.FixedZone("UTC-4", -4*3600) //nolint:forbidigo // gptme records local wall time.
	t.Cleanup(func() { time.Local = origLocal })  //nolint:forbidigo // gptme records local wall time.

	ctx := t.Context()
	const sessionID = "gptme:2026-10-20-mixed-v140-v262"
	root := t.TempDir()
	path := filepath.Join(root, "2026-10-20-mixed-v140-v262", "conversation.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

	threeTurns := `{"role":"user","content":"Q1","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"A1","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":"claude-sonnet-4-6","cost":0.01,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
{"role":"user","content":"Q2","timestamp":"2026-10-20T10:05:00.000000"}
{"role":"assistant","content":"A2","timestamp":"2026-10-20T10:05:01.000000","metadata":{"model":"claude-sonnet-4-6","cost":0.02,"cost_source":"provider","usage":{"input_tokens":60,"output_tokens":200}}}
{"role":"user","content":"Q3","timestamp":"2026-10-20T10:10:00.000000"}
{"role":"assistant","content":"A3","timestamp":"2026-10-20T10:10:01.000000","metadata":{"model":"claude-sonnet-4-6","cost":0.03,"cost_source":"provider","usage":{"input_tokens":70,"output_tokens":300}}}
`
	twoTurns := `{"role":"user","content":"Q1","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"A1","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":"claude-sonnet-4-6","cost":0.01,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
{"role":"user","content":"Q2","timestamp":"2026-10-20T10:05:00.000000"}
{"role":"assistant","content":"A2","timestamp":"2026-10-20T10:05:01.000000","metadata":{"model":"claude-sonnet-4-6","cost":0.02,"cost_source":"provider","usage":{"input_tokens":60,"output_tokens":200}}}
`
	oneTurn := `{"role":"user","content":"Q1","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"A1","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":"claude-sonnet-4-6","cost":0.01,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`
	require.NoError(t, os.WriteFile(path, []byte(threeTurns), 0o600))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	msgs := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 6)
	_, err := database.PinMessage(ctx, sessionID, msgs[5].ID, nil)
	require.NoError(t, err)
	_, err = database.PinMessage(ctx, sessionID, msgs[3].ID, nil)
	require.NoError(t, err)

	// Simulate pre-v141 message-based billing (messages.token_usage populated,
	// no usage_events, pre-v262 naive-local timestamps).
	_, err = database.Writer().Exec(ctx, `DELETE FROM usage_events WHERE session_id = ?`, sessionID)
	require.NoError(t, err)
	_, err = database.Writer().Exec(ctx, `
		UPDATE messages
		SET timestamp = CASE ordinal
				WHEN 0 THEN '2026-10-20T10:00:00Z'
				WHEN 1 THEN '2026-10-20T10:00:01Z'
				WHEN 2 THEN '2026-10-20T10:05:00Z'
				WHEN 3 THEN '2026-10-20T10:05:01Z'
				WHEN 4 THEN '2026-10-20T10:10:00Z'
				WHEN 5 THEN '2026-10-20T10:10:01Z'
			END,
			token_usage = CASE ordinal
				WHEN 1 THEN '{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":50,"output_tokens":100}'
				WHEN 3 THEN '{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":60,"output_tokens":200}'
				WHEN 5 THEN '{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":70,"output_tokens":300}'
				ELSE ''
			END,
			usage_output_tokens = CASE ordinal WHEN 1 THEN 100 WHEN 3 THEN 200 WHEN 5 THEN 300 ELSE 0 END
		WHERE session_id = ?`, sessionID)
	require.NoError(t, err)
	_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 140 WHERE id = ?`, sessionID)
	require.NoError(t, err)

	// Undo turn 3 -> v140 Trash copy A [100, 200, 300], live v262+ provider-priced [100, 200].
	require.NoError(t, os.WriteFile(path, []byte(twoTurns), 0o600))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	// Undo turn 2 -> v262+ provider-priced Trash copy B [100, 200], live [100].
	require.NoError(t, os.WriteFile(path, []byte(oneTurn), 0o600))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	liveEvs, err := database.GetUsageEvents(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, liveEvs, 1, "v262+ live session must carry provider-priced usage event")

	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 2)
	var copyA, copyB string
	for _, tr := range trashed {
		if tr.DataVersion == 140 {
			copyA = tr.ID
		} else {
			copyB = tr.ID
		}
		n, err := database.RestoreSession(ctx, tr.ID)
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
	}
	require.NotEmpty(t, copyA)
	require.NotEmpty(t, copyB)

	daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 600, daily.Totals.OutputTokens,
		"restoring mixed v140 and provider-priced copies must count 600 tokens while live is active")
	costWithLive := daily.Totals.TotalCost.Microdollars
	assert.Greater(t, costWithLive, int64(30000),
		"exact provider charges ($0.01 + $0.02) plus turn-3 catalog estimate must be preserved")
	analytics, err := database.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
		From: "2026-10-19", To: "2026-10-21", Timezone: "UTC", Model: "claude-sonnet-4-6",
	})
	require.NoError(t, err)
	assert.Equal(t, 600, analytics.TotalOutputTokens)

	// Trashing live must keep copy B's provider-priced events ($0.01 + $0.02)
	// and retain only turn 3 (300 tokens) from v140 copy A.
	require.NoError(t, database.SoftDeleteSession(ctx, sessionID))
	copyBEvs, err := database.GetUsageEvents(ctx, copyB)
	require.NoError(t, err)
	require.Len(t, copyBEvs, 2, "provider-priced v262+ copy must retain both exact-cost events when live is trashed")
	daily, err = database.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 600, daily.Totals.OutputTokens,
		"trashing live with mixed v140 and provider-priced restored copies must still count 600 tokens")
	assert.Equal(t, costWithLive, daily.Totals.TotalCost.Microdollars,
		"trashing live must preserve exact provider charges instead of falling back to v140 estimates")
	analytics, err = database.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
		From: "2026-10-19", To: "2026-10-21", Timezone: "UTC", Model: "claude-sonnet-4-6",
	})
	require.NoError(t, err)
	assert.Equal(t, 600, analytics.TotalOutputTokens)
}

func TestForgeDistinctUndatedTurnsWithIdenticalRepliesKeepUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	forgeDir := t.TempDir()
	forge := syncenv.CreateForgeDB(t, forgeDir)
	forge.SaveContext(t, "2026-05-02 10:00:00",
		forgePrompt("Run tests"),
		forgeReply("Done.", 50, 100),
	)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	msgs := syncenv.FetchMessages(t, database, forgeCompactionID)
	require.Len(t, msgs, 2)
	_, err := database.PinMessage(ctx, forgeCompactionID, msgs[1].ID, nil)
	require.NoError(t, err)

	// Replace prompt while producing an identical reply text and identical counters.
	forge.SaveContext(t, "2026-05-02 10:05:00",
		forgePrompt("Ship docs"),
		forgeReply("Done.", 50, 100),
	)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1)
	n, err := database.RestoreSession(ctx, trashed[0].ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-05-01", To: "2026-05-03", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 200, daily.Totals.OutputTokens,
		"distinct undated Forge turns with different preceding prompts must retain both replies' usage in full storage")
}

func TestUsageOnlyResyncWithMissingSourceAndNotedPinCreatesNoSpuriousTrashCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const (
		sessionID = "gptme:2026-10-20-orphaned-noted-pin"
		intactID  = "gptme:2026-10-20-intact-companion"
	)
	root := t.TempDir()
	path := filepath.Join(root, "2026-10-20-orphaned-noted-pin", "conversation.jsonl")
	intactPath := filepath.Join(root, "2026-10-20-intact-companion", "conversation.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(intactPath), 0o755))

	initial := `{"role":"user","content":"Question","timestamp":"2026-10-20T10:00:00.000000Z"}
{"role":"assistant","content":"Answer","timestamp":"2026-10-20T10:00:01.000000Z","metadata":{"model":"claude-sonnet-4-6","usage":{"input_tokens":50,"output_tokens":100}}}
`
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
	require.NoError(t, os.WriteFile(intactPath, []byte(initial), 0o600))

	dbPath := filepath.Join(t.TempDir(), "archive.db")
	fullDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
	require.NoError(t, err)
	fullEngine := sync.NewEngine(ctx, fullDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	})
	require.Equal(t, 2, fullEngine.SyncAll(ctx, nil).Synced)
	_ = intactID
	msgs := syncenv.FetchMessages(t, fullDB, sessionID)
	require.Len(t, msgs, 2)
	note := "keep me"
	_, err = fullDB.PinMessage(ctx, sessionID, msgs[1].ID, &note)
	require.NoError(t, err)
	fullEngine.Close()
	require.NoError(t, fullDB.Close())

	// Delete the source file so the session is orphaned during usage-only rebuild.
	require.NoError(t, os.Remove(path))

	usageDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = usageDB.Close() })
	usageDB.SetArchiveContent(config.ArchiveContentUsage)
	usageEngine := sync.NewEngine(ctx, usageDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	})
	t.Cleanup(usageEngine.Close)

	res := usageEngine.ResyncAll(ctx, nil)
	require.True(t, res.ArchiveRebuilt)
	require.Empty(t, res.RebuildRefused)

	pins, err := usageDB.ListPinnedMessages(ctx, sessionID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Nil(t, pins[0].Note)

	trashed, err := usageDB.ListTrashedSessions(ctx)
	require.NoError(t, err)
	assert.Empty(t, trashed, "stripping pin notes during usage-only rebuild of orphaned sessions must not create spurious Trash copies")
}

func TestCodeWhaleMalformedContentBlockPreservesArchivedHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const sessionID = "deepseek-tui:garden"
	dir := t.TempDir()

	writeCodeWhaleSession(t, dir,
		codeWhaleText("user", "Inspect logs"),
		codeWhaleText("assistant", "All green"),
	)
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	damaged := `{"metadata":{"id":"garden","title":"Garden","workspace":"/tmp/garden","model":"deepseek-chat","created_at":"2026-06-01T10:00:00Z","updated_at":"2026-06-01T10:05:00Z"},"messages":[{"role":"user","content":"Inspect logs"},{"role":"assistant","content":[{"type":"text","text":null}]}]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "garden.json"), []byte(damaged), 0o600))
	engine.SyncAll(ctx, nil)

	msgs := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 2, "sync must preserve archived CodeWhale reply when content block has null text")
	assert.Equal(t, "All green", msgs[1].Content)

	res := engine.ResyncAll(ctx, nil)
	require.True(t, res.ArchiveRebuilt)
	msgs = syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 2, "rebuild must preserve archived CodeWhale reply when content block has null text")
	assert.Equal(t, "All green", msgs[1].Content)
}

func TestForgePolicySwitchCompactionDoesNotDoubleCountRestoredCopy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		startMode config.ArchiveContent
		endMode   config.ArchiveContent
	}{
		{"full-to-usage", config.ArchiveContentFull, config.ArchiveContentUsage},
		{"usage-to-full", config.ArchiveContentUsage, config.ArchiveContentFull},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			forgeDir := t.TempDir()
			forge := syncenv.CreateForgeDB(t, forgeDir)
			forge.SaveContext(t, "2026-05-02 10:00:00",
				forgePrompt("Turn one"),
				forgeReply("Reply one", 50, 100),
				forgePrompt("Turn two"),
				forgeReply("Reply two", 10, 20),
				forgePrompt("Turn three"),
				forgeReply("Reply three", 80, 200),
			)

			dbPath := filepath.Join(t.TempDir(), "archive.db")
			db1, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			db1.SetArchiveContent(tc.startMode)
			eng1 := sync.NewEngine(ctx, db1, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
				Machine:   "local",
			})
			require.Equal(t, 1, eng1.SyncAll(ctx, nil).Synced)
			msgs := syncenv.FetchMessages(t, db1, forgeCompactionID)
			var pinTargetID int64
			for _, m := range msgs {
				if m.Role == "assistant" && m.OutputTokens == 200 {
					pinTargetID = m.ID
				}
			}
			require.NotZero(t, pinTargetID)
			_, err = db1.PinMessage(ctx, forgeCompactionID, pinTargetID, nil)
			require.NoError(t, err)

			// Rewind the pinned third reply to create a Trash copy.
			forge.SaveContext(t, "2026-05-02 10:05:00",
				forgePrompt("Turn one"),
				forgeReply("Reply one", 50, 100),
				forgePrompt("Turn two"),
				forgeReply("Reply two", 10, 20),
			)
			require.Equal(t, 1, eng1.SyncAll(ctx, nil).Synced)
			eng1.Close()
			require.NoError(t, db1.Close())

			// Switch storage policy, rebuild, and restore the rewound copy.
			db2, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			t.Cleanup(func() { _ = db2.Close() })
			db2.SetArchiveContent(tc.endMode)
			eng2 := sync.NewEngine(ctx, db2, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
				Machine:   "local",
			})
			t.Cleanup(eng2.Close)

			res := eng2.ResyncAll(ctx, nil)
			require.True(t, res.ArchiveRebuilt)
			require.Empty(t, res.RebuildRefused)

			trashed, err := db2.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1)
			n, err := db2.RestoreSession(ctx, trashed[0].ID)
			require.NoError(t, err)
			require.Equal(t, int64(1), n)

			// Compact reply 1 into a summary while retaining reply 2.
			forge.SaveContext(t, "2026-05-02 10:10:00",
				forgeSummary(forgeSummaryOne, 50, 100),
				forgePrompt("Turn two"),
				forgeReply("Reply two", 10, 20),
			)
			require.Equal(t, 1, eng2.SyncAll(ctx, nil).Synced)

			daily, err := db2.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-05-01", To: "2026-05-03", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 320, daily.Totals.OutputTokens,
				"compacting Forge after %s policy switch must keep 320 tokens (not 340)", tc.name)
		})
	}
}

func TestHermesAndAugureSuccessiveCumulativeRestoredCopiesDoNotDoubleCount(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentHermes, parser.AgentAugureDesktop} {
		t.Run(string(agent), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root := t.TempDir()
			conn := hermesfixture.OpenState(t, root)
			_, err := conn.ExecContext(ctx, `
				INSERT INTO sessions (
					id, source, model, title, started_at, ended_at,
					input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
				) VALUES (
					's1', 'cli', 'claude-sonnet-4-6', 'Chat', 1778767200, 1778767220,
					25, 50, 0.01, 'actual', 'provider'
				);
				INSERT INTO messages (session_id, role, content, timestamp) VALUES
					('s1', 'user', 'Q1', 1778767201),
					('s1', 'assistant', 'A1', 1778767202);
			`)
			require.NoError(t, err)

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{agent: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			sessionID := string(agent) + ":s1"
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			msgs := syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, msgs, 2)
			_, err = database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
			require.NoError(t, err)

			// Rewind A1 -> Trash copy 1 (50 tokens, $0.01).
			_, err = conn.ExecContext(ctx, `DELETE FROM messages WHERE session_id = 's1' AND role = 'assistant'`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			// Grow cumulative totals to 80 tokens, $0.02 and pin A2, then rewind A2 -> Trash copy 2 (80 tokens, $0.02).
			_, err = conn.ExecContext(ctx, `
				UPDATE sessions SET ended_at = 1778767260, input_tokens = 40, output_tokens = 80, actual_cost_usd = 0.02 WHERE id = 's1';
				INSERT INTO messages (session_id, role, content, timestamp) VALUES ('s1', 'assistant', 'A2', 1778767250);
			`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			msgs = syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, msgs, 2)
			_, err = database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
			require.NoError(t, err)
			_, err = conn.ExecContext(ctx, `DELETE FROM messages WHERE session_id = 's1' AND role = 'assistant'`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 2)
			for _, tr := range trashed {
				n, err := database.RestoreSession(ctx, tr.ID)
				require.NoError(t, err)
				require.Equal(t, int64(1), n)
			}

			// Trash the live session so only the two restored cumulative copies remain active.
			require.NoError(t, database.SoftDeleteSession(ctx, sessionID))

			daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-05-01", To: "2026-05-31", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 80, daily.Totals.OutputTokens,
				"successive restored %s cumulative snapshots must report 80 output tokens (not 130)", agent)
			assert.Equal(t, int64(20000), daily.Totals.TotalCost.Microdollars,
				"successive restored %s cumulative snapshots must report $0.02 (not $0.03)", agent)
		})
	}
}

func TestHermesBillingCorrectionAndLedgerBackfillDoNotDoubleCount(t *testing.T) {
	t.Parallel()
	t.Run("ledger-backfill", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		root := t.TempDir()
		conn := hermesfixture.OpenState(t, root)
		_, err := conn.ExecContext(ctx, `
			INSERT INTO sessions (
				id, source, model, title, started_at, ended_at,
				input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
			) VALUES (
				's1', 'cli', 'claude-sonnet-4-6', 'Chat', 1778767200, 1778767220,
				25, 50, 0.01, 'actual', 'provider'
			);
			INSERT INTO messages (session_id, role, content, timestamp) VALUES
				('s1', 'user', 'Q1', 1778767201),
				('s1', 'assistant', 'A1', 1778767202);
		`)
		require.NoError(t, err)

		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentHermes: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		const sessionID = "hermes:s1"
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		msgs := syncenv.FetchMessages(t, database, sessionID)
		_, err = database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
		require.NoError(t, err)

		_, err = conn.ExecContext(ctx, `DELETE FROM messages WHERE session_id = 's1' AND role = 'assistant'`)
		require.NoError(t, err)
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		trashed, err := database.ListTrashedSessions(ctx)
		require.NoError(t, err)
		require.Len(t, trashed, 1)
		n, err := database.RestoreSession(ctx, trashed[0].ID)
		require.NoError(t, err)
		require.Equal(t, int64(1), n)

		// Backfill an equivalent per-model ledger row on live.
		_, err = conn.ExecContext(ctx, `
			INSERT INTO session_model_usage (
				session_id, model, billing_provider, billing_base_url, billing_mode, task,
				input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
			) VALUES (
				's1', 'claude-sonnet-4-6', 'anthropic', '', '', '',
				25, 50, 0.01, 'actual', 'provider'
			);
			UPDATE sessions SET ended_at = 1778767250 WHERE id = 's1';
		`)
		require.NoError(t, err)
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		liveEvents, err := database.GetUsageEvents(ctx, sessionID)
		require.NoError(t, err)
		require.Len(t, liveEvents, 1, "live session must contain the single backfilled ledger event")
		assert.Equal(t, "claude-sonnet-4-6", liveEvents[0].Model)
		assert.Equal(t, 50, liveEvents[0].OutputTokens)
		assert.True(t, strings.HasPrefix(liveEvents[0].DedupKey, "ledger:"), "expected ledger dedup key, got %q", liveEvents[0].DedupKey)

		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-05-01", To: "2026-05-31", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 50, daily.Totals.OutputTokens)
		assert.Equal(t, int64(10000), daily.Totals.TotalCost.Microdollars)
	})

	t.Run("downward-cost-correction", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		root := t.TempDir()
		conn := hermesfixture.OpenState(t, root)
		_, err := conn.ExecContext(ctx, `
			INSERT INTO sessions (
				id, source, model, title, started_at, ended_at,
				input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
			) VALUES (
				's2', 'cli', 'claude-sonnet-4-6', 'Chat', 1778767200, 1778767220,
				25, 50, 0.01, 'actual', 'provider'
			);
			INSERT INTO messages (session_id, role, content, timestamp) VALUES
				('s2', 'user', 'Q1', 1778767201),
				('s2', 'assistant', 'A1', 1778767202);
		`)
		require.NoError(t, err)

		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentHermes: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		const sessionID = "hermes:s2"
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		msgs := syncenv.FetchMessages(t, database, sessionID)
		_, err = database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
		require.NoError(t, err)

		_, err = conn.ExecContext(ctx, `DELETE FROM messages WHERE session_id = 's2' AND role = 'assistant'`)
		require.NoError(t, err)
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		trashed, err := database.ListTrashedSessions(ctx)
		require.NoError(t, err)
		require.Len(t, trashed, 1)
		n, err := database.RestoreSession(ctx, trashed[0].ID)
		require.NoError(t, err)
		require.Equal(t, int64(1), n)

		// Lower live summary cost from $0.01 to $0.008 on the same 50-token total.
		_, err = conn.ExecContext(ctx, `UPDATE sessions SET actual_cost_usd = 0.008, ended_at = 1778767250 WHERE id = 's2'`)
		require.NoError(t, err)
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-05-01", To: "2026-05-31", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 50, daily.Totals.OutputTokens)
		assert.Equal(t, int64(8000), daily.Totals.TotalCost.Microdollars)
	})
}

func TestGptmeExplicitTimezoneUpgradeReplaceAndUTCPlusUndo(t *testing.T) {
	t.Run("utc-minus-4-replace-explicit-10Z-with-14Z", func(t *testing.T) {
		origLocal := time.Local                       //nolint:forbidigo // gptme records local wall time.
		time.Local = time.FixedZone("UTC-4", -4*3600) //nolint:forbidigo // gptme records local wall time.
		t.Cleanup(func() { time.Local = origLocal })  //nolint:forbidigo // gptme records local wall time.

		ctx := t.Context()
		const sessionID = "gptme:2026-10-20-explicit-replace"
		root := t.TempDir()
		path := filepath.Join(root, "2026-10-20-explicit-replace", "conversation.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

		initial := `{"role":"user","content":"Check","timestamp":"2026-10-20T10:00:00Z"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T10:00:01Z","metadata":{"model":"claude-sonnet-4-6","cost":0.01,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`
		require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		msgs := syncenv.FetchMessages(t, database, sessionID)
		require.Len(t, msgs, 2)
		_, err := database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
		require.NoError(t, err)
		_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
		require.NoError(t, err)

		// Replace explicit 10:00:01Z reply with a distinct explicit 14:00:01Z reply (identical text + usage).
		replaced := `{"role":"user","content":"Check","timestamp":"2026-10-20T14:00:00Z"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T14:00:01Z","metadata":{"model":"claude-sonnet-4-6","cost":0.01,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`
		require.NoError(t, os.WriteFile(path, []byte(replaced), 0o600))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		livePins, err := database.ListPinnedMessages(ctx, sessionID, "")
		require.NoError(t, err)
		assert.Empty(t, livePins, "explicitly dated 10:00:01Z pin must not transfer to explicit 14:00:01Z replacement")

		trashed, err := database.ListTrashedSessions(ctx)
		require.NoError(t, err)
		require.Len(t, trashed, 1)
		n, err := database.RestoreSession(ctx, trashed[0].ID)
		require.NoError(t, err)
		require.Equal(t, int64(1), n)

		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 200, daily.Totals.OutputTokens,
			"explicitly dated 10:00:01Z and 14:00:01Z replies are distinct turns and must count 200 tokens")
		assert.Equal(t, int64(20000), daily.Totals.TotalCost.Microdollars)
	})

	t.Run("utc-plus-4-undo-explicit-14Z-preserves-trash", func(t *testing.T) {
		origLocal := time.Local                      //nolint:forbidigo // gptme records local wall time.
		time.Local = time.FixedZone("UTC+4", 4*3600) //nolint:forbidigo // gptme records local wall time.
		t.Cleanup(func() { time.Local = origLocal }) //nolint:forbidigo // gptme records local wall time.

		ctx := t.Context()
		const sessionID = "gptme:2026-10-20-explicit-utc-plus"
		root := t.TempDir()
		path := filepath.Join(root, "2026-10-20-explicit-utc-plus", "conversation.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

		twoTurns := `{"role":"user","content":"Check 1","timestamp":"2026-10-20T10:00:00Z"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T10:00:01Z"}
{"role":"user","content":"Check 2","timestamp":"2026-10-20T14:00:00Z"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T14:00:01Z"}
`
		oneTurn := `{"role":"user","content":"Check 1","timestamp":"2026-10-20T10:00:00Z"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T10:00:01Z"}
`
		require.NoError(t, os.WriteFile(path, []byte(twoTurns), 0o600))

		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		msgs := syncenv.FetchMessages(t, database, sessionID)
		require.Len(t, msgs, 4)
		_, err := database.PinMessage(ctx, sessionID, msgs[3].ID, nil)
		require.NoError(t, err)
		_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(path, []byte(oneTurn), 0o600))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		livePins, err := database.ListPinnedMessages(ctx, sessionID, "")
		require.NoError(t, err)
		assert.Empty(t, livePins, "undone explicit 14:00:01Z pin in UTC+4 must not move onto explicit 10:00:01Z reply")
		trashed, err := database.ListTrashedSessions(ctx)
		require.NoError(t, err)
		require.Len(t, trashed, 1, "undone explicit 14:00:01Z pin in UTC+4 must be preserved in Trash")
	})
}

func TestOpenCodePreV100AndNewerRestoredCopiesDoNotDoubleCount(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	oc := syncenv.CreateOpenCodeLikeDB(t, filepath.Join(root, "opencode.db"), "opencode")
	const (
		rawID     = "ses_opencode_prev100"
		sessionID = "opencode:" + rawID
	)
	oc.AddProject(t, "prj_1", "/repos/demo")
	oc.AddSession(t, rawID, "prj_1", 1735732800000, 1735732900000)
	insertAssistant := func(msgID, text string, ts int64, input, output, reasoning int) {
		t.Helper()
		oc.MustExec(t, "insert message",
			`INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES (?, ?, ?, ?, ?)`,
			msgID, rawID,
			fmt.Sprintf(`{"role":"assistant","providerID":"anthropic","modelID":"claude-sonnet-4-6","tokens":{"input":%d,"output":%d,"reasoning":%d}}`, input, output, reasoning),
			ts, ts)
		oc.MustExec(t, "insert part",
			`INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES (?, ?, ?, ?, ?, ?)`,
			"prt_"+msgID, rawID, msgID, fmt.Sprintf(`{"type":"text","text":%q}`, text), ts, ts)
	}
	insertUser := func(msgID, text string, ts int64) {
		t.Helper()
		oc.MustExec(t, "insert user",
			`INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES (?, ?, ?, ?, ?)`,
			msgID, rawID, `{"role":"user"}`, ts, ts)
		oc.MustExec(t, "insert part",
			`INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES (?, ?, ?, ?, ?, ?)`,
			"prt_"+msgID, rawID, msgID, fmt.Sprintf(`{"type":"text","text":%q}`, text), ts, ts)
	}
	insertUser("msg_u1", "Q1", 1735732800000)
	insertAssistant("msg_a1", "A1", 1735732810000, 50, 100, 20)
	insertUser("msg_u2", "Q2", 1735732820000)
	insertAssistant("msg_a2", "A2", 1735732830000, 60, 200, 30)
	insertUser("msg_u3", "Q3", 1735732840000)
	insertAssistant("msg_a3", "A3", 1735732850000, 70, 300, 40)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	msgs := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 6)
	_, err := database.PinMessage(ctx, sessionID, msgs[5].ID, nil)
	require.NoError(t, err)
	_, err = database.PinMessage(ctx, sessionID, msgs[3].ID, nil)
	require.NoError(t, err)

	// Downgrade stored live session to simulate a pre-v100 archive (no source_uuid, no reasoning_tokens).
	_, err = database.Writer().Exec(ctx, `
		UPDATE messages
		SET source_uuid = '',
			token_usage = CASE ordinal
				WHEN 1 THEN '{"input_tokens":50,"output_tokens":100}'
				WHEN 3 THEN '{"input_tokens":60,"output_tokens":200}'
				WHEN 5 THEN '{"input_tokens":70,"output_tokens":300}'
				ELSE ''
			END
		WHERE session_id = ?`, sessionID)
	require.NoError(t, err)
	_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 99 WHERE id = ?`, sessionID)
	require.NoError(t, err)

	// Undo turn 3 -> creates pre-v100 Trash copy A [100, 200, 300]; live is now v100+ [100, 200].
	oc.MustExec(t, "del t3 parts", `DELETE FROM part WHERE message_id IN ('msg_u3', 'msg_a3')`)
	oc.MustExec(t, "del t3 msgs", `DELETE FROM message WHERE id IN ('msg_u3', 'msg_a3')`)
	oc.MustExec(t, "bump 1", `UPDATE session SET time_updated = 1735732950000 WHERE id = ?`, rawID)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	// Undo turn 2 -> creates v100+ Trash copy B [100, 200]; live is [100].
	oc.MustExec(t, "del t2 parts", `DELETE FROM part WHERE message_id IN ('msg_u2', 'msg_a2')`)
	oc.MustExec(t, "del t2 msgs", `DELETE FROM message WHERE id IN ('msg_u2', 'msg_a2')`)
	oc.MustExec(t, "bump 2", `UPDATE session SET time_updated = 1735732990000 WHERE id = ?`, rawID)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 2)
	for _, tr := range trashed {
		n, err := database.RestoreSession(ctx, tr.ID)
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
	}

	require.NoError(t, database.SoftDeleteSession(ctx, sessionID))
	daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2024-12-31", To: "2025-01-03", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 600, daily.Totals.OutputTokens,
		"mixed pre-v100 and newer OpenCode restored copies must count 600 output tokens without double-counting")
}

func TestCodeWhaleUnknownBlockTypePreservesArchivedHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const sessionID = "deepseek-tui:garden"
	dir := t.TempDir()

	writeCodeWhaleSession(t, dir,
		codeWhaleText("user", "Inspect logs"),
		codeWhaleText("assistant", "All green"),
	)
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	damaged := `{"metadata":{"id":"garden","title":"Garden","workspace":"/tmp/garden","model":"deepseek-chat","created_at":"2026-06-01T10:00:00Z","updated_at":"2026-06-01T10:05:00Z"},"messages":[{"role":"user","content":"Inspect logs"},{"role":"assistant","content":[{"type":"corrupt","text":"Damaged replacement"}]}]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "garden.json"), []byte(damaged), 0o600))
	engine.SyncAll(ctx, nil)

	msgs := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 2, "ordinary sync must preserve archived CodeWhale reply on unknown block type")
	assert.Equal(t, "All green", msgs[1].Content)

	res := engine.ResyncAll(ctx, nil)
	require.True(t, res.ArchiveRebuilt)
	msgs = syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 2, "rebuild must preserve archived CodeWhale reply on unknown block type")
	assert.Equal(t, "All green", msgs[1].Content)
}

func TestForgeUsageOnlyEditWithIdenticalTokensDoesNotTransferPin(t *testing.T) {
	t.Parallel()
	for _, resync := range []bool{false, true} {
		name := "sync"
		if resync {
			name = "resync"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			forgeDir := t.TempDir()
			forge := syncenv.CreateForgeDB(t, forgeDir)
			forge.SaveContext(t, "2026-05-02 10:00:00",
				forgeSummary(forgeSummaryOne, 50, 100),
				forgePrompt("Run tests"),
				forgeReply("All passed.", 10, 20),
			)

			database := dbtest.OpenTestDB(t)
			database.SetArchiveContent(config.ArchiveContentUsage)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			msgs := syncenv.FetchMessages(t, database, forgeCompactionID)
			var pinTargetID int64
			for _, m := range msgs {
				if m.Role == "assistant" && m.OutputTokens == 20 {
					pinTargetID = m.ID
				}
			}
			require.NotZero(t, pinTargetID)
			_, err := database.PinMessage(ctx, forgeCompactionID, pinTargetID, nil)
			require.NoError(t, err)

			// Replace the prompt and reply after the same summary with unrelated text
			// but identical model and token counts.
			forge.SaveContext(t, "2026-05-02 10:05:00",
				forgeSummary(forgeSummaryOne, 50, 100),
				forgePrompt("Deploy"),
				forgeReply("Shipped.", 10, 20),
			)
			if resync {
				res := engine.ResyncAll(ctx, nil)
				require.True(t, res.ArchiveRebuilt)
				require.Empty(t, res.RebuildRefused)
			} else {
				require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			}

			livePins, err := database.ListPinnedMessages(ctx, forgeCompactionID, "")
			require.NoError(t, err)
			assert.Empty(t, livePins, "replacing a pinned Forge reply with identical token counts must not transfer the pin")

			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1, "original pinned Forge session must be preserved in Trash")
			trashedPins, err := database.ListPinnedMessages(ctx, trashed[0].ID, "")
			require.NoError(t, err)
			require.Len(t, trashedPins, 1)
		})
	}
}

func TestForgeCompactBeforePolicySwitchPreservesUsageAndSurvivingPin(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		startMode config.ArchiveContent
		endMode   config.ArchiveContent
	}{
		{"full-to-usage", config.ArchiveContentFull, config.ArchiveContentUsage},
		{"usage-to-full", config.ArchiveContentUsage, config.ArchiveContentFull},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			forgeDir := t.TempDir()
			forge := syncenv.CreateForgeDB(t, forgeDir)
			forge.SaveContext(t, "2026-05-02 10:00:00",
				forgePrompt("Turn one"),
				forgeReply("Reply one", 50, 100),
				forgePrompt("Turn two"),
				forgeReply("Reply two", 10, 20),
				forgePrompt("Turn three"),
				forgeReply("Reply three", 80, 200),
			)

			dbPath := filepath.Join(t.TempDir(), "archive.db")
			db1, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			db1.SetArchiveContent(tc.startMode)
			eng1 := sync.NewEngine(ctx, db1, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
				Machine:   "local",
			})
			require.Equal(t, 1, eng1.SyncAll(ctx, nil).Synced)
			msgs := syncenv.FetchMessages(t, db1, forgeCompactionID)
			var pinTargetID int64
			for _, m := range msgs {
				if m.Role == "assistant" && m.OutputTokens == 200 {
					pinTargetID = m.ID
				}
			}
			require.NotZero(t, pinTargetID)
			_, err = db1.PinMessage(ctx, forgeCompactionID, pinTargetID, nil)
			require.NoError(t, err)

			// Rewind the pinned third reply to create a Trash copy.
			forge.SaveContext(t, "2026-05-02 10:05:00",
				forgePrompt("Turn one"),
				forgeReply("Reply one", 50, 100),
				forgePrompt("Turn two"),
				forgeReply("Reply two", 10, 20),
			)
			require.Equal(t, 1, eng1.SyncAll(ctx, nil).Synced)

			// Compact the first reply while retaining the second BEFORE switching policy.
			forge.SaveContext(t, "2026-05-02 10:10:00",
				forgeSummary(forgeSummaryOne, 50, 100),
				forgePrompt("Turn two"),
				forgeReply("Reply two", 10, 20),
			)
			require.Equal(t, 1, eng1.SyncAll(ctx, nil).Synced)
			eng1.Close()
			require.NoError(t, db1.Close())

			// Switch storage policy, rebuild, and restore the rewound copy.
			db2, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			t.Cleanup(func() { _ = db2.Close() })
			db2.SetArchiveContent(tc.endMode)
			eng2 := sync.NewEngine(ctx, db2, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
				Machine:   "local",
			})
			t.Cleanup(eng2.Close)

			res := eng2.ResyncAll(ctx, nil)
			require.True(t, res.ArchiveRebuilt)
			require.Empty(t, res.RebuildRefused)

			trashed, err := db2.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1)
			n, err := db2.RestoreSession(ctx, trashed[0].ID)
			require.NoError(t, err)
			require.Equal(t, int64(1), n)

			daily, err := db2.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-05-01", To: "2026-05-03", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 320, daily.Totals.OutputTokens,
				"compacting Forge before %s policy switch must keep 320 tokens", tc.name)
		})
	}

	t.Run("usage-to-full-surviving-post-compaction-pin", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		forgeDir := t.TempDir()
		forge := syncenv.CreateForgeDB(t, forgeDir)
		forge.SaveContext(t, "2026-05-02 10:00:00",
			forgePrompt("Turn one"),
			forgeReply("Reply one", 50, 100),
			forgePrompt("Turn two"),
			forgeReply("Reply two", 10, 20),
		)

		dbPath := filepath.Join(t.TempDir(), "archive.db")
		db1, err := archivedb.Wrap(db.Open(ctx, dbPath))
		require.NoError(t, err)
		db1.SetArchiveContent(config.ArchiveContentUsage)
		eng1 := sync.NewEngine(ctx, db1, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
			Machine:   "local",
		})
		require.Equal(t, 1, eng1.SyncAll(ctx, nil).Synced)

		// Compact turn one while retaining turn two, then pin retained turn two.
		forge.SaveContext(t, "2026-05-02 10:05:00",
			forgeSummary(forgeSummaryOne, 50, 100),
			forgePrompt("Turn two"),
			forgeReply("Reply two", 10, 20),
		)
		require.Equal(t, 1, eng1.SyncAll(ctx, nil).Synced)
		msgs := syncenv.FetchMessages(t, db1, forgeCompactionID)
		var retainedID int64
		for _, m := range msgs {
			if m.Role == "assistant" && m.OutputTokens == 20 {
				retainedID = m.ID
			}
		}
		require.NotZero(t, retainedID)
		_, err = db1.PinMessage(ctx, forgeCompactionID, retainedID, nil)
		require.NoError(t, err)
		eng1.Close()
		require.NoError(t, db1.Close())

		// Switch usage-only -> full and rebuild: surviving pin must stay on live Reply two.
		db2, err := archivedb.Wrap(db.Open(ctx, dbPath))
		require.NoError(t, err)
		t.Cleanup(func() { _ = db2.Close() })
		db2.SetArchiveContent(config.ArchiveContentFull)
		eng2 := sync.NewEngine(ctx, db2, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
			Machine:   "local",
		})
		t.Cleanup(eng2.Close)

		res := eng2.ResyncAll(ctx, nil)
		require.True(t, res.ArchiveRebuilt)
		require.Empty(t, res.RebuildRefused)

		livePins, err := db2.ListPinnedMessages(ctx, forgeCompactionID, "")
		require.NoError(t, err)
		require.Len(t, livePins, 1, "surviving post-compaction Forge pin must remain on live session after usage-only -> full rebuild")
		fullMsgs := syncenv.FetchMessages(t, db2, forgeCompactionID)
		require.Less(t, livePins[0].Ordinal, len(fullMsgs))
		assert.Equal(t, "Reply two", fullMsgs[livePins[0].Ordinal].Content)
		trashed, err := db2.ListTrashedSessions(ctx)
		require.NoError(t, err)
		assert.Empty(t, trashed)
	})
}

func TestHermesAndAugureMultiModelLedgerBackfillAndBackgroundTasks(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentHermes, parser.AgentAugureDesktop} {
		t.Run(string(agent)+"/multi-model-ledger-backfill", func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root := t.TempDir()
			conn := hermesfixture.OpenState(t, root)
			_, err := conn.ExecContext(ctx, `
				INSERT INTO sessions (
					id, source, model, title, started_at, ended_at,
					input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
				) VALUES (
					's1', 'cli', 'claude-sonnet-4-6', 'Chat', 1778767200, 1778767220,
					25, 50, 0.01, 'actual', 'provider'
				);
				INSERT INTO messages (session_id, role, content, timestamp) VALUES
					('s1', 'user', 'Q1', 1778767201),
					('s1', 'assistant', 'A1', 1778767202);
			`)
			require.NoError(t, err)

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{agent: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			sessionID := string(agent) + ":s1"
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			msgs := syncenv.FetchMessages(t, database, sessionID)
			_, err = database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
			require.NoError(t, err)

			_, err = conn.ExecContext(ctx, `DELETE FROM messages WHERE session_id = 's1' AND role = 'assistant'`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1)
			n, err := database.RestoreSession(ctx, trashed[0].ID)
			require.NoError(t, err)
			require.Equal(t, int64(1), n)

			// Backfill primary ledger rows across two models (foreground + voice_chat)
			// totaling the exact 25/50 tokens and $0.010 from the session summary.
			_, err = conn.ExecContext(ctx, `
				INSERT INTO session_model_usage (
					session_id, model, billing_provider, billing_base_url, billing_mode, task,
					input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
				) VALUES
					('s1', 'claude-sonnet-4-6', 'anthropic', 'https://api.example.test:443', 'api', '',
						10, 20, 0.004, 'actual', 'provider'),
					('s1', 'gpt-5.4', 'openai', 'https://api.example.test:443', 'api', 'voice_chat',
						15, 30, 0.006, 'actual', 'provider');
				UPDATE sessions SET ended_at = 1778767250 WHERE id = 's1';
			`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			liveEvents, err := database.GetUsageEvents(ctx, sessionID)
			require.NoError(t, err)
			byModel := make(map[string]int, len(liveEvents))
			for _, ev := range liveEvents {
				assert.True(t, strings.HasPrefix(ev.DedupKey, "ledger:"), "expected ledger dedup key, got %q", ev.DedupKey)
				byModel[ev.Model] += ev.OutputTokens
			}
			assert.Equal(t, map[string]int{
				"claude-sonnet-4-6": 20,
				"gpt-5.4":           30,
			}, byModel, "live session on %s must carry both per-model ledger events", agent)

			daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-05-01", To: "2026-05-31", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 50, daily.Totals.OutputTokens,
				"multi-model primary ledger backfill on %s must report 50 tokens (not 100)", agent)
			assert.Equal(t, int64(10000), daily.Totals.TotalCost.Microdollars,
				"multi-model primary ledger backfill on %s must report $0.010 (not $0.020)", agent)
		})
	}

	t.Run("background-task-preserved-against-summary", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		root := t.TempDir()
		conn := hermesfixture.OpenState(t, root)
		_, err := conn.ExecContext(ctx, `
			INSERT INTO sessions (
				id, source, model, title, started_at, ended_at,
				input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
			) VALUES (
				's-bg', 'cli', 'claude-sonnet-4-6', 'Chat', 1778767200, 1778767220,
				50, 100, 0.02, 'actual', 'provider'
			);
			INSERT INTO session_model_usage (
				session_id, model, billing_provider, billing_base_url, billing_mode, task,
				input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
			) VALUES (
				's-bg', 'claude-sonnet-4-6', 'anthropic', '', '', 'background_review',
				5, 10, 0.002, 'actual', 'provider'
			);
			INSERT INTO messages (session_id, role, content, timestamp) VALUES
				('s-bg', 'user', 'Q1', 1778767201),
				('s-bg', 'assistant', 'A1', 1778767202);
		`)
		require.NoError(t, err)

		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentHermes: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		const sessionID = "hermes:s-bg"
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		msgs := syncenv.FetchMessages(t, database, sessionID)
		_, err = database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
		require.NoError(t, err)

		// Remove the background ledger row and rewind the reply; live retains the unchanged 100-token summary.
		_, err = conn.ExecContext(ctx, `
			DELETE FROM session_model_usage WHERE session_id = 's-bg';
			DELETE FROM messages WHERE session_id = 's-bg' AND role = 'assistant';
			UPDATE sessions SET ended_at = 1778767250 WHERE id = 's-bg';
		`)
		require.NoError(t, err)
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		trashed, err := database.ListTrashedSessions(ctx)
		require.NoError(t, err)
		require.Len(t, trashed, 1)
		n, err := database.RestoreSession(ctx, trashed[0].ID)
		require.NoError(t, err)
		require.Equal(t, int64(1), n)

		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-05-01", To: "2026-05-31", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 110, daily.Totals.OutputTokens,
			"unchanged 100-token summary must not suppress restored 10-token background_review task")
		assert.Equal(t, int64(22000), daily.Totals.TotalCost.Microdollars)
	})

	t.Run("background-task-excluded-from-primary-coverage", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		root := t.TempDir()
		conn := hermesfixture.OpenState(t, root)
		_, err := conn.ExecContext(ctx, `
			INSERT INTO sessions (
				id, source, model, title, started_at, ended_at,
				input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
			) VALUES (
				's-bg-exc', 'cli', 'claude-sonnet-4-6', 'Chat', 1778767200, 1778767220,
				50, 100, 0.02, 'actual', 'provider'
			);
			INSERT INTO messages (session_id, role, content, timestamp) VALUES
				('s-bg-exc', 'user', 'Q1', 1778767201),
				('s-bg-exc', 'assistant', 'A1', 1778767202);
		`)
		require.NoError(t, err)

		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentHermes: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		const sessionID = "hermes:s-bg-exc"
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		msgs := syncenv.FetchMessages(t, database, sessionID)
		_, err = database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
		require.NoError(t, err)

		// Rewind so Trash copy 1 holds the 100-token summary; live then holds
		// 60 primary + 40 background_review (session total lowered to 60).
		_, err = conn.ExecContext(ctx, `
			DELETE FROM messages WHERE session_id = 's-bg-exc' AND role = 'assistant';
			UPDATE sessions SET ended_at = 1778767250, input_tokens = 30, output_tokens = 60, actual_cost_usd = 0.012 WHERE id = 's-bg-exc';
			INSERT INTO session_model_usage (
				session_id, model, billing_provider, billing_base_url, billing_mode, task,
				input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
			) VALUES
				('s-bg-exc', 'claude-sonnet-4-6', 'anthropic', '', '', '',
					30, 60, 0.012, 'actual', 'provider'),
				('s-bg-exc', 'gpt-5.4', 'openai', '', '', 'background_review',
					20, 40, 0.008, 'actual', 'provider');
		`)
		require.NoError(t, err)
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		// Add A2, pin and rewind it so Trash copy 2 holds 60 primary + 40 background_review.
		_, err = conn.ExecContext(ctx, `
			INSERT INTO messages (session_id, role, content, timestamp) VALUES
				('s-bg-exc', 'assistant', 'A2', 1778767260);
			UPDATE sessions SET ended_at = 1778767270 WHERE id = 's-bg-exc';
		`)
		require.NoError(t, err)
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		msgs = syncenv.FetchMessages(t, database, sessionID)
		require.Len(t, msgs, 2)
		_, err = database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, `DELETE FROM messages WHERE session_id = 's-bg-exc' AND role = 'assistant'`)
		require.NoError(t, err)
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		trashed, err := database.ListTrashedSessions(ctx)
		require.NoError(t, err)
		require.Len(t, trashed, 2)
		for _, tr := range trashed {
			n, err := database.RestoreSession(ctx, tr.ID)
			require.NoError(t, err)
			require.Equal(t, int64(1), n)
		}

		// While live is active, live's corrected 60 primary + 40 background_review = 100 is authoritative.
		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-05-01", To: "2026-05-31", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 100, daily.Totals.OutputTokens,
			"active live must be authoritative without double-counting restored copies")

		// Trash live so only Copy 1 (100 primary) and Copy 2 (60 primary + 40 background_review) remain.
		// Because background_review is excluded from primary totals, Copy 1 (100) wins primary over Copy 2 (60)
		// while Copy 2 keeps its independent 40 background_review tokens -> 140 total (not 100).
		require.NoError(t, database.SoftDeleteSession(ctx, sessionID))
		daily, err = database.GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-05-01", To: "2026-05-31", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 140, daily.Totals.OutputTokens,
			"background_review ledger tokens must not count toward primary coverage across restored copies (100 primary + 40 background = 140)")
	})
}

func TestGptmeUTCPlus4AppendKeepsPinOnOriginalReply(t *testing.T) {
	origLocal := time.Local                      //nolint:forbidigo // gptme records local wall time.
	time.Local = time.FixedZone("UTC+4", 4*3600) //nolint:forbidigo // gptme records local wall time.
	t.Cleanup(func() { time.Local = origLocal }) //nolint:forbidigo // gptme records local wall time.

	for _, resync := range []bool{false, true} {
		name := "sync"
		if resync {
			name = "resync"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			const sessionID = "gptme:2026-10-20-utc-plus-4-append"
			root := t.TempDir()
			path := filepath.Join(root, "2026-10-20-utc-plus-4-append", "conversation.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

			initial := `{"role":"user","content":"Check 1","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"Done.","timestamp":"2026-10-20T10:00:01.000000"}
`
			appended := initial + `{"role":"user","content":"Check 2","timestamp":"2026-10-20T14:00:00.000000"}
{"role":"assistant","content":"Done.","timestamp":"2026-10-20T14:00:01.000000"}
`
			require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			msgs := syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, msgs, 2)
			_, err := database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
			require.NoError(t, err)

			// Simulate v261 stored archive where naive 10:00:01 was stored as 10:00:01Z.
			_, err = database.Writer().Exec(ctx, `
				UPDATE messages SET timestamp = CASE ordinal
					WHEN 0 THEN '2026-10-20T10:00:00Z'
					WHEN 1 THEN '2026-10-20T10:00:01Z'
				END WHERE session_id = ?`, sessionID)
			require.NoError(t, err)
			_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
			require.NoError(t, err)

			require.NoError(t, os.WriteFile(path, []byte(appended), 0o600))
			if resync {
				res := engine.ResyncAll(ctx, nil)
				require.True(t, res.ArchiveRebuilt)
				require.Empty(t, res.RebuildRefused)
			} else {
				require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			}

			livePins, err := database.ListPinnedMessages(ctx, sessionID, "")
			require.NoError(t, err)
			require.Len(t, livePins, 1)
			assert.Equal(t, 1, livePins[0].Ordinal,
				"UTC+4 naive upgrade with appended 14:00:01 reply must keep pin on ordinal 1 (not move to ordinal 3)")
			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			assert.Empty(t, trashed)
		})
	}
}

func TestGptmeExplicitTimezoneDeletedSourceRestorePreservesDistinctUsage(t *testing.T) {
	origLocal := time.Local                       //nolint:forbidigo // gptme records local wall time.
	time.Local = time.FixedZone("UTC-4", -4*3600) //nolint:forbidigo // gptme records local wall time.
	t.Cleanup(func() { time.Local = origLocal })  //nolint:forbidigo // gptme records local wall time.

	ctx := t.Context()
	const sessionID = "gptme:2026-10-20-explicit-deleted-src"
	root := t.TempDir()
	path := filepath.Join(root, "2026-10-20-explicit-deleted-src", "conversation.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

	initial := `{"role":"user","content":"Check","timestamp":"2026-10-20T10:00:00Z"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T10:00:01Z","metadata":{"model":"claude-sonnet-4-6","cost":0.01,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`
	replaced := `{"role":"user","content":"Check","timestamp":"2026-10-20T14:00:00Z"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T14:00:01Z","metadata":{"model":"claude-sonnet-4-6","cost":0.01,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	msgs := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 2)
	_, err := database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
	require.NoError(t, err)
	_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
	require.NoError(t, err)
	_, err = database.Writer().Exec(ctx, `DELETE FROM archive_metadata WHERE key = ?`, db.GptmeTimestampEvidenceMetadataPrefix+sessionID)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(path, []byte(replaced), 0o600))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	// Delete the source file before restoring the trashed v261 copy.
	require.NoError(t, os.Remove(path))

	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1)
	n, err := database.RestoreSession(ctx, trashed[0].ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 200, daily.Totals.OutputTokens,
		"persisted gptme timestamp evidence must prevent explicit 10:00Z/14:00Z collapse after source deletion")
	assert.Equal(t, int64(20000), daily.Totals.TotalCost.Microdollars)
}

func TestOpenCodePreV105AndPreV179ReasoningRestoreDoesNotDoubleCount(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		seedDV       int
		includeTotal bool
		wantOutput   int
	}{
		{"v104-included-reasoning", 104, false, 700},
		{"v99-excluded-reasoning-with-total", 99, true, 740},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root := t.TempDir()
			oc := syncenv.CreateOpenCodeLikeDB(t, filepath.Join(root, "opencode.db"), "opencode")
			rawID := "ses_" + tc.name
			sessionID := "opencode:" + rawID
			oc.AddProject(t, "prj_1", "/repos/demo")
			oc.AddSession(t, rawID, "prj_1", 1735732800000, 1735732900000)

			insertAssistant := func(msgID, text string, ts int64, input, output, reasoning int) {
				t.Helper()
				tokJSON := fmt.Sprintf(`{"input":%d,"output":%d,"reasoning":%d}`, input, output, reasoning)
				if tc.includeTotal && reasoning > 0 {
					tokJSON = fmt.Sprintf(`{"input":%d,"output":%d,"reasoning":%d,"total":%d}`, input, output, reasoning, input+output+reasoning)
				}
				oc.MustExec(t, "insert message",
					`INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES (?, ?, ?, ?, ?)`,
					msgID, rawID,
					fmt.Sprintf(`{"role":"assistant","providerID":"anthropic","modelID":"claude-sonnet-4-6","tokens":%s}`, tokJSON),
					ts, ts)
				oc.MustExec(t, "insert part",
					`INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES (?, ?, ?, ?, ?, ?)`,
					"prt_"+msgID, rawID, msgID, fmt.Sprintf(`{"type":"text","text":%q}`, text), ts, ts)
			}
			insertUser := func(msgID, text string, ts int64) {
				t.Helper()
				oc.MustExec(t, "insert user",
					`INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES (?, ?, ?, ?, ?)`,
					msgID, rawID, `{"role":"user"}`, ts, ts)
				oc.MustExec(t, "insert part",
					`INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES (?, ?, ?, ?, ?, ?)`,
					"prt_"+msgID, rawID, msgID, fmt.Sprintf(`{"type":"text","text":%q}`, text), ts, ts)
			}
			insertUser("msg_u1", "Q1", 1735732800000)
			insertAssistant("msg_a1", "A1", 1735732810000, 50, 100, 20)
			insertUser("msg_u2", "Q2", 1735732820000)
			insertAssistant("msg_a2", "A2", 1735732830000, 60, 200, 20)

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			msgs := syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, msgs, 4)
			_, err := database.PinMessage(ctx, sessionID, msgs[3].ID, nil)
			require.NoError(t, err)

			// Downgrade stored live session to pre-v105 / pre-v179 shape:
			// no source_uuid, no reasoning_tokens, and pre-v179 output_tokens (100, 200).
			_, err = database.Writer().Exec(ctx, `
				UPDATE messages
				SET source_uuid = '',
					output_tokens = CASE ordinal WHEN 1 THEN 100 WHEN 3 THEN 200 ELSE 0 END,
					usage_output_tokens = CASE ordinal WHEN 1 THEN 100 WHEN 3 THEN 200 ELSE 0 END,
					token_usage = CASE ordinal
						WHEN 1 THEN '{"input_tokens":50,"output_tokens":100}'
						WHEN 3 THEN '{"input_tokens":60,"output_tokens":200}'
						ELSE ''
					END
				WHERE session_id = ?`, sessionID)
			require.NoError(t, err)
			_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = ?, total_output_tokens = 300 WHERE id = ?`, tc.seedDV, sessionID)
			require.NoError(t, err)

			// Replace the pinned second reply with a 400-token (+20 reasoning) reply.
			oc.MustExec(t, "del t2 parts", `DELETE FROM part WHERE message_id = 'msg_a2'`)
			oc.MustExec(t, "del t2 msg", `DELETE FROM message WHERE id = 'msg_a2'`)
			insertAssistant("msg_a2_new", "A2 revised", 1735732860000, 70, 400, 20)
			oc.MustExec(t, "bump", `UPDATE session SET time_updated = 1735732950000 WHERE id = ?`, rawID)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1)
			n, err := database.RestoreSession(ctx, trashed[0].ID)
			require.NoError(t, err)
			require.Equal(t, int64(1), n)

			daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2024-12-31", To: "2025-01-03", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantOutput, daily.Totals.OutputTokens,
				"Daily Usage for %s must report %d output tokens", tc.name, tc.wantOutput)

			summary, err := database.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
				From: "2024-12-31", To: "2025-01-03", Timezone: "UTC", Model: "claude-sonnet-4-6",
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantOutput, summary.TotalOutputTokens,
				"Model-filtered Analytics for %s must report %d output tokens", tc.name, tc.wantOutput)
		})
	}
}

func TestCodeWhaleImageURLBlockDoesNotBlockSyncOrRebuild(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const sessionID = "deepseek-tui:garden"
	dir := t.TempDir()

	writeCodeWhaleSession(t, dir,
		codeWhaleText("user", "Inspect logs"),
		codeWhaleText("assistant", "All green"),
	)
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	require.Len(t, syncenv.FetchMessages(t, database, sessionID), 2)

	withImage := `{"metadata":{"id":"garden","title":"Garden","workspace":"/tmp/garden","model":"deepseek-chat","created_at":"2026-06-01T10:00:00Z","updated_at":"2026-06-01T10:05:00Z"},"messages":[{"role":"user","content":"Inspect logs"},{"role":"assistant","content":"All green"},{"role":"user","content":[{"type":"text","text":"See screenshot"},{"type":"image_url","image_url":{"url":"https://example.test/screen.png","detail":"high"}}]},{"role":"assistant","content":"Looks good"}]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "garden.json"), []byte(withImage), 0o600))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	msgs := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 4, "valid CodeWhale image_url block must not block ordinary sync")
	assert.Equal(t, "See screenshot", msgs[2].Content)
	assert.Equal(t, "Looks good", msgs[3].Content)

	withImageUpdated := `{"metadata":{"id":"garden","title":"Garden","workspace":"/tmp/garden","model":"deepseek-chat","created_at":"2026-06-01T10:00:00Z","updated_at":"2026-06-01T10:06:00Z"},"messages":[{"role":"user","content":"Inspect logs"},{"role":"assistant","content":"All green"},{"role":"user","content":[{"type":"text","text":"See screenshot"},{"type":"image_url","image_url":{"url":"https://example.test/screen.png","detail":"high"}}]},{"role":"assistant","content":"Looks even better"}]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "garden.json"), []byte(withImageUpdated), 0o600))
	res := engine.ResyncAll(ctx, nil)
	require.True(t, res.ArchiveRebuilt)
	require.Empty(t, res.RebuildRefused)
	msgs = syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 4, "valid CodeWhale image_url block must not block rebuild")
	assert.Equal(t, "Looks even better", msgs[3].Content)
}

func TestCodeWhaleMalformedToolBlocksPreserveArchivedHistory(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		block string
	}{
		{
			name:  "tool_use-null-id",
			block: `{"type":"tool_use","id":null,"name":"read","input":{}}`,
		},
		{
			name:  "tool_use-missing-input",
			block: `{"type":"tool_use","id":"call_1","name":"read"}`,
		},
		{
			name:  "tool_use-parameters-substitute",
			block: `{"type":"tool_use","id":"call_1","name":"read","parameters":{}}`,
		},
		{
			name:  "tool_result-missing-content",
			block: `{"type":"tool_result","tool_use_id":"call_1"}`,
		},
		{
			name:  "tool_result-numeric-content",
			block: `{"type":"tool_result","tool_use_id":"call_1","content":42}`,
		},
		{
			name:  "tool_result-id-substitute",
			block: `{"type":"tool_result","id":"call_1","content":"ok"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			const sessionID = "deepseek-tui:garden"
			dir := t.TempDir()

			writeCodeWhaleSession(t, dir,
				codeWhaleText("user", "Inspect logs"),
				codeWhaleText("assistant", "All green"),
			)
			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			damaged := fmt.Sprintf(
				`{"metadata":{"id":"garden","title":"Garden","workspace":"/tmp/garden","model":"deepseek-chat","created_at":"2026-06-01T10:00:00Z","updated_at":"2026-06-01T10:05:00Z"},"messages":[{"role":"user","content":"Inspect logs"},{"role":"assistant","content":[%s]}]}`,
				tc.block,
			)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "garden.json"), []byte(damaged), 0o600))
			engine.SyncAll(ctx, nil)

			msgs := syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, msgs, 2, "ordinary sync must preserve archived CodeWhale reply on %s", tc.name)
			assert.Equal(t, "All green", msgs[1].Content)

			res := engine.ResyncAll(ctx, nil)
			require.True(t, res.ArchiveRebuilt)
			msgs = syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, msgs, 2, "rebuild must preserve archived CodeWhale reply on %s", tc.name)
			assert.Equal(t, "All green", msgs[1].Content)
		})
	}
}

func TestForgeRepeatedCompactionsAcrossSyncAndRebuildPreserveAliases(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	forgeDir := t.TempDir()
	forge := syncenv.CreateForgeDB(t, forgeDir)
	forge.SaveContext(t, "2026-05-02 10:00:00",
		forgePrompt("Turn one"),
		forgeReply("Reply one", 50, 100),
		forgePrompt("Turn two"),
		forgeReply("Reply two", 10, 20),
		forgePrompt("Turn three"),
		forgeReply("Reply three", 80, 200),
		forgePrompt("Turn four"),
		forgeReply("Reply four", 160, 400),
	)

	database := dbtest.OpenTestDB(t)
	database.SetArchiveContent(config.ArchiveContentUsage)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	msgs := syncenv.FetchMessages(t, database, forgeCompactionID)
	var fourthID int64
	for _, m := range msgs {
		if m.Role == "assistant" && m.OutputTokens == 400 {
			fourthID = m.ID
		}
	}
	require.NotZero(t, fourthID)
	_, err := database.PinMessage(ctx, forgeCompactionID, fourthID, nil)
	require.NoError(t, err)

	// Rewind the pinned fourth turn -> Trash copy holds [100, 20, 200, 400].
	forge.SaveContext(t, "2026-05-02 10:05:00",
		forgePrompt("Turn one"),
		forgeReply("Reply one", 50, 100),
		forgePrompt("Turn two"),
		forgeReply("Reply two", 10, 20),
		forgePrompt("Turn three"),
		forgeReply("Reply three", 80, 200),
	)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	// Compact the first turn via ordinary sync -> live retains [20, 200].
	forge.SaveContext(t, "2026-05-02 10:10:00",
		forgeSummary(forgeSummaryOne, 50, 100),
		forgePrompt("Turn two"),
		forgeReply("Reply two", 10, 20),
		forgePrompt("Turn three"),
		forgeReply("Reply three", 80, 200),
	)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	// Compact the second turn via full rebuild -> live retains [200].
	forge.SaveContext(t, "2026-05-02 10:15:00",
		forgeSummary(forgeSummaryOne, 50, 100),
		forgeSummary(forgeSummaryTwo, 10, 20),
		forgePrompt("Turn three"),
		forgeReply("Reply three", 80, 200),
	)
	res := engine.ResyncAll(ctx, nil)
	require.True(t, res.ArchiveRebuilt)
	require.Empty(t, res.RebuildRefused)

	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1)
	n, err := database.RestoreSession(ctx, trashed[0].ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-05-01", To: "2026-05-03", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 720, daily.Totals.OutputTokens,
		"repeated Forge compactions across sync and rebuild must preserve transitive aliases (720 tokens, not 920)")
}

func TestForgeCompactionWithUnrelatedSameTokenReplyDoesNotTransferPin(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		startMode config.ArchiveContent
		resync    bool
	}{
		{"usage-only-sync", config.ArchiveContentUsage, false},
		{"full-to-usage-rebuild", config.ArchiveContentFull, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			forgeDir := t.TempDir()
			forge := syncenv.CreateForgeDB(t, forgeDir)
			forge.SaveContext(t, "2026-05-02 10:00:00",
				forgePrompt("Turn one"),
				forgeReply("Reply one", 50, 100),
				forgePrompt("Turn two"),
				forgeReply("Reply two", 10, 20),
				forgePrompt("Turn three"),
				forgeReply("Reply three", 80, 200),
			)

			dbPath := filepath.Join(t.TempDir(), "archive.db")
			db1, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			db1.SetArchiveContent(tc.startMode)
			eng1 := sync.NewEngine(ctx, db1, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
				Machine:   "local",
			})
			require.Equal(t, 1, eng1.SyncAll(ctx, nil).Synced)

			msgs := syncenv.FetchMessages(t, db1, forgeCompactionID)
			var thirdID int64
			for _, m := range msgs {
				if m.Role == "assistant" && m.OutputTokens == 200 {
					thirdID = m.ID
				}
			}
			require.NotZero(t, thirdID)
			_, err = db1.PinMessage(ctx, forgeCompactionID, thirdID, nil)
			require.NoError(t, err)

			// Compact all three prior turns into a summary while adding an
			// unrelated reply that has identical model and token counts to
			// pinned Reply three.
			forge.SaveContext(t, "2026-05-02 10:10:00",
				forgeSummary(forgeSummaryOne, 140, 320),
				forgePrompt("Deploy"),
				forgeReply("Shipped.", 80, 200),
			)

			activeDB := db1
			if tc.resync {
				eng1.Close()
				require.NoError(t, db1.Close())
				db2, err := archivedb.Wrap(db.Open(ctx, dbPath))
				require.NoError(t, err)
				t.Cleanup(func() { _ = db2.Close() })
				db2.SetArchiveContent(config.ArchiveContentUsage)
				eng2 := sync.NewEngine(ctx, db2, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
					Machine:   "local",
				})
				t.Cleanup(eng2.Close)
				res := eng2.ResyncAll(ctx, nil)
				require.True(t, res.ArchiveRebuilt)
				require.Empty(t, res.RebuildRefused)
				activeDB = db2
			} else {
				t.Cleanup(func() { _ = db1.Close() })
				t.Cleanup(eng1.Close)
				require.Equal(t, 1, eng1.SyncAll(ctx, nil).Synced)
			}

			liveMsgs := syncenv.FetchMessages(t, activeDB, forgeCompactionID)
			require.Len(t, liveMsgs, 5,
				"%s: Forge compaction must freeze archived Reply three separately from unrelated post-compaction reply", tc.name)
			assert.Equal(t, 200, liveMsgs[2].OutputTokens, "ordinal 2 must remain frozen Reply three")
			assert.True(t, liveMsgs[3].IsCompactBoundary, "ordinal 3 must be the compaction summary")
			assert.Equal(t, 200, liveMsgs[4].OutputTokens, "ordinal 4 must be the new Shipped reply")

			livePins, err := activeDB.ListPinnedMessages(ctx, forgeCompactionID, "")
			require.NoError(t, err)
			require.Len(t, livePins, 1)
			assert.Equal(t, 2, livePins[0].Ordinal,
				"%s: Forge compaction must keep pin on frozen Reply three (ordinal 2), not transfer onto Shipped (ordinal 4)", tc.name)

			daily, err := activeDB.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-05-01", To: "2026-05-03", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 520, daily.Totals.OutputTokens,
				"%s: both frozen Reply three (200) and new Shipped (200) must be counted (520 total, not 320)", tc.name)
		})
	}
}

func TestHermesAndAugureSummaryModelSwitchAfterRestoreDoesNotDoubleCount(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentHermes, parser.AgentAugureDesktop} {
		t.Run(string(agent), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root := t.TempDir()
			conn := hermesfixture.OpenState(t, root)
			_, err := conn.ExecContext(ctx, `
				INSERT INTO sessions (
					id, source, model, title, started_at, ended_at,
					input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
				) VALUES (
					's-switch', 'cli', 'claude-sonnet-4-6', 'Chat', 1778767200, 1778767220,
					25, 50, 0.01, 'actual', 'provider'
				);
				INSERT INTO messages (session_id, role, content, timestamp) VALUES
					('s-switch', 'user', 'Q1', 1778767201),
					('s-switch', 'assistant', 'A1', 1778767202);
			`)
			require.NoError(t, err)

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{agent: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			sessionID := string(agent) + ":s-switch"
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			msgs := syncenv.FetchMessages(t, database, sessionID)
			_, err = database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
			require.NoError(t, err)

			_, err = conn.ExecContext(ctx, `DELETE FROM messages WHERE session_id = 's-switch' AND role = 'assistant'`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1)
			n, err := database.RestoreSession(ctx, trashed[0].ID)
			require.NoError(t, err)
			require.Equal(t, int64(1), n)

			// Switch the session's reported summary model while keeping the same cumulative total.
			_, err = conn.ExecContext(ctx, `UPDATE sessions SET model = 'gpt-5.4', ended_at = 1778767260 WHERE id = 's-switch'`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-05-01", To: "2026-05-31", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 50, daily.Totals.OutputTokens,
				"%s summary model switch after restore must report 50 tokens (not 100)", agent)
			assert.Equal(t, int64(10000), daily.Totals.TotalCost.Microdollars,
				"%s summary model switch after restore must report $0.01 (not $0.02)", agent)
		})
	}
}

func TestHermesAndAugurePartialLedgerBackfillAcrossRestoredCopies(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentHermes, parser.AgentAugureDesktop} {
		t.Run(string(agent), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root := t.TempDir()
			conn := hermesfixture.OpenState(t, root)
			_, err := conn.ExecContext(ctx, `
				INSERT INTO sessions (
					id, source, model, title, started_at, ended_at,
					input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
				) VALUES (
					's-partial', 'cli', 'claude-sonnet-4-6', 'Chat', 1778767200, 1778767220,
					50, 100, 0.02, 'actual', 'provider'
				);
				INSERT INTO messages (session_id, role, content, timestamp) VALUES
					('s-partial', 'user', 'Q1', 1778767201),
					('s-partial', 'assistant', 'A1', 1778767202);
			`)
			require.NoError(t, err)

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{agent: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			sessionID := string(agent) + ":s-partial"
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			msgs := syncenv.FetchMessages(t, database, sessionID)
			_, err = database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
			require.NoError(t, err)

			// Rewind A1 -> Trash copy 1 has summary-only 100 tokens.
			_, err = conn.ExecContext(ctx, `DELETE FROM messages WHERE session_id = 's-partial' AND role = 'assistant'`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			// Backfill partial primary ledger (60 tokens on claude-sonnet-4-6, leaving 40 uncovered session remainder)
			// and pin+rewind A2 -> Trash copy 2 has 60 ledger + 40 remainder = 100 tokens.
			_, err = conn.ExecContext(ctx, `
				INSERT INTO session_model_usage (
					session_id, model, billing_provider, billing_base_url, billing_mode, task,
					input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
				) VALUES (
					's-partial', 'claude-sonnet-4-6', 'anthropic', '', '', '',
					30, 60, 0.012, 'actual', 'provider'
				);
				INSERT INTO messages (session_id, role, content, timestamp) VALUES
					('s-partial', 'assistant', 'A2', 1778767250);
				UPDATE sessions SET ended_at = 1778767260 WHERE id = 's-partial';
			`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			msgs = syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, msgs, 2)
			_, err = database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
			require.NoError(t, err)
			_, err = conn.ExecContext(ctx, `DELETE FROM messages WHERE session_id = 's-partial' AND role = 'assistant'`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 2)
			for _, tr := range trashed {
				n, err := database.RestoreSession(ctx, tr.ID)
				require.NoError(t, err)
				require.Equal(t, int64(1), n)
			}

			// Trash live so only the summary-only copy (100) and partial-ledger copy (60+40) remain active.
			require.NoError(t, database.SoftDeleteSession(ctx, sessionID))
			daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-05-01", To: "2026-05-31", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 100, daily.Totals.OutputTokens,
				"%s partial ledger + remainder restored alongside summary copy must count 100 tokens (not 60 or 200)", agent)
			assert.Equal(t, int64(20000), daily.Totals.TotalCost.Microdollars)

			// Verify surviving primary events retain the 60-token ledger row
			// and 40-token summary remainder without any 100-token summary.
			var ledger60, summary40, summary100 int
			for _, tr := range trashed {
				events, err := db.UsageEventsWithQuerier(ctx, database.Reader(), tr.ID, 0)
				require.NoError(t, err)
				for _, ev := range events {
					switch {
					case strings.HasPrefix(strings.TrimPrefix(ev.DedupKey, "legacy:"), "ledger:") && ev.OutputTokens == 60:
						ledger60++
					case strings.HasPrefix(strings.TrimPrefix(ev.DedupKey, "legacy:"), "session:") && ev.OutputTokens == 40:
						summary40++
					case strings.HasPrefix(strings.TrimPrefix(ev.DedupKey, "legacy:"), "session:") && ev.OutputTokens == 100:
						summary100++
					}
				}
			}
			assert.Equal(t, 1, ledger60, "%s must retain the 60-token ledger row", agent)
			assert.Equal(t, 1, summary40, "%s must retain the 40-token summary remainder", agent)
			assert.Zero(t, summary100, "%s must suppress the 100-token summary-only copy", agent)
		})
	}
}

func TestGptmeMixedNaiveAndExplicitTimestampsDoNotCollapseOrTransferPin(t *testing.T) {
	t.Run("utc-minus-4-naive-user-explicit-assistant-same-text", func(t *testing.T) {
		origLocal := time.Local                       //nolint:forbidigo // gptme records local wall time.
		time.Local = time.FixedZone("UTC-4", -4*3600) //nolint:forbidigo // gptme records local wall time.
		t.Cleanup(func() { time.Local = origLocal })  //nolint:forbidigo // gptme records local wall time.

		ctx := t.Context()
		const sessionID = "gptme:2026-10-20-mixed-same"
		root := t.TempDir()
		path := filepath.Join(root, "2026-10-20-mixed-same", "conversation.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

		// Naive user prompt at 10:00:01 local (= 14:00:01Z) paired with an explicit assistant reply at 10:00:01Z.
		initial := `{"role":"user","content":"Check","timestamp":"2026-10-20T10:00:01.000000"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T10:00:01Z","metadata":{"model":"claude-sonnet-4-6","cost":0.01,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`
		replaced := `{"role":"user","content":"Check","timestamp":"2026-10-20T10:00:01.000000"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T14:00:01Z","metadata":{"model":"claude-sonnet-4-6","cost":0.01,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`
		require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		msgs := syncenv.FetchMessages(t, database, sessionID)
		require.Len(t, msgs, 2)
		_, err := database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
		require.NoError(t, err)

		// Downgrade to real pre-v262 state (naive user stored as 10:00:01Z, no evidence metadata).
		_, err = database.Writer().Exec(ctx, `UPDATE messages SET timestamp = '2026-10-20T10:00:01Z' WHERE session_id = ?`, sessionID)
		require.NoError(t, err)
		_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
		require.NoError(t, err)
		_, err = database.Writer().Exec(ctx, `DELETE FROM archive_metadata WHERE key = ?`, db.GptmeTimestampEvidenceMetadataPrefix+sessionID)
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(path, []byte(replaced), 0o600))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		livePins, err := database.ListPinnedMessages(ctx, sessionID, "")
		require.NoError(t, err)
		assert.Empty(t, livePins, "naive user timestamp must not taint explicit assistant timestamp and transfer pin")
		trashed, err := database.ListTrashedSessions(ctx)
		require.NoError(t, err)
		require.Len(t, trashed, 1)
	})

	t.Run("utc-minus-4-naive-user-explicit-assistant-deleted-source-restore", func(t *testing.T) {
		origLocal := time.Local                       //nolint:forbidigo // gptme records local wall time.
		time.Local = time.FixedZone("UTC-4", -4*3600) //nolint:forbidigo // gptme records local wall time.
		t.Cleanup(func() { time.Local = origLocal })  //nolint:forbidigo // gptme records local wall time.

		ctx := t.Context()
		const sessionID = "gptme:2026-10-20-mixed-diff"
		root := t.TempDir()
		path := filepath.Join(root, "2026-10-20-mixed-diff", "conversation.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

		initial := `{"role":"user","content":"Check","timestamp":"2026-10-20T10:00:01.000000"}
{"role":"assistant","content":"Original reply","timestamp":"2026-10-20T10:00:01Z","metadata":{"model":"claude-sonnet-4-6","cost":0.01,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`
		replaced := `{"role":"user","content":"Check","timestamp":"2026-10-20T10:00:01.000000"}
{"role":"assistant","content":"Different reply","timestamp":"2026-10-20T14:00:01Z","metadata":{"model":"claude-sonnet-4-6","cost":0.01,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`
		require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		msgs := syncenv.FetchMessages(t, database, sessionID)
		require.Len(t, msgs, 2)
		_, err := database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
		require.NoError(t, err)

		_, err = database.Writer().Exec(ctx, `UPDATE messages SET timestamp = '2026-10-20T10:00:01Z' WHERE session_id = ?`, sessionID)
		require.NoError(t, err)
		_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
		require.NoError(t, err)
		_, err = database.Writer().Exec(ctx, `DELETE FROM archive_metadata WHERE key = ?`, db.GptmeTimestampEvidenceMetadataPrefix+sessionID)
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(path, []byte(replaced), 0o600))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		require.NoError(t, os.Remove(path))

		trashed, err := database.ListTrashedSessions(ctx)
		require.NoError(t, err)
		require.Len(t, trashed, 1)
		n, err := database.RestoreSession(ctx, trashed[0].ID)
		require.NoError(t, err)
		require.Equal(t, int64(1), n)

		daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
			From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Equal(t, 200, daily.Totals.OutputTokens,
			"naive user prompt at 10:00:01 must not collapse distinct explicit 10:00:01Z and 14:00:01Z assistant replies")
		assert.Equal(t, int64(20000), daily.Totals.TotalCost.Microdollars)
	})

	t.Run("utc-plus-4-naive-user-explicit-assistant-undo", func(t *testing.T) {
		origLocal := time.Local                      //nolint:forbidigo // gptme records local wall time.
		time.Local = time.FixedZone("UTC+4", 4*3600) //nolint:forbidigo // gptme records local wall time.
		t.Cleanup(func() { time.Local = origLocal }) //nolint:forbidigo // gptme records local wall time.

		ctx := t.Context()
		const sessionID = "gptme:2026-10-20-mixed-plus-undo"
		root := t.TempDir()
		path := filepath.Join(root, "2026-10-20-mixed-plus-undo", "conversation.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

		// Naive user prompt at 14:00:01 local (= 10:00:01Z) paired with explicit assistant replies.
		twoTurns := `{"role":"user","content":"Check 1","timestamp":"2026-10-20T14:00:01.000000"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T10:00:01Z"}
{"role":"user","content":"Check 2","timestamp":"2026-10-20T18:00:01.000000"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T14:00:01Z"}
`
		oneTurn := `{"role":"user","content":"Check 1","timestamp":"2026-10-20T14:00:01.000000"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T10:00:01Z"}
`
		require.NoError(t, os.WriteFile(path, []byte(twoTurns), 0o600))

		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
		msgs := syncenv.FetchMessages(t, database, sessionID)
		require.Len(t, msgs, 4)
		_, err := database.PinMessage(ctx, sessionID, msgs[3].ID, nil)
		require.NoError(t, err)

		_, err = database.Writer().Exec(ctx, `
			UPDATE messages SET timestamp = CASE ordinal
				WHEN 0 THEN '2026-10-20T14:00:01Z'
				WHEN 1 THEN '2026-10-20T10:00:01Z'
				WHEN 2 THEN '2026-10-20T18:00:01Z'
				WHEN 3 THEN '2026-10-20T14:00:01Z'
			END WHERE session_id = ?`, sessionID)
		require.NoError(t, err)
		_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
		require.NoError(t, err)
		_, err = database.Writer().Exec(ctx, `DELETE FROM archive_metadata WHERE key = ?`, db.GptmeTimestampEvidenceMetadataPrefix+sessionID)
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(path, []byte(oneTurn), 0o600))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

		livePins, err := database.ListPinnedMessages(ctx, sessionID, "")
		require.NoError(t, err)
		assert.Empty(t, livePins, "UTC+4 naive user prompt must not let undone explicit 14:00:01Z pin move onto 10:00:01Z")
		trashed, err := database.ListTrashedSessions(ctx)
		require.NoError(t, err)
		require.Len(t, trashed, 1)
	})
}

func TestGptmeUTCPlus4NaiveReplaceSameTextDoesNotTransferPinOrCollapseUsage(t *testing.T) {
	origLocal := time.Local                      //nolint:forbidigo // gptme records local wall time.
	time.Local = time.FixedZone("UTC+4", 4*3600) //nolint:forbidigo // gptme records local wall time.
	t.Cleanup(func() { time.Local = origLocal }) //nolint:forbidigo // gptme records local wall time.

	ctx := t.Context()
	const sessionID = "gptme:2026-10-20-utc-plus-4-replace"
	root := t.TempDir()
	path := filepath.Join(root, "2026-10-20-utc-plus-4-replace", "conversation.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

	initial := `{"role":"user","content":"Check","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":"claude-sonnet-4-6","cost":0.01,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`
	replaced := `{"role":"user","content":"Check","timestamp":"2026-10-20T14:00:00.000000"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T14:00:01.000000","metadata":{"model":"claude-sonnet-4-6","cost":0.01,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	msgs := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 2)
	_, err := database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
	require.NoError(t, err)

	// Simulate real v261 stored archive where naive 10:00:01 was stored as 10:00:01Z.
	_, err = database.Writer().Exec(ctx, `
		UPDATE messages SET timestamp = CASE ordinal
			WHEN 0 THEN '2026-10-20T10:00:00Z'
			WHEN 1 THEN '2026-10-20T10:00:01Z'
		END WHERE session_id = ?`, sessionID)
	require.NoError(t, err)
	_, err = database.Writer().Exec(ctx, `UPDATE usage_events SET occurred_at = '2026-10-20T10:00:01Z' WHERE session_id = ?`, sessionID)
	require.NoError(t, err)
	_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
	require.NoError(t, err)
	_, err = database.Writer().Exec(ctx, `DELETE FROM archive_metadata WHERE key = ?`, db.GptmeTimestampEvidenceMetadataPrefix+sessionID)
	require.NoError(t, err)

	// Replace with naive 14:00:01 local (= 10:00:01Z in v262, colliding raw string with v261's 10:00:01Z).
	require.NoError(t, os.WriteFile(path, []byte(replaced), 0o600))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	livePins, err := database.ListPinnedMessages(ctx, sessionID, "")
	require.NoError(t, err)
	assert.Empty(t, livePins, "UTC+4 naive 14:00:01 (= 10:00:01Z) must not match v261 naive 10:00:01Z and transfer pin")

	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1)
	n, err := database.RestoreSession(ctx, trashed[0].ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 200, daily.Totals.OutputTokens,
		"UTC+4 v261 naive 10:00:01Z and v262 naive 14:00:01 (= 10:00:01Z) are distinct turns and must count 200 tokens")
	assert.Equal(t, int64(20000), daily.Totals.TotalCost.Microdollars)
}

func TestHermesAndAugureDecliningCumulativeAndBackgroundUsageDoNotDoubleCount(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentHermes, parser.AgentAugureDesktop} {
		t.Run(string(agent), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root := t.TempDir()
			conn := hermesfixture.OpenState(t, root)
			_, err := conn.ExecContext(ctx, `
				INSERT INTO sessions (
					id, source, model, title, started_at, ended_at,
					input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
				) VALUES (
					's-decline', 'cli', 'claude-sonnet-4-6', 'Chat', 1778767200, 1778767220,
					25, 50, 0.01, 'actual', 'provider'
				);
				INSERT INTO session_model_usage (
					session_id, model, billing_provider, billing_base_url, billing_mode, task,
					input_tokens, output_tokens, actual_cost_usd, cost_status, cost_source
				) VALUES (
					's-decline', 'claude-haiku-4-5', 'anthropic', '', '', 'background',
					50, 100, 0.02, 'actual', 'provider'
				);
				INSERT INTO messages (session_id, role, content, timestamp) VALUES
					('s-decline', 'user', 'Q1', 1778767201),
					('s-decline', 'assistant', 'A1', 1778767202);
			`)
			require.NoError(t, err)

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{agent: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			sessionID := string(agent) + ":s-decline"
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			msgs := syncenv.FetchMessages(t, database, sessionID)
			_, err = database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
			require.NoError(t, err)

			_, err = conn.ExecContext(ctx, `DELETE FROM messages WHERE session_id = 's-decline' AND role = 'assistant'`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1)
			n, err := database.RestoreSession(ctx, trashed[0].ID)
			require.NoError(t, err)
			require.Equal(t, int64(1), n)

			// Reduce both primary summary (50 -> 20) with a model switch and
			// background ledger row (100 -> 20); active live must be authoritative
			// without double-counting the restored copy.
			_, err = conn.ExecContext(ctx, `
				UPDATE sessions
				SET model = 'gpt-5.4', input_tokens = 10, output_tokens = 20, actual_cost_usd = 0.004, ended_at = 1778767260
				WHERE id = 's-decline';
				UPDATE session_model_usage
				SET input_tokens = 10, output_tokens = 20, actual_cost_usd = 0.004
				WHERE session_id = 's-decline' AND task = 'background';
			`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-05-01", To: "2026-05-31", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 40, daily.Totals.OutputTokens,
				"%s declining primary (20) + background (20) must report 40, not 190", agent)
			assert.Equal(t, int64(8000), daily.Totals.TotalCost.Microdollars)

			// Trashing live re-hydrates the restored copy's preserved 50 + 100 = 150 tokens.
			require.NoError(t, database.SoftDeleteSession(ctx, sessionID))
			daily, err = database.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-05-01", To: "2026-05-31", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 150, daily.Totals.OutputTokens)
			assert.Equal(t, int64(30000), daily.Totals.TotalCost.Microdollars)
		})
	}
}

func TestCodeWhaleFileBlockAndAssistantInterruptedDoNotBlockSyncOrRebuild(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const sessionID = "deepseek-tui:garden"
	dir := t.TempDir()

	writeCodeWhaleSession(t, dir,
		codeWhaleText("user", "Inspect logs"),
		codeWhaleText("assistant", "All green"),
	)
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentDeepSeekTUI: {dir}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	require.Len(t, syncenv.FetchMessages(t, database, sessionID), 2)

	updated := `{"metadata":{"id":"garden","title":"Garden","workspace":"/tmp/garden","model":"deepseek-chat","created_at":"2026-06-01T10:00:00Z","updated_at":"2026-06-01T10:05:00Z"},"messages":[{"role":"user","content":"Inspect logs"},{"role":"assistant","content":"All green"},{"role":"user","content":[{"type":"text","text":"Check attachment"},{"type":"file","file_id":"file_1"}]},{"role":"assistant_interrupted","content":"Partial answer"}]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "garden.json"), []byte(updated), 0o600))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	msgs := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 4, "valid file block and assistant_interrupted role must not block ordinary sync")
	assert.Equal(t, "Check attachment", msgs[2].Content)
	assert.Equal(t, "assistant", msgs[3].Role)
	assert.Equal(t, "Partial answer", msgs[3].Content)

	updatedRebuild := `{"metadata":{"id":"garden","title":"Garden","workspace":"/tmp/garden","model":"deepseek-chat","created_at":"2026-06-01T10:00:00Z","updated_at":"2026-06-01T10:06:00Z"},"messages":[{"role":"user","content":"Inspect logs"},{"role":"assistant","content":"All green"},{"role":"user","content":[{"type":"text","text":"Check attachment"},{"type":"file","file_id":"file_1"}]},{"role":"assistant_interrupted","content":"Updated partial answer"}]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "garden.json"), []byte(updatedRebuild), 0o600))
	res := engine.ResyncAll(ctx, nil)
	require.True(t, res.ArchiveRebuilt)
	require.Empty(t, res.RebuildRefused)
	msgs = syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 4, "valid file block and assistant_interrupted role must not block rebuild")
	assert.Equal(t, "Updated partial answer", msgs[3].Content)
}

func TestForgeCompactionIdenticalReplyDifferentPromptDoesNotTransferPin(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		startMode config.ArchiveContent
		resync    bool
	}{
		{"usage-only-sync", config.ArchiveContentUsage, false},
		{"full-to-usage-rebuild", config.ArchiveContentFull, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			forgeDir := t.TempDir()
			forge := syncenv.CreateForgeDB(t, forgeDir)
			forge.SaveContext(t, "2026-05-02 10:00:00",
				forgePrompt("Turn one"),
				forgeReply("Reply one", 50, 100),
				forgePrompt("Turn two"),
				forgeReply("Reply two", 10, 20),
				forgePrompt("Turn three"),
				forgeReply("Reply three", 80, 200),
			)

			dbPath := filepath.Join(t.TempDir(), "archive.db")
			db1, err := archivedb.Wrap(db.Open(ctx, dbPath))
			require.NoError(t, err)
			db1.SetArchiveContent(tc.startMode)
			eng1 := sync.NewEngine(ctx, db1, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
				Machine:   "local",
			})
			require.Equal(t, 1, eng1.SyncAll(ctx, nil).Synced)

			msgs := syncenv.FetchMessages(t, db1, forgeCompactionID)
			var thirdID int64
			for _, m := range msgs {
				if m.Role == "assistant" && m.OutputTokens == 200 {
					thirdID = m.ID
				}
			}
			require.NotZero(t, thirdID)
			_, err = db1.PinMessage(ctx, forgeCompactionID, thirdID, nil)
			require.NoError(t, err)

			// New post-compaction reply has identical text and tokens to pinned
			// Reply three, but answers a different prompt ("Deploy").
			forge.SaveContext(t, "2026-05-02 10:10:00",
				forgeSummary(forgeSummaryOne, 140, 320),
				forgePrompt("Deploy"),
				forgeReply("Reply three", 80, 200),
			)

			activeDB := db1
			if tc.resync {
				eng1.Close()
				require.NoError(t, db1.Close())
				db2, err := archivedb.Wrap(db.Open(ctx, dbPath))
				require.NoError(t, err)
				t.Cleanup(func() { _ = db2.Close() })
				db2.SetArchiveContent(config.ArchiveContentUsage)
				eng2 := sync.NewEngine(ctx, db2, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
					Machine:   "local",
				})
				t.Cleanup(eng2.Close)
				res := eng2.ResyncAll(ctx, nil)
				require.True(t, res.ArchiveRebuilt)
				require.Empty(t, res.RebuildRefused)
				activeDB = db2
			} else {
				t.Cleanup(func() { _ = db1.Close() })
				t.Cleanup(eng1.Close)
				require.Equal(t, 1, eng1.SyncAll(ctx, nil).Synced)
			}

			liveMsgs := syncenv.FetchMessages(t, activeDB, forgeCompactionID)
			require.Len(t, liveMsgs, 5)
			livePins, err := activeDB.ListPinnedMessages(ctx, forgeCompactionID, "")
			require.NoError(t, err)
			require.Len(t, livePins, 1)
			assert.Equal(t, 2, livePins[0].Ordinal,
				"%s: identical reply under a different prompt must not steal pin from ordinal 2", tc.name)

			daily, err := activeDB.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-05-01", To: "2026-05-03", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 520, daily.Totals.OutputTokens)
		})
	}
}

func TestForgeUsageOnlyToFullRebuildWithCompactionPreservesSurvivingPin(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	forgeDir := t.TempDir()
	forge := syncenv.CreateForgeDB(t, forgeDir)
	forge.SaveContext(t, "2026-05-02 10:00:00",
		forgePrompt("Turn one"),
		forgeReply("Reply one", 50, 100),
		forgePrompt("Turn two"),
		forgeReply("Reply two", 10, 20),
	)

	dbPath := filepath.Join(t.TempDir(), "archive.db")
	db1, err := archivedb.Wrap(db.Open(ctx, dbPath))
	require.NoError(t, err)
	db1.SetArchiveContent(config.ArchiveContentUsage)
	eng1 := sync.NewEngine(ctx, db1, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
		Machine:   "local",
	})
	require.Equal(t, 1, eng1.SyncAll(ctx, nil).Synced)

	msgs := syncenv.FetchMessages(t, db1, forgeCompactionID)
	require.Len(t, msgs, 2)
	_, err = db1.PinMessage(ctx, forgeCompactionID, msgs[1].ID, nil)
	require.NoError(t, err)
	eng1.Close()
	require.NoError(t, db1.Close())

	// Compact only turn 1, keeping turn 2, then reopen in full mode and rebuild
	// directly without an intervening sync.
	forge.SaveContext(t, "2026-05-02 10:10:00",
		forgeSummary(forgeSummaryOne, 50, 100),
		forgePrompt("Turn two"),
		forgeReply("Reply two", 10, 20),
	)

	db2, err := archivedb.Wrap(db.Open(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db2.Close() })
	db2.SetArchiveContent(config.ArchiveContentFull)
	eng2 := sync.NewEngine(ctx, db2, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
		Machine:   "local",
	})
	t.Cleanup(eng2.Close)

	res := eng2.ResyncAll(ctx, nil)
	require.True(t, res.ArchiveRebuilt)
	require.Empty(t, res.RebuildRefused)

	livePins, err := db2.ListPinnedMessages(ctx, forgeCompactionID, "")
	require.NoError(t, err)
	require.Len(t, livePins, 1, "surviving pin on Reply two must remain on live session")
	liveMsgs := syncenv.FetchMessages(t, db2, forgeCompactionID)
	var pinnedMsg db.Message
	for _, m := range liveMsgs {
		if m.ID == livePins[0].MessageID {
			pinnedMsg = m
			break
		}
	}
	assert.Equal(t, "Reply two", pinnedMsg.Content)

	trashed, err := db2.ListTrashedSessions(ctx)
	require.NoError(t, err)
	assert.Empty(t, trashed, "surviving pin must not create a spurious Trash copy")
}

func TestForgeUnchangedSummaryAfterReplyModelSwitchDoesNotDoubleCount(t *testing.T) {
	t.Parallel()
	for _, mode := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			forgeDir := t.TempDir()
			forge := syncenv.CreateForgeDB(t, forgeDir)
			forge.SaveContext(t, "2026-05-02 10:00:00",
				forgeSummary(forgeSummaryOne, 50, 100),
				forgePrompt("Turn two"),
				forgeReply("Reply two", 10, 20),
			)

			database := dbtest.OpenTestDB(t)
			database.SetArchiveContent(mode)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			msgs := syncenv.FetchMessages(t, database, forgeCompactionID)
			var replyID int64
			for _, m := range msgs {
				if m.Role == "assistant" && m.OutputTokens == 20 {
					replyID = m.ID
				}
			}
			require.NotZero(t, replyID)
			_, err := database.PinMessage(ctx, forgeCompactionID, replyID, nil)
			require.NoError(t, err)

			// Replace the 20-token reply with a 40-token reply on a different model,
			// leaving the 100-token compaction summary unchanged.
			otherModelReply := map[string]any{
				"message": map[string]any{"text": map[string]any{
					"role": "Assistant", "content": "Switched reply", "model": "gpt-5.4",
				}},
				"usage": forgeUsage(20, 40),
			}
			forge.SaveContext(t, "2026-05-02 10:10:00",
				forgeSummary(forgeSummaryOne, 50, 100),
				forgePrompt("Turn two"),
				otherModelReply,
			)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1)
			n, err := database.RestoreSession(ctx, trashed[0].ID)
			require.NoError(t, err)
			require.Equal(t, int64(1), n)

			daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-05-01", To: "2026-05-03", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 160, daily.Totals.OutputTokens,
				"%s: unchanged 100-token summary + 20-token copy reply + 40-token live reply must total 160, not 260", mode)
		})
	}
}

func TestForgeUsageOnlyDatedRepeatingTimestampsAndUsageLessSummary(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	forgeDir := t.TempDir()
	forge := syncenv.CreateForgeDB(t, forgeDir)
	datedPrompt := func(text, ts string) map[string]any {
		return map[string]any{"message": map[string]any{"text": map[string]any{
			"role": "User", "content": text, "raw_content": map[string]any{"text": text},
			"model": usageOnlyModel, "timestamp": ts,
		}}}
	}
	datedReply := func(text, ts string, input, output int) map[string]any {
		return map[string]any{
			"message": map[string]any{"text": map[string]any{
				"role": "Assistant", "content": text, "model": usageOnlyModel, "timestamp": ts,
			}},
			"usage": forgeUsage(input, output),
		}
	}
	usageLessSummary := map[string]any{
		"message": map[string]any{"text": map[string]any{
			"role": "User", "content": forgeSummaryOne, "timestamp": "2026-05-02T10:00:01Z",
		}},
	}

	// Two turns share the exact same timestamp and identical token counts.
	forge.SaveContext(t, "2026-05-02 10:00:01",
		datedPrompt("Turn one", "2026-05-02T10:00:01Z"),
		datedReply("Reply one", "2026-05-02T10:00:01Z", 50, 100),
		datedPrompt("Turn two", "2026-05-02T10:00:01Z"),
		datedReply("Reply two", "2026-05-02T10:00:01Z", 50, 100),
	)

	database := dbtest.OpenTestDB(t)
	database.SetArchiveContent(config.ArchiveContentUsage)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	msgs := syncenv.FetchMessages(t, database, forgeCompactionID)
	require.Len(t, msgs, 2)
	_, err := database.PinMessage(ctx, forgeCompactionID, msgs[1].ID, nil)
	require.NoError(t, err)

	// Compact turn 1 into a usage-less summary while retaining turn 2 AND adding
	// a distinct turn 3 with the same timestamp and token count.
	forge.SaveContext(t, "2026-05-02 10:00:02",
		usageLessSummary,
		datedPrompt("Turn two", "2026-05-02T10:00:01Z"),
		datedReply("Reply two", "2026-05-02T10:00:01Z", 50, 100),
		datedPrompt("Turn three", "2026-05-02T10:00:01Z"),
		datedReply("Reply three", "2026-05-02T10:00:01Z", 50, 100),
	)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	liveMsgs := syncenv.FetchMessages(t, database, forgeCompactionID)
	// Frozen turn 1 + usage-less summary + retained turn 2 + new turn 3 = 4 rows.
	require.Len(t, liveMsgs, 4)
	assert.Equal(t, 100, liveMsgs[0].OutputTokens)
	assert.True(t, liveMsgs[1].IsCompactBoundary)
	assert.Equal(t, 100, liveMsgs[2].OutputTokens)
	assert.Equal(t, 100, liveMsgs[3].OutputTokens)

	livePins, err := database.ListPinnedMessages(ctx, forgeCompactionID, "")
	require.NoError(t, err)
	require.Len(t, livePins, 1)
	assert.Equal(t, liveMsgs[2].ID, livePins[0].MessageID, "pin must remain on retained dated Reply two (liveMsgs[2])")
	assert.Equal(t, liveMsgs[2].Ordinal, livePins[0].Ordinal)

	daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-05-01", To: "2026-05-03", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 300, daily.Totals.OutputTokens, "three distinct turns must bill 300 total (no duplicate Reply two)")
}

func TestGptmeUTCPlus4NaivePinAndAppendedExplicitSameTextDoesNotMovePin(t *testing.T) {
	for _, viaRebuild := range []bool{false, true} {
		name := "sync"
		if viaRebuild {
			name = "rebuild"
		}
		t.Run(name, func(t *testing.T) {
			origLocal := time.Local                      //nolint:forbidigo // gptme records local wall time.
			time.Local = time.FixedZone("UTC+4", 4*3600) //nolint:forbidigo // gptme records local wall time.
			t.Cleanup(func() { time.Local = origLocal }) //nolint:forbidigo // gptme records local wall time.

			ctx := t.Context()
			const sessionID = "gptme:2026-10-20-utc-plus-4-append-explicit"
			root := t.TempDir()
			path := filepath.Join(root, "2026-10-20-utc-plus-4-append-explicit", "conversation.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

			initial := `{"role":"user","content":"First prompt","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"Done.","timestamp":"2026-10-20T10:00:01.000000"}
`
			appended := initial + `{"role":"user","content":"Second prompt","timestamp":"2026-10-20T10:00:00Z"}
{"role":"assistant","content":"Done.","timestamp":"2026-10-20T10:00:01Z"}
`
			require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			msgs := syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, msgs, 2)
			_, err := database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
			require.NoError(t, err)

			// Simulate v261 stored archive where naive 10:00:01 was stored as 10:00:01Z.
			_, err = database.Writer().Exec(ctx, `
				UPDATE messages SET timestamp = CASE ordinal
					WHEN 0 THEN '2026-10-20T10:00:00Z'
					WHEN 1 THEN '2026-10-20T10:00:01Z'
				END WHERE session_id = ?`, sessionID)
			require.NoError(t, err)
			_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
			require.NoError(t, err)
			_, err = database.Writer().Exec(ctx, `DELETE FROM archive_metadata WHERE key = ?`, db.GptmeTimestampEvidenceMetadataPrefix+sessionID)
			require.NoError(t, err)

			require.NoError(t, os.WriteFile(path, []byte(appended), 0o600))
			if viaRebuild {
				res := engine.ResyncAll(ctx, nil)
				require.True(t, res.ArchiveRebuilt)
				require.Empty(t, res.RebuildRefused)
			} else {
				require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			}

			livePins, err := database.ListPinnedMessages(ctx, sessionID, "")
			require.NoError(t, err)
			require.Len(t, livePins, 1)
			assert.Equal(t, 1, livePins[0].Ordinal,
				"%s: pin on naive 10:00:01 reply must stay at ordinal 1 and not jump onto appended explicit 10:00:01Z reply at ordinal 3", name)
		})
	}
}

func TestGptmeHistoricalNaiveEvidenceDoesNotSuppressLaterExplicitCopy(t *testing.T) {
	for _, viaRebuild := range []bool{false, true} {
		name := "sync"
		if viaRebuild {
			name = "rebuild"
		}
		t.Run(name, func(t *testing.T) {
			origLocal := time.Local                       //nolint:forbidigo // gptme records local wall time.
			time.Local = time.FixedZone("UTC-4", -4*3600) //nolint:forbidigo // gptme records local wall time.
			t.Cleanup(func() { time.Local = origLocal })  //nolint:forbidigo // gptme records local wall time.

			ctx := t.Context()
			const sessionID = "gptme:2026-10-20-hist-naive-explicit"
			root := t.TempDir()
			path := filepath.Join(root, "2026-10-20-hist-naive-explicit", "conversation.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

			initialExplicit := `{"role":"user","content":"Check","timestamp":"2026-10-20T10:00:00Z"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T10:00:01Z","metadata":{"model":"claude-sonnet-4-6","cost":0.01,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`
			middleNaive := `{"role":"user","content":"Check","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"Temporary naive replacement","timestamp":"2026-10-20T10:00:01.000000"}
`
			finalExplicit := `{"role":"user","content":"Check","timestamp":"2026-10-20T14:00:00Z"}
{"role":"assistant","content":"Same reply","timestamp":"2026-10-20T14:00:01Z","metadata":{"model":"claude-sonnet-4-6","cost":0.01,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`
			require.NoError(t, os.WriteFile(path, []byte(initialExplicit), 0o600))

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			msgs := syncenv.FetchMessages(t, database, sessionID)
			require.Len(t, msgs, 2)
			_, err := database.PinMessage(ctx, sessionID, msgs[1].ID, nil)
			require.NoError(t, err)

			// Downgrade stored row to v261.
			_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
			require.NoError(t, err)
			_, err = database.Writer().Exec(ctx, `DELETE FROM archive_metadata WHERE key = ?`, db.GptmeTimestampEvidenceMetadataPrefix+sessionID)
			require.NoError(t, err)

			// Step 2: replace with unpriced naive 10:00:01 (parsed as 14:00:01Z) -> creates Trash copy of v261 explicit 10:00:01Z.
			require.NoError(t, os.WriteFile(path, []byte(middleNaive), 0o600))
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			// Step 3: replace with explicit 14:00:01Z priced identically (via sync or rebuild).
			require.NoError(t, os.WriteFile(path, []byte(finalExplicit), 0o600))
			if viaRebuild {
				res := engine.ResyncAll(ctx, nil)
				require.True(t, res.ArchiveRebuilt)
				require.Empty(t, res.RebuildRefused)
			} else {
				require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			}

			// Step 4: delete source and restore original v261 copy.
			require.NoError(t, os.Remove(path))
			trashed, err := database.ListTrashedSessions(ctx)
			require.NoError(t, err)
			require.Len(t, trashed, 1)
			n, err := database.RestoreSession(ctx, trashed[0].ID)
			require.NoError(t, err)
			require.Equal(t, int64(1), n)

			daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
				From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, 200, daily.Totals.OutputTokens,
				"%s: historical naive evidence must not suppress distinct v261 explicit 10:00:01Z copy against v262 explicit 14:00:01Z live", name)
			assert.Equal(t, int64(20000), daily.Totals.TotalCost.Microdollars)
		})
	}
}

func TestGptmeRestoreAfterTimezoneSwitchUsesPersistedParsePairs(t *testing.T) {
	origLocal := time.Local                       //nolint:forbidigo // gptme records local wall time.
	time.Local = time.FixedZone("UTC-4", -4*3600) //nolint:forbidigo // gptme records local wall time.
	t.Cleanup(func() { time.Local = origLocal })  //nolint:forbidigo // gptme records local wall time.

	ctx := t.Context()
	const sessionID = "gptme:2026-10-20-tz-switch-restore"
	root := t.TempDir()
	path := filepath.Join(root, "2026-10-20-tz-switch-restore", "conversation.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

	twoTurns := `{"role":"user","content":"Q1","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"A1","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":"claude-sonnet-4-6","cost":0.001,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
{"role":"user","content":"Q2","timestamp":"2026-10-20T10:05:00.000000"}
{"role":"assistant","content":"A2","timestamp":"2026-10-20T10:05:01.000000","metadata":{"model":"claude-sonnet-4-6","cost":0.002,"cost_source":"provider","usage":{"input_tokens":80,"output_tokens":200}}}
`
	oneTurn := `{"role":"user","content":"Q1","timestamp":"2026-10-20T10:00:00.000000"}
{"role":"assistant","content":"A1","timestamp":"2026-10-20T10:00:01.000000","metadata":{"model":"claude-sonnet-4-6","cost":0.001,"cost_source":"provider","usage":{"input_tokens":50,"output_tokens":100}}}
`
	require.NoError(t, os.WriteFile(path, []byte(twoTurns), 0o600))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	msgs := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, msgs, 4)
	_, err := database.PinMessage(ctx, sessionID, msgs[3].ID, nil)
	require.NoError(t, err)

	// Simulate v261 archive where naive wall-clock times were stored verbatim as UTC.
	_, err = database.Writer().Exec(ctx, `
		UPDATE messages SET timestamp = CASE ordinal
			WHEN 0 THEN '2026-10-20T10:00:00Z'
			WHEN 1 THEN '2026-10-20T10:00:01Z'
			WHEN 2 THEN '2026-10-20T10:05:00Z'
			WHEN 3 THEN '2026-10-20T10:05:01Z'
		END WHERE session_id = ?`, sessionID)
	require.NoError(t, err)
	_, err = database.Writer().Exec(ctx, `
		UPDATE usage_events SET occurred_at = CASE message_ordinal
			WHEN 1 THEN '2026-10-20T10:00:01Z'
			WHEN 3 THEN '2026-10-20T10:05:01Z'
		END WHERE session_id = ?`, sessionID)
	require.NoError(t, err)
	_, err = database.Writer().Exec(ctx, `UPDATE sessions SET data_version = 261 WHERE id = ?`, sessionID)
	require.NoError(t, err)
	_, err = database.Writer().Exec(ctx, `DELETE FROM archive_metadata WHERE key = ?`, db.GptmeTimestampEvidenceMetadataPrefix+sessionID)
	require.NoError(t, err)

	// Rewind turn 2 while still in UTC-4 -> live upgrades to v262 (14:00:01Z) and persists parse-time conversion pairs.
	require.NoError(t, os.WriteFile(path, []byte(oneTurn), 0o600))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	// Delete source and switch process timezone to UTC before restoring.
	require.NoError(t, os.Remove(path))
	time.Local = time.UTC //nolint:forbidigo // testing restore after process timezone change.

	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1)
	n, err := database.RestoreSession(ctx, trashed[0].ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	daily, err := database.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 300, daily.Totals.OutputTokens,
		"restoring v261 copy after timezone switch to UTC must use persisted UTC-4 parse pairs (300 tokens, not 400)")
	assert.Equal(t, int64(3000), daily.Totals.TotalCost.Microdollars)
}

func TestPermanentDeleteAndRebuildPrunesReconciliationMetadata(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	forgeDir := t.TempDir()
	gptmeDir := t.TempDir()

	forge := syncenv.CreateForgeDB(t, forgeDir)
	forge.SaveContext(t, "2026-05-02 10:00:00",
		forgePrompt("Turn one"),
		forgeReply("Reply one", 50, 100),
		forgePrompt("Turn two"),
		forgeReply("Reply two", 10, 20),
	)
	gptmePath := filepath.Join(gptmeDir, "2026-10-20-prune", "conversation.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(gptmePath), 0o755))
	require.NoError(t, os.WriteFile(gptmePath, []byte(
		`{"role":"user","content":"Hi","timestamp":"2026-10-20T10:00:00.000000"}`+"\n"+
			`{"role":"assistant","content":"Hello","timestamp":"2026-10-20T10:00:01.000000"}`+"\n",
	), 0o600))

	database := dbtest.OpenTestDB(t)
	database.SetArchiveContent(config.ArchiveContentUsage)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentForge: {forgeDir},
			parser.AgentGptme: {gptmeDir},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 2, engine.SyncAll(ctx, nil).Synced)

	// Compact Forge session so usage_turn_aliases and usage_turn_digests are populated.
	forge.SaveContext(t, "2026-05-02 10:10:00",
		forgeSummary(forgeSummaryOne, 50, 100),
		forgePrompt("Turn two"),
		forgeReply("Reply two", 10, 20),
	)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	countMeta := func() int {
		var n int
		err := database.Reader().QueryRowContext(ctx, `
			SELECT COUNT(*) FROM archive_metadata
			WHERE key LIKE 'usage_turn_aliases:%'
				OR key LIKE 'usage_turn_digests:%'
				OR key LIKE 'gptme_ts_evidence:%'`).Scan(&n)
		require.NoError(t, err)
		return n
	}
	require.GreaterOrEqual(t, countMeta(), 3, "expected aliases, digests, and gptme evidence before deletion")

	// Remove source files, soft-delete both sessions, empty Trash, and rebuild.
	require.NoError(t, os.RemoveAll(forgeDir))
	require.NoError(t, os.MkdirAll(forgeDir, 0o755))
	require.NoError(t, os.RemoveAll(gptmeDir))
	require.NoError(t, os.MkdirAll(gptmeDir, 0o755))

	require.NoError(t, database.SoftDeleteSession(ctx, forgeCompactionID))
	require.NoError(t, database.SoftDeleteSession(ctx, "gptme:2026-10-20-prune"))
	_, err := database.EmptyTrash(ctx)
	require.NoError(t, err)
	assert.Zero(t, countMeta(), "permanent deletion must prune reconciliation metadata immediately")

	// Re-seed an orphaned metadata key to verify rebuild also drops orphaned entries.
	_, err = database.Writer().Exec(ctx, `
		INSERT INTO archive_metadata (key, value, updated_at)
		VALUES ('usage_turn_digests:forge:ghost', '{}', strftime('%Y-%m-%dT%H:%M:%fZ','now'))`)
	require.NoError(t, err)
	res := engine.ResyncAll(ctx, nil)
	require.True(t, res.ArchiveRebuilt)
	assert.Zero(t, countMeta(), "rebuild must not retain reconciliation metadata for deleted sessions")
}

func TestCodexCloudRestoredCopyReconcilesPlanUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const sessionID = "codex-cloud:thread-plan-reconcile"
	database := dbtest.OpenTestDB(t)

	weekly := 1.5
	plan := &db.SessionPlanUsage{
		HasPlanUsage:    true,
		DataAsOf:        "2026-10-20T10:05:00Z",
		DataStatus:      "complete",
		UsageSource:     "plan",
		WeeklyPercent:   &weekly,
		Final:           true,
		HasCoverage:     true,
		LastCaptureAt:   "2026-10-20T10:05:00Z",
		UncapturedTurns: 0,
	}
	ord1 := 1
	ord3 := 3
	ev1 := db.UsageEvent{
		SessionID:      sessionID,
		MessageOrdinal: &ord1,
		Source:         "live",
		Model:          "gpt-5.4",
		ProviderID:     "openai",
		InputTokens:    50,
		OutputTokens:   100,
		OccurredAt:     "2026-10-20T10:00:01Z",
		DedupKey:       "codex-cloud:t1",
	}
	ev2 := db.UsageEvent{
		SessionID:      sessionID,
		MessageOrdinal: &ord3,
		Source:         "live",
		Model:          "gpt-5.4",
		ProviderID:     "openai",
		InputTokens:    60,
		OutputTokens:   120,
		OccurredAt:     "2026-10-20T10:01:01Z",
		DedupKey:       "codex-cloud:t2",
	}
	msgsTwo := []db.Message{
		{SessionID: sessionID, Ordinal: 0, Role: "user", Content: "Q1", Timestamp: "2026-10-20T10:00:00Z"},
		{SessionID: sessionID, Ordinal: 1, Role: "assistant", Content: "A1", Model: "gpt-5.4", Timestamp: "2026-10-20T10:00:01Z"},
		{SessionID: sessionID, Ordinal: 2, Role: "user", Content: "Q2", Timestamp: "2026-10-20T10:01:00Z"},
		{SessionID: sessionID, Ordinal: 3, Role: "assistant", Content: "A2", Model: "gpt-5.4", Timestamp: "2026-10-20T10:01:01Z"},
	}
	sess := db.Session{
		ID:           sessionID,
		Agent:        string(parser.AgentCodexCloud),
		Project:      "demo",
		Machine:      "local",
		MessageCount: len(msgsTwo),
		StartedAt:    new("2026-10-20T10:00:00Z"),
		EndedAt:      new("2026-10-20T10:01:01Z"),
	}
	_, err := database.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{
		Session:         sess,
		Messages:        msgsTwo,
		UsageEvents:     []db.UsageEvent{ev1, ev2},
		PlanUsage:       plan,
		ReplaceMessages: true,
		DataVersion:     db.CurrentDataVersion(),
	}})
	require.NoError(t, err)

	stored := syncenv.FetchMessages(t, database, sessionID)
	require.Len(t, stored, 4)
	_, err = database.PinMessage(ctx, sessionID, stored[3].ID, nil)
	require.NoError(t, err)

	// Rewind turn 2 while keeping live session active with its plan usage.
	sessOne := sess
	sessOne.MessageCount = 2
	sessOne.EndedAt = new("2026-10-20T10:00:01Z")
	copyID, err := database.ReplaceSessionKeepingTrashedCopy(ctx, db.SessionBatchWrite{
		Session:                      sessOne,
		Messages:                     msgsTwo[:2],
		UsageEvents:                  []db.UsageEvent{ev1},
		PlanUsage:                    plan,
		KeepTrashedCopyOnlyOnPinLoss: true,
		DataVersion:                  db.CurrentDataVersion(),
	})
	require.NoError(t, err)
	require.NotEmpty(t, copyID)

	// Restore copy while live is active: copy must NOT keep duplicate plan_usage,
	// and PlanOnly count must stay 0.
	n, err := database.RestoreSession(ctx, copyID)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	copyPlan, err := database.GetSessionPlanUsage(ctx, copyID)
	require.NoError(t, err)
	assert.Nil(t, copyPlan, "restored copy must suppress duplicate session_plan_usage while live holds plan usage")

	counts, err := database.GetPlanUsageSessionCounts(ctx, usagedb.UsageFilter{
		From: "2026-10-19", To: "2026-10-21", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Zero(t, counts.PlanOnly, "restored copy must not inflate PlanOnly count")

	// Trashing live must re-hydrate the copy's preserved session_plan_usage.
	require.NoError(t, database.SoftDeleteSession(ctx, sessionID))
	copyPlan, err = database.GetSessionPlanUsage(ctx, copyID)
	require.NoError(t, err)
	require.NotNil(t, copyPlan, "trashing live must restore preserved session_plan_usage on active copy")
	assert.True(t, copyPlan.HasPlanUsage)
	require.NotNil(t, copyPlan.WeeklyPercent)
	assert.InDelta(t, 1.5, *copyPlan.WeeklyPercent, 1e-9)
}
