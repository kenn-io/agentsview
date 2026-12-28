package annotationdb

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// TestReplaceSessionMessagesKeepsPinOnMergedRow guards pin survival
// through a chunk-merge replace: the pinned tail row is updated, not
// deleted, so its pin must remain.
func TestReplaceSessionMessagesKeepsPinOnMergedRow(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	v1 := []db.Message{
		coretest.DiffTestMsg("pin-s", 0, "user", "hello"),
		coretest.DiffTestMsg("pin-s", 1, "assistant", "partial",
			func(m *db.Message) { m.SourceUUID = "pin-tail" }),
	}
	coretest.SeedDiffSession(t, d.DB, "pin-s", v1)
	ids := coretest.MessageIDsByOrdinal(t, d.DB, "pin-s")
	note := "keep me"
	pinID, err := d.PinMessage(t.Context(), "pin-s", ids[1], &note)
	require.NoError(t, err)
	require.NotZero(t, pinID)

	v2 := []db.Message{
		v1[0],
		coretest.DiffTestMsg("pin-s", 1, "assistant", "partial now complete",
			func(m *db.Message) { m.SourceUUID = "pin-tail" }),
		coretest.DiffTestMsg("pin-s", 2, "user", "more"),
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "pin-s", v2))

	var n int
	require.NoError(t, d.Reader().QueryRow(t.Context(),
		`SELECT count(*) FROM pinned_messages
		 WHERE session_id = 'pin-s' AND ordinal = 1 AND note = ?`,
		note,
	).Scan(&n))
	assert.Equal(t, 1, n, "pin on the merged row must survive")
}

// TestReplaceSessionMessagesKeepsPinOnCompletedRow covers a pinned
// partial response without a usable UUID whose content is completed by
// a later parse: the extension keeps ordinal, role, and uuid, so the
// row identity is preserved and the pin must survive the in-place
// merge instead of being remapped and dropped.
func TestReplaceSessionMessagesKeepsPinOnCompletedRow(t *testing.T) {
	for _, tc := range []struct {
		name          string
		sourceUUIDs   []string
		completedUUID string
	}{
		{
			name:        "empty UUID",
			sourceUUIDs: []string{"", "", ""},
		},
		{
			name:        "duplicate UUID",
			sourceUUIDs: []string{"tail", "duplicate", "duplicate"},
		},
		{
			// A streamed reply has no native ID until its final record.
			name:          "UUID arrives with completion",
			sourceUUIDs:   []string{"", "", ""},
			completedUUID: "reply-1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			v1 := []db.Message{
				coretest.DiffTestMsg("pin-complete", 0, "user", "first"),
				coretest.DiffTestMsg("pin-complete", 1, "assistant", "partial"),
				coretest.DiffTestMsg("pin-complete", 2, "user", "last"),
			}
			for i := range v1 {
				v1[i].SourceUUID = tc.sourceUUIDs[i]
			}
			coretest.SeedDiffSession(t, d.DB, "pin-complete", v1)
			ids := coretest.MessageIDsByOrdinal(t, d.DB, "pin-complete")
			_, err := d.PinMessage(t.Context(), "pin-complete", ids[1], nil)
			require.NoError(t, err, "PinMessage")

			v2 := append([]db.Message(nil), v1...)
			v2[1].Content = "partial now complete"
			v2[1].ContentLength = len(v2[1].Content)
			if tc.completedUUID != "" {
				v2[1].SourceUUID = tc.completedUUID
			}
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "pin-complete", v2))

			pins, err := d.ListPinnedMessages(
				t.Context(), "pin-complete", "",
			)
			require.NoError(t, err, "ListPinnedMessages")
			require.Len(t, pins, 1,
				"the completed row must keep its pin")
			assert.Equal(t, 1, pins[0].Ordinal,
				"pin stays on the completed message")
		})
	}
}

func TestReplaceSessionMessagesDropsPinOnAmbiguousChangedRow(t *testing.T) {
	for _, tc := range []struct {
		name        string
		sourceUUIDs []string
	}{
		{
			name:        "empty UUID",
			sourceUUIDs: []string{"", "", ""},
		},
		{
			name:        "duplicate UUID",
			sourceUUIDs: []string{"duplicate", "duplicate", "tail"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			v1 := []db.Message{
				coretest.DiffTestMsg("pin-ambiguous", 0, "user", "first"),
				coretest.DiffTestMsg("pin-ambiguous", 1, "assistant", "pinned"),
				coretest.DiffTestMsg("pin-ambiguous", 2, "user", "last"),
			}
			for i := range v1 {
				v1[i].SourceUUID = tc.sourceUUIDs[i]
			}
			coretest.SeedDiffSession(t, d.DB, "pin-ambiguous", v1)
			ids := coretest.MessageIDsByOrdinal(t, d.DB, "pin-ambiguous")
			_, err := d.PinMessage(t.Context(), "pin-ambiguous", ids[1], nil)
			require.NoError(t, err, "PinMessage")

			v2 := append([]db.Message(nil), v1...)
			v2[1].Content = "unrelated replacement"
			v2[1].ContentLength = len(v2[1].Content)
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "pin-ambiguous", v2))

			pins, err := d.ListPinnedMessages(
				t.Context(), "pin-ambiguous", "",
			)
			require.NoError(t, err, "ListPinnedMessages")
			assert.Empty(t, pins,
				"an ambiguous identity change must not inherit the pin")
		})
	}
}

// A parser that starts keeping native IDs rewrites every stored row with
// only a new source UUID. The rows must stay in place, so pins and notes
// survive, including on system rows that the legacy pin match skips.
func TestReplaceSessionMessagesKeepsRowsThatGainSourceUUIDs(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	const sessionID = "gain-uuid"
	v1 := []db.Message{
		coretest.DiffTestMsg(sessionID, 0, "user", "be brief", func(m *db.Message) { m.IsSystem = true }),
		coretest.DiffTestMsg(sessionID, 1, "user", "question"),
		coretest.DiffTestMsg(sessionID, 2, "assistant", "answer"),
	}
	coretest.SeedDiffSession(t, d.DB, sessionID, v1)
	ids := coretest.MessageIDsByOrdinal(t, d.DB, sessionID)
	note := "keep the prompt"
	_, err := d.PinMessage(t.Context(), sessionID, ids[0], &note)
	require.NoError(t, err)

	v2 := append([]db.Message(nil), v1...)
	for i, id := range []string{"s-1", "u-1", "a-1"} {
		v2[i].SourceUUID = id
	}
	plan, ok := db.PlanSessionMessageDiff(v1, v2)
	require.True(t, ok, "rows that only gain IDs are updated in place")
	assert.Len(t, plan.Updates, 3)
	assert.Empty(t, plan.UnsafePinUpdateIDs)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), sessionID, v2))

	assert.Equal(t, ids, coretest.MessageIDsByOrdinal(t, d.DB, sessionID))
	stored, err := d.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, []string{"s-1", "u-1", "a-1"},
		[]string{stored[0].SourceUUID, stored[1].SourceUUID, stored[2].SourceUUID})
	pins, err := d.ListPinnedMessages(t.Context(), sessionID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, ids[0], pins[0].MessageID)
	require.NotNil(t, pins[0].Note)
	assert.Equal(t, note, *pins[0].Note)
}

func TestWriteSessionBatchStaleDataVersionUpdatesInPlaceWithoutToolRewrite(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.RequireFTS(t, d.DB)
	ctx := t.Context()

	const sessionID = "stale-batch-diff"
	staleVersion := db.CurrentDataVersion() - 1
	obs := []db.ToolObservation{
		{MessageOrdinal: 1, CallIndex: 0, Outcome: "content", Repeat: "none"},
		{MessageOrdinal: 3, CallIndex: 0, Outcome: "content", Repeat: "none"},
	}
	v1 := []db.Message{
		coretest.DiffTestMsg(sessionID, 0, "user", "first user prompt"),
		coretest.DiffTestMsg(sessionID, 1, "assistant", "running check\n[Bash]\n$ echo hi", func(m *db.Message) {
			m.HasToolUse = true
			m.TokenUsage = []byte(`{"input_tokens":10,"output_tokens":5}`)
			m.ToolCalls = []db.ToolCall{{
				ToolName: "Bash", Category: "Bash", ToolUseID: "call-1",
				InputJSON: `{"command":"echo hi"}`, ResultContent: "hi", ResultContentLength: 2,
				ResultEvents: []db.ToolResultEvent{{Source: "tool_result", Status: "ok", Content: "hi", ContentLength: 2}},
			}}
		}),
		coretest.DiffTestMsg(sessionID, 2, "user", "second user prompt"),
		coretest.DiffTestMsg(sessionID, 3, "assistant", "done\n[Read]\nREADME.md", func(m *db.Message) {
			m.HasToolUse = true
			m.TokenUsage = []byte(`{"input_tokens":20,"output_tokens":8}`)
			m.ToolCalls = []db.ToolCall{{
				ToolName: "Read", Category: "Read", ToolUseID: "call-2",
				InputJSON: `{"path":"README.md"}`, ResultContent: "ok", ResultContentLength: 2,
				ResultEvents: []db.ToolResultEvent{{Source: "tool_result", Status: "ok", Content: "ok", ContentLength: 2}},
			}}
		}),
	}
	firstResult, err := d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: sessionID, Project: "proj", Machine: coretest.DefaultMachine, Agent: "codex",
			MessageCount: len(v1), UserMessageCount: 2,
		},
		Messages:        v1,
		Signals:         db.SessionSignalUpdate{ToolObservations: obs},
		DataVersion:     staleVersion,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	require.Equal(t, 1, firstResult.WrittenSessions)

	// Claim higher message and tool_calls rowids with a neighbor so any
	// delete+reinsert of either table visibly reassigns IDs.
	coretest.SeedDiffSession(t, d.DB, "stale-batch-neighbor", []db.Message{
		coretest.DiffTestMsg("stale-batch-neighbor", 0, "assistant", "neighbor", func(m *db.Message) {
			m.HasToolUse = true
			m.ToolCalls = []db.ToolCall{{
				ToolName: "Read", Category: "Read", ToolUseID: "neighbor-call",
			}}
		}),
	})

	msgIDsBefore := coretest.MessageIDsByOrdinal(t, d.DB, sessionID)
	require.Len(t, msgIDsBefore, 4)
	note := "keep pin across stale upgrade"
	_, err = d.PinMessage(ctx, sessionID, msgIDsBefore[1], &note)
	require.NoError(t, err)

	readToolIDs := func() map[string]int64 {
		rows, qerr := d.Reader().Query(ctx,
			"SELECT tool_use_id, id FROM tool_calls WHERE session_id = ?", sessionID)
		require.NoError(t, qerr)
		defer rows.Close()
		out := map[string]int64{}
		for rows.Next() {
			var useID string
			var id int64
			require.NoError(t, rows.Scan(&useID, &id))
			out[useID] = id
		}
		require.NoError(t, rows.Err())
		return out
	}
	toolIDsBefore := readToolIDs()
	require.Len(t, toolIDsBefore, 2)

	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, terr := tx.ExecContext(ctx, `
			CREATE TEMP TRIGGER reject_wide_message_update
			BEFORE UPDATE OF content, ordinal, role, content_length ON messages
			BEGIN
				SELECT RAISE(ABORT, 'expected narrow dialogue/token_usage UPDATE');
			END`)
		return terr
	}))
	t.Cleanup(func() {
		_, _ = d.Writer().Exec(context.WithoutCancel(ctx), "DROP TRIGGER IF EXISTS temp.reject_wide_message_update")
	})
	schemaBefore := readSchemaVersion(t, d)

	// Upgrade all 4 messages (>50%) with new dialogue_text and token_usage while
	// keeping content, role, and tool calls identical. Clone ToolCalls with nil
	// observations to match a freshly parsed session; ReplaceMessages is false
	// with ReplaceIfStale true to verify stale full-parse promotion uses the
	// in-place diff path without rewriting unchanged tool calls.
	v2 := make([]db.Message, len(v1))
	for i, m := range v1 {
		if len(m.ToolCalls) > 0 {
			calls := make([]db.ToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				tc.ObservedOutcome = nil
				tc.ObservedRepeat = nil
				tc.SequenceEnding = nil
				if len(tc.ResultEvents) > 0 {
					tc.ResultEvents = append([]db.ToolResultEvent(nil), tc.ResultEvents...)
				}
				calls[j] = tc
			}
			m.ToolCalls = calls
		}
		v2[i] = m
	}
	userDialogue0 := "first user prompt"
	asstDialogue1 := "running check uniqueupgradeword"
	userDialogue2 := "second user prompt"
	asstDialogue3 := "done"
	v2[0].DialogueText = &userDialogue0
	v2[1].DialogueText = &asstDialogue1
	v2[1].TokenUsage = []byte(`{"input_tokens":10,"output_tokens":15,"cache_read_input_tokens":4}`)
	v2[2].DialogueText = &userDialogue2
	v2[3].DialogueText = &asstDialogue3
	v2[3].TokenUsage = []byte(`{"input_tokens":20,"output_tokens":18,"cache_read_input_tokens":6}`)

	upgradeResult, err := d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: sessionID, Project: "proj", Machine: coretest.DefaultMachine, Agent: "codex",
			MessageCount: len(v2), UserMessageCount: 2,
		},
		Messages:        v2,
		Signals:         db.SessionSignalUpdate{ToolObservations: obs},
		DataVersion:     db.CurrentDataVersion(),
		ReplaceMessages: false,
		ReplaceIfStale:  true,
	}})
	require.NoError(t, err)
	require.Equal(t, 1, upgradeResult.WrittenSessions)

	assert.Equal(t, msgIDsBefore, coretest.MessageIDsByOrdinal(t, d.DB, sessionID),
		"stale batch upgrade should update rows in place and keep message rowids")
	assert.Equal(t, toolIDsBefore, readToolIDs(),
		"unchanged tool calls should not be deleted and reinserted")
	assert.Equal(t, schemaBefore, readSchemaVersion(t, d),
		"in-place batch upgrade should not bump schema_version")

	pins, err := d.ListPinnedMessages(ctx, sessionID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, msgIDsBefore[1], pins[0].MessageID)

	var storedOutputTokens int
	require.NoError(t, d.Reader().QueryRow(ctx,
		"SELECT usage_output_tokens FROM messages WHERE id = ?", msgIDsBefore[1],
	).Scan(&storedOutputTokens))
	assert.Equal(t, 15, storedOutputTokens, "usage_output_tokens should update with token_usage")

	var ftsHits int
	require.NoError(t, d.Reader().QueryRow(ctx,
		"SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'uniqueupgradeword'",
	).Scan(&ftsHits))
	assert.Equal(t, 1, ftsHits, "FTS index should reflect updated dialogue_text")
}

func TestWriteSessionBatchStalePartialWritePreservesOmittedMessagesAndPins(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		incoming []db.Message
		wantLen  int
	}{
		{
			name:     "append_only_keeps_earlier_rows",
			incoming: []db.Message{coretest.DiffTestMsg("stale-partial", 2, "user", "new turn")},
			wantLen:  3,
		},
		{
			name:     "metadata_only_keeps_all_rows",
			incoming: nil,
			wantLen:  2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d := testDB(t)
			const sessionID = "stale-partial"
			initial := []db.Message{
				coretest.DiffTestMsg(sessionID, 0, "user", "original prompt"),
				coretest.DiffTestMsg(sessionID, 1, "assistant", "original reply"),
			}
			first, err := d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{
				Session: db.Session{
					ID: sessionID, Project: "proj", Machine: coretest.DefaultMachine, Agent: "chatgpt",
					MessageCount: len(initial), UserMessageCount: 1,
				},
				Messages:        initial,
				DataVersion:     db.CurrentDataVersion() - 1,
				ReplaceMessages: true,
			}})
			require.NoError(t, err)
			require.Equal(t, 1, first.WrittenSessions)

			idsBefore := coretest.MessageIDsByOrdinal(t, d.DB, sessionID)
			note := "pin on original prompt"
			_, err = d.PinMessage(ctx, sessionID, idsBefore[0], &note)
			require.NoError(t, err)

			res, err := d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{
				Session: db.Session{
					ID: sessionID, Project: "proj", Machine: coretest.DefaultMachine, Agent: "chatgpt",
					MessageCount: tc.wantLen, UserMessageCount: 1,
				},
				Messages:        tc.incoming,
				DataVersion:     db.CurrentDataVersion(),
				ReplaceMessages: false,
				ReplaceIfStale:  false,
			}})
			require.NoError(t, err)
			require.Equal(t, 1, res.WrittenSessions)

			got, err := d.GetAllMessages(ctx, sessionID)
			require.NoError(t, err)
			require.Len(t, got, tc.wantLen)
			assert.Equal(t, "original prompt", got[0].Content)
			assert.Equal(t, "original reply", got[1].Content)

			idsAfter := coretest.MessageIDsByOrdinal(t, d.DB, sessionID)
			assert.Equal(t, idsBefore[0], idsAfter[0])
			assert.Equal(t, idsBefore[1], idsAfter[1])

			pins, err := d.ListPinnedMessages(ctx, sessionID, "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, idsBefore[0], pins[0].MessageID)
		})
	}
}
