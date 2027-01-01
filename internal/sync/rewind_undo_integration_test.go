package sync_test

import (
	"fmt"
	"os"
	"path/filepath"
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
		newReply       string
	}{
		{name: "full", archiveContent: config.ArchiveContentFull, newReply: "Done."},
		{name: "usage-only", archiveContent: config.ArchiveContentUsage, newReply: "Completely different reply."},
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

	filter := usagedb.UsageFilter{From: "2026-10-20", To: "2026-10-20", Timezone: "UTC"}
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
		shifted        bool
		newReply       string
	}{
		{name: "full/sync/same-ordinal", archiveContent: config.ArchiveContentFull, newReply: "Done."},
		{name: "full/sync/shifted-ordinal", archiveContent: config.ArchiveContentFull, shifted: true, newReply: "Done."},
		{name: "full/resync/same-ordinal", archiveContent: config.ArchiveContentFull, resync: true, newReply: "Done."},
		{name: "full/resync/shifted-ordinal", archiveContent: config.ArchiveContentFull, resync: true, shifted: true, newReply: "Done."},
		{name: "usage-only/sync/same-ordinal", archiveContent: config.ArchiveContentUsage, newReply: "Updated the notes."},
		{name: "usage-only/resync/same-ordinal", archiveContent: config.ArchiveContentUsage, resync: true, newReply: "Updated the notes."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			const sessionID = "deepseek-tui:garden"
			dir := t.TempDir()
			initial := []map[string]any{
				codeWhaleText("user", "Run tests"),
				codeWhaleText("assistant", "Done."),
			}
			if tc.shifted {
				initial = append([]map[string]any{
					codeWhaleText("user", "Initial setup"),
					codeWhaleText("assistant", "Ready."),
				}, initial...)
			}
			writeCodeWhaleSession(t, dir, initial...)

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

			writeCodeWhaleSession(t, dir,
				codeWhaleText("user", "Update the release notes"),
				codeWhaleText("assistant", tc.newReply),
			)

			if tc.resync {
				stats := engine.ResyncAll(ctx, nil)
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

func TestOpenCodeRewindRestoreDoesNotInflateAnalyticsTokens(t *testing.T) {
	t.Parallel()
	const model = "gpt-5.4"
	for _, tc := range []struct {
		name           string
		archiveContent config.ArchiveContent
	}{
		{name: "full", archiveContent: config.ArchiveContentFull},
		{name: "usage-only", archiveContent: config.ArchiveContentUsage},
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
			insertAssistant := func(msgID, text string, outTokens int, ts int64) {
				t.Helper()
				data := fmt.Sprintf(`{"role":"assistant","modelID":%q,"providerID":"openai","tokens":{"input":50,"output":%d,"reasoning":0,"cache":{"read":0,"write":0}}}`, model, outTokens)
				oc.MustExec(t, "insert assistant message",
					`INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES (?, ?, ?, ?, ?)`,
					msgID, rawID, data, ts, ts)
				oc.MustExec(t, "insert assistant part",
					`INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES (?, ?, ?, ?, ?, ?)`,
					"prt_"+msgID, rawID, msgID, fmt.Sprintf(`{"type":"text","text":%q}`, text), ts, ts)
			}
			insertUser("msg_u1", "First prompt", t0)
			insertAssistant("msg_a1", "First reply", 100, t0+10000)
			insertUser("msg_u2", "Second prompt", t0+20000)
			insertAssistant("msg_a2", "Pinned reply", 200, t0+30000)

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

			// Replace turn 2 (200 output tokens) with a 400-token reply.
			oc.MustExec(t, "delete undone parts", `DELETE FROM part WHERE message_id IN ('msg_u2', 'msg_a2')`)
			oc.MustExec(t, "delete undone messages", `DELETE FROM message WHERE id IN ('msg_u2', 'msg_a2')`)
			insertUser("msg_u3", "Replacement prompt", t0+40000)
			insertAssistant("msg_a3", "Replacement reply", 400, t0+50000)
			oc.MustExec(t, "bump session updated", `UPDATE session SET time_updated = ? WHERE id = ?`, t0+90000, rawID)

			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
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
		wantOutput     int
	}{
		{name: "full/rewind", archiveContent: config.ArchiveContentFull, wantOutput: 700},
		{name: "usage-only/rewind", archiveContent: config.ArchiveContentUsage, wantOutput: 700},
		{name: "full/edit", archiveContent: config.ArchiveContentFull, editOnly: true, wantOutput: 300},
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

			usageFilter := usagedb.UsageFilter{From: "2026-10-20", To: "2026-10-20", Timezone: "UTC"}
			daily, err := database.GetDailyUsage(ctx, usageFilter)
			require.NoError(t, err)
			assert.Equal(t, tc.wantOutput, daily.Totals.OutputTokens)

			unfiltered, err := database.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
				From: "2026-10-20", To: "2026-10-20", Timezone: "UTC",
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantOutput, unfiltered.TotalOutputTokens)

			filtered, err := database.GetAnalyticsSummary(ctx, db.AnalyticsFilter{
				From: "2026-10-20", To: "2026-10-20", Timezone: "UTC", Model: storedModel,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantOutput, filtered.TotalOutputTokens)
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
