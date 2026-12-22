package db

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
)

func diffTestMsg(
	sessionID string, ord int, role, content string,
	mut ...func(*Message),
) Message {
	m := Message{
		SessionID:     sessionID,
		Ordinal:       ord,
		Role:          role,
		Content:       content,
		Timestamp:     "2026-06-20T10:00:00Z",
		ContentLength: len(content),
	}
	for _, f := range mut {
		f(&m)
	}
	return m
}

func seedDiffSession(
	t *testing.T, d *DB, sessionID string, msgs []Message,
) {
	t.Helper()
	require.NoError(t, d.UpsertSession(t.Context(), Session{
		ID:      sessionID,
		Project: "proj",
		Machine: defaultMachine,
		Agent:   defaultAgent,
	}), "seed session %s", sessionID)
	require.NoError(t, d.InsertMessages(t.Context(), msgs),
		"seed messages for %s", sessionID)
}

func messageIDsByOrdinal(
	t *testing.T, d *DB, sessionID string,
) map[int]int64 {
	t.Helper()

	rows, err := d.getReader().Query(t.Context(),
		"SELECT ordinal, id FROM messages WHERE session_id = ?",
		sessionID,
	)
	require.NoError(t, err)
	defer rows.Close()
	out := make(map[int]int64)
	for rows.Next() {
		var ord int
		var id int64
		require.NoError(t, rows.Scan(&ord, &id))
		out[ord] = id
	}
	require.NoError(t, rows.Err())
	return out
}

// TestReplaceSessionMessagesUpdatesChangedRowsInPlace verifies the
// streaming chunk-merge shape: a replace whose new message set only
// extends the stored tail and appends must keep the rowids of every
// stored message — unchanged rows untouched, the merged tail updated
// in place — instead of delete+reinserting the whole session.
func TestReplaceSessionMessagesUpdatesChangedRowsInPlace(t *testing.T) {
	d := testDB(t)

	v1 := []Message{
		diffTestMsg("diff-a", 0, "user", "hello there"),
		diffTestMsg("diff-a", 1, "assistant", "partial chunk",
			func(m *Message) {
				m.ClaudeMessageID = "m1"
				m.ToolCalls = []ToolCall{{
					ToolName: "Bash",
					Category: "execution",
					ResultEvents: []ToolResultEvent{{
						Source: "result", Status: "ok",
						Content: "one",
					}},
				}}
			}),
	}
	seedDiffSession(t, d, "diff-a", v1)
	// A second session claims MAX(id), so a delete+reinsert of
	// diff-a would visibly reassign its rowids.
	seedDiffSession(t, d, "diff-b", []Message{
		diffTestMsg("diff-b", 0, "user", "other session"),
	})
	before := messageIDsByOrdinal(t, d, "diff-a")
	require.Len(t, before, 2)

	v2 := []Message{
		v1[0],
		diffTestMsg("diff-a", 1, "assistant",
			"partial chunk plus merged tail zqmergetoken",
			func(m *Message) {
				m.ClaudeMessageID = "m1"
				m.ToolCalls = v1[1].ToolCalls
			}),
		diffTestMsg("diff-a", 2, "assistant", "follow-up"),
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "diff-a", v2))

	after := messageIDsByOrdinal(t, d, "diff-a")
	require.Len(t, after, 3)
	assert.Equal(t, before[0], after[0],
		"unchanged row must keep its rowid")
	assert.Equal(t, before[1], after[1],
		"merged tail row must be updated in place, not reinserted")

	msgs, err := d.GetAllMessages(t.Context(), "diff-a")
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	assert.Contains(t, msgs[1].Content, "zqmergetoken",
		"merged content must be persisted")

	if d.HasFTS(t.Context()) {
		var n int
		require.NoError(t, d.getReader().QueryRow(t.Context(),
			`SELECT count(*) FROM messages_fts
			 WHERE messages_fts MATCH 'zqmergetoken'`,
		).Scan(&n))
		assert.Equal(t, 1, n,
			"FTS index must cover the updated row content")
	}
}

// TestReplaceSessionMessagesDiffMatchesFullReplace checks that the
// stored state after replacing v1 with v2 is identical (modulo
// rowids) to inserting v2 from scratch, across shapes that exercise
// the in-place diff, the append path, and the full-replace
// fallbacks (truncation, wholesale rewrites).
func TestReplaceSessionMessagesDiffMatchesFullReplace(t *testing.T) {
	base := func(sid string) []Message {
		return []Message{
			diffTestMsg(sid, 0, "user", "question",
				func(m *Message) {
					m.ToolCalls = []ToolCall{{
						ToolName:  "Read",
						Category:  "file",
						InputJSON: `{"path":"a.go"}`,
					}}
				}),
			diffTestMsg(sid, 1, "assistant", "partial answer",
				func(m *Message) {
					m.ClaudeMessageID = "m1"
					m.ContextTokens = 100
					m.HasContextTokens = true
					m.ToolCalls = []ToolCall{{
						ToolName:  "Task",
						Category:  "agent",
						ToolUseID: "tu1",
						ResultEvents: []ToolResultEvent{{
							Source: "progress", Status: "running",
							Content: "spawning",
						}},
					}}
				}),
		}
	}

	cases := []struct {
		name string
		v2   func(sid string) []Message
	}{
		{"identical no-op", func(sid string) []Message {
			return base(sid)
		}},
		{"chunk merge tail plus append", func(sid string) []Message {
			msgs := base(sid)
			msgs[1].Content = "partial answer now completed"
			msgs[1].ContentLength = len(msgs[1].Content)
			return append(msgs, diffTestMsg(sid, 2, "user", "thanks"))
		}},
		{"subagent linkage event appended", func(sid string) []Message {
			msgs := base(sid)
			tc := &msgs[1].ToolCalls[0]
			tc.SubagentSessionID = "sub-1"
			tc.ResultEvents = append(tc.ResultEvents, ToolResultEvent{
				Source: "result", Status: "ok",
				Content: "done", AgentID: "agent-9",
			})
			return msgs
		}},
		{"token fields updated", func(sid string) []Message {
			msgs := base(sid)
			msgs[1].OutputTokens = 42
			msgs[1].HasOutputTokens = true
			return msgs
		}},
		{"tool input changed", func(sid string) []Message {
			msgs := base(sid)
			msgs[0].ToolCalls[0].InputJSON = `{"path":"b.go"}`
			return msgs
		}},
		{"truncated", func(sid string) []Message {
			return base(sid)[:1]
		}},
		{"wholesale rewrite", func(sid string) []Message {
			msgs := base(sid)
			for i := range msgs {
				msgs[i].Content = "rewritten " + msgs[i].Content
				msgs[i].ContentLength = len(msgs[i].Content)
			}
			return msgs
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := testDB(t)
			seedDiffSession(t, got, "par", base("par"))
			require.NoError(t, got.ReplaceSessionMessages(t.Context(), "par", tc.v2("par")))

			want := testDB(t)
			seedDiffSession(t, want, "par", tc.v2("par"))

			gotMsgs, err := got.GetAllMessages(
				t.Context(), "par",
			)
			require.NoError(t, err)
			wantMsgs, err := want.GetAllMessages(
				t.Context(), "par",
			)
			require.NoError(t, err)
			assert.Equal(t,
				stripRowIdentity(wantMsgs), stripRowIdentity(gotMsgs),
				"replaced state must match a from-scratch insert")
		})
	}
}

// stripRowIdentity zeroes rowid-derived fields so state comparisons
// ignore legitimately different id allocations.
func stripRowIdentity(msgs []Message) []Message {
	out := append([]Message(nil), msgs...)
	for i := range out {
		out[i].ID = 0
		out[i].ToolCalls = append([]ToolCall(nil), out[i].ToolCalls...)
		for j := range out[i].ToolCalls {
			out[i].ToolCalls[j].MessageID = 0
		}
	}
	return out
}

// TestReplaceSessionMessagesKeepsPinOnMergedRow guards pin survival
// through a chunk-merge replace: the pinned tail row is updated, not
// deleted, so its pin must remain.
func TestReplaceSessionMessagesKeepsPinOnMergedRow(t *testing.T) {
	d := testDB(t)
	v1 := []Message{
		diffTestMsg("pin-s", 0, "user", "hello"),
		diffTestMsg("pin-s", 1, "assistant", "partial",
			func(m *Message) { m.SourceUUID = "pin-tail" }),
	}
	seedDiffSession(t, d, "pin-s", v1)
	ids := messageIDsByOrdinal(t, d, "pin-s")
	note := "keep me"
	pinID, err := d.PinMessage(t.Context(), "pin-s", ids[1], &note)
	require.NoError(t, err)
	require.NotZero(t, pinID)

	v2 := []Message{
		v1[0],
		diffTestMsg("pin-s", 1, "assistant", "partial now complete",
			func(m *Message) { m.SourceUUID = "pin-tail" }),
		diffTestMsg("pin-s", 2, "user", "more"),
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "pin-s", v2))

	var n int
	require.NoError(t, d.getReader().QueryRow(t.Context(),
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
			v1 := []Message{
				diffTestMsg("pin-complete", 0, "user", "first"),
				diffTestMsg("pin-complete", 1, "assistant", "partial"),
				diffTestMsg("pin-complete", 2, "user", "last"),
			}
			for i := range v1 {
				v1[i].SourceUUID = tc.sourceUUIDs[i]
			}
			seedDiffSession(t, d, "pin-complete", v1)
			ids := messageIDsByOrdinal(t, d, "pin-complete")
			_, err := d.PinMessage(t.Context(), "pin-complete", ids[1], nil)
			require.NoError(t, err, "PinMessage")

			v2 := append([]Message(nil), v1...)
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

// A reply stored without a native ID keeps its pin when a later batch
// rewrite completes its text and names it.
func TestWriteSessionBatchKeepsPinOnCompletedReplyGainingUUID(t *testing.T) {
	d := testDB(t)
	v1 := []Message{
		diffTestMsg("pin-batch", 0, "user", "first"),
		diffTestMsg("pin-batch", 1, "assistant", "partial"),
	}
	seedDiffSession(t, d, "pin-batch", v1)
	ids := messageIDsByOrdinal(t, d, "pin-batch")
	_, err := d.PinMessage(t.Context(), "pin-batch", ids[1], nil)
	require.NoError(t, err, "PinMessage")
	session, err := d.GetSessionFull(t.Context(), "pin-batch")
	require.NoError(t, err, "GetSessionFull")

	v2 := append([]Message(nil), v1...)
	v2[1].Content = "partial now complete"
	v2[1].ContentLength = len(v2[1].Content)
	v2[1].SourceUUID = "reply-1"
	_, err = d.WriteSessionBatch([]SessionBatchWrite{{
		Session: *session, Messages: v2,
		DataVersion: CurrentDataVersion(), ReplaceMessages: true,
	}})
	require.NoError(t, err, "WriteSessionBatch")

	pins, err := d.ListPinnedMessages(t.Context(), "pin-batch", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1, "the completed reply must keep its pin")
	assert.Equal(t, 1, pins[0].Ordinal)
}

// A reply that only shares the pinned text as a prefix must not take the pin
// from the reply that still holds that text.
func TestReplaceSessionMessagesKeepsPinOnUnchangedReplyWhenExtensionTakesOrdinal(t *testing.T) {
	d := testDB(t)
	v1 := []Message{
		diffTestMsg("pin-moved", 0, "user", "first"),
		diffTestMsg("pin-moved", 1, "assistant", "Done."),
		diffTestMsg("pin-moved", 2, "user", "last"),
	}
	seedDiffSession(t, d, "pin-moved", v1)
	ids := messageIDsByOrdinal(t, d, "pin-moved")
	_, err := d.PinMessage(t.Context(), "pin-moved", ids[1], nil)
	require.NoError(t, err, "PinMessage")

	// Earlier rows appear, so most stored ordinals change and the session
	// is rewritten.
	v2 := []Message{
		diffTestMsg("pin-moved", 0, "user", "zeroth"),
		diffTestMsg("pin-moved", 1, "assistant", "Done. Also fixed the tests.",
			func(m *Message) { m.SourceUUID = "reply-earlier" }),
		diffTestMsg("pin-moved", 2, "user", "first"),
		diffTestMsg("pin-moved", 3, "assistant", "Done.",
			func(m *Message) { m.SourceUUID = "reply-pinned" }),
		diffTestMsg("pin-moved", 4, "user", "last"),
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "pin-moved", v2))

	pins, err := d.ListPinnedMessages(t.Context(), "pin-moved", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1, "the unchanged reply must keep its pin")
	assert.Equal(t, 3, pins[0].Ordinal)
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
			v1 := []Message{
				diffTestMsg("pin-ambiguous", 0, "user", "first"),
				diffTestMsg("pin-ambiguous", 1, "assistant", "pinned"),
				diffTestMsg("pin-ambiguous", 2, "user", "last"),
			}
			for i := range v1 {
				v1[i].SourceUUID = tc.sourceUUIDs[i]
			}
			seedDiffSession(t, d, "pin-ambiguous", v1)
			ids := messageIDsByOrdinal(t, d, "pin-ambiguous")
			_, err := d.PinMessage(t.Context(), "pin-ambiguous", ids[1], nil)
			require.NoError(t, err, "PinMessage")

			v2 := append([]Message(nil), v1...)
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

func TestMessagePinIdentityStableRequiresSameUniqueUUID(t *testing.T) {
	old := diffTestMsg("pin-identity", 1, "assistant", "old content",
		func(m *Message) { m.SourceUUID = "uuid-old" })
	incoming := diffTestMsg(
		"pin-identity", 1, "assistant", "replacement content",
		func(m *Message) { m.SourceUUID = "uuid-new" },
	)

	assert.False(t, messagePinIdentityStable(
		old, incoming,
		map[string]int{"uuid-old": 1},
		map[string]int{"uuid-new": 1},
	), "different unique UUIDs are different pin identities")
}

func TestIsTextExtension(t *testing.T) {
	for _, tt := range []struct {
		stored, incoming string
		want             bool
	}{
		{"", "x", false},
		{"ab", "ab", false},
		{"ab", "abc", true},
		{"abc", "ab", false},
		{"ab", "aXb", false},
		{"héllo", "héllo wörld", true},
	} {
		assert.Equal(t, tt.want, IsTextExtension(tt.stored, tt.incoming),
			"IsTextExtension(%q, %q)", tt.stored, tt.incoming)
	}
}

func TestRestoresImages(t *testing.T) {
	const missing = "[image unavailable]"
	const link = "![image](asset://0123.png)"
	for _, tt := range []struct {
		name, stored, incoming string
		want                   bool
	}{
		{"restores one image", "look\n" + missing, "look\n" + link, true},
		{"restores one of two", missing + "\n" + missing, link + "\n" + missing, true},
		{"keeps an already stored image", link + "\n" + missing, link + "\n" + link, true},
		{"unchanged", "look\n" + missing, "look\n" + missing, false},
		{"no placeholder", "look", "look\n" + link, false},
		{"text also changed", "look\n" + missing, "changed\n" + link, false},
		{"loses an image", "look\n" + link, "look\n" + missing, false},
		{"not an asset link", "look\n" + missing, "look\n![image](https://example.com/a.png)", false},
		{"restores one and loses another", missing + "\n" + link, link + "\n" + missing, false},
		{"changes a stored link", link + "\n" + missing, "![image](asset://4567.png)\n" + link, false},
		{"moves text across an image", "a" + missing + "b", "ab" + link, false},
		{"adds an image", missing, link + "\n" + link, false},
		{"text after the last image changed", missing + " end", link + " fin", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, RestoresImages(tt.stored, tt.incoming))
		})
	}
	assert.True(t, CompletesText("look\n"+missing, "look\n"+link), "restored images complete text")
	assert.True(t, CompletesText("look", "look more"), "extensions complete text")
	assert.False(t, CompletesText("look", "changed"))
}

func TestCompletesStoredText(t *testing.T) {
	for _, tt := range []struct {
		name, stored string
		incoming     Message
		want         bool
	}{
		{"stored is the earlier parse", "raw <Entity value=\"x\"/>", Message{Content: "raw x", PriorContent: "raw <Entity value=\"x\"/>"}, true},
		{"earlier parse extends stored", `Use <Entity value="x"/>`, Message{Content: "Use x today.", PriorContent: `Use <Entity value="x"/> today.`}, true},
		{"earlier parse changed the stored prefix", `Use <Entity value="y"/>`, Message{Content: "Use x today.", PriorContent: `Use <Entity value="x"/> today.`}, false},
		{"empty stored with earlier parse", "", Message{Content: "Use x today.", PriorContent: `Use <Entity value="x"/> today.`}, false},
		{"earlier parse extends stored but current parse is unchanged", "Use x", Message{Content: "Use x", PriorContent: "Use x<Divider/>"}, false},
		{"no prior text", "raw", Message{Content: "clean"}, false},
		{"incoming extends stored text", "start", Message{Content: "start and finish"}, true},
		{"stored differs from the earlier parse", "other", Message{Content: "clean", PriorContent: "raw"}, false},
		{"already the current parse", "clean", Message{Content: "clean", PriorContent: "clean"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, CompletesStoredText(tt.stored, tt.incoming))
		})
	}
}

// A parser that starts keeping native IDs rewrites every stored row with
// only a new source UUID. The rows must stay in place, so pins and notes
// survive, including on system rows that the legacy pin match skips.
func TestReplaceSessionMessagesKeepsRowsThatGainSourceUUIDs(t *testing.T) {
	d := testDB(t)
	const sessionID = "gain-uuid"
	v1 := []Message{
		diffTestMsg(sessionID, 0, "user", "be brief", func(m *Message) { m.IsSystem = true }),
		diffTestMsg(sessionID, 1, "user", "question"),
		diffTestMsg(sessionID, 2, "assistant", "answer"),
	}
	seedDiffSession(t, d, sessionID, v1)
	ids := messageIDsByOrdinal(t, d, sessionID)
	note := "keep the prompt"
	_, err := d.PinMessage(t.Context(), sessionID, ids[0], &note)
	require.NoError(t, err)

	v2 := append([]Message(nil), v1...)
	for i, id := range []string{"s-1", "u-1", "a-1"} {
		v2[i].SourceUUID = id
	}
	plan, ok := planSessionMessageDiff(v1, v2)
	require.True(t, ok, "rows that only gain IDs are updated in place")
	assert.Len(t, plan.updates, 3)
	assert.Empty(t, plan.unsafePinUpdateIDs)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), sessionID, v2))

	assert.Equal(t, ids, messageIDsByOrdinal(t, d, sessionID))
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

func TestPlanSessionMessageDiffRejectsSharedGainedSourceUUID(t *testing.T) {
	v1 := []Message{
		diffTestMsg("s", 0, "user", "question"),
		diffTestMsg("s", 1, "assistant", "answer"),
	}
	v2 := append([]Message(nil), v1...)
	v2[0].SourceUUID = "shared"
	v2[1].SourceUUID = "shared"
	_, ok := planSessionMessageDiff(v1, v2)
	assert.False(t, ok, "an ID used twice identifies neither row")
}

func TestPlanSessionMessageDiffRejectsOrdinalShiftingRewrite(t *testing.T) {
	v1 := []Message{
		diffTestMsg("s", 0, "user", "first prompt"),
		diffTestMsg("s", 1, "assistant", "first reply"),
		diffTestMsg("s", 2, "user", "second prompt"),
	}
	v2 := []Message{
		diffTestMsg("s", 0, "user", "completely different prompt"),
		diffTestMsg("s", 1, "assistant", "completely different reply"),
		diffTestMsg("s", 2, "user", "second prompt"),
	}
	_, ok := planSessionMessageDiff(v1, v2)
	assert.False(t, ok, "replacing body text on >50%% of rows should fall back to full replace")
}

func TestWriteSessionBatchStaleDataVersionUpdatesInPlaceWithoutToolRewrite(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	requireFTS(t, d)
	ctx := t.Context()

	const sessionID = "stale-batch-diff"
	staleVersion := CurrentDataVersion() - 1
	obs := []ToolObservation{
		{MessageOrdinal: 1, CallIndex: 0, Outcome: "content", Repeat: "none"},
		{MessageOrdinal: 3, CallIndex: 0, Outcome: "content", Repeat: "none"},
	}
	v1 := []Message{
		diffTestMsg(sessionID, 0, "user", "first user prompt"),
		diffTestMsg(sessionID, 1, "assistant", "running check\n[Bash]\n$ echo hi", func(m *Message) {
			m.HasToolUse = true
			m.TokenUsage = []byte(`{"input_tokens":10,"output_tokens":5}`)
			m.ToolCalls = []ToolCall{{
				ToolName: "Bash", Category: "Bash", ToolUseID: "call-1",
				InputJSON: `{"command":"echo hi"}`, ResultContent: "hi", ResultContentLength: 2,
				ResultEvents: []ToolResultEvent{{Source: "tool_result", Status: "ok", Content: "hi", ContentLength: 2}},
			}}
		}),
		diffTestMsg(sessionID, 2, "user", "second user prompt"),
		diffTestMsg(sessionID, 3, "assistant", "done\n[Read]\nREADME.md", func(m *Message) {
			m.HasToolUse = true
			m.TokenUsage = []byte(`{"input_tokens":20,"output_tokens":8}`)
			m.ToolCalls = []ToolCall{{
				ToolName: "Read", Category: "Read", ToolUseID: "call-2",
				InputJSON: `{"path":"README.md"}`, ResultContent: "ok", ResultContentLength: 2,
				ResultEvents: []ToolResultEvent{{Source: "tool_result", Status: "ok", Content: "ok", ContentLength: 2}},
			}}
		}),
	}
	firstResult, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
		Session: Session{
			ID: sessionID, Project: "proj", Machine: defaultMachine, Agent: "codex",
			MessageCount: len(v1), UserMessageCount: 2,
		},
		Messages:        v1,
		Signals:         SessionSignalUpdate{ToolObservations: obs},
		DataVersion:     staleVersion,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	require.Equal(t, 1, firstResult.WrittenSessions)

	// Claim higher message and tool_calls rowids with a neighbor so any
	// delete+reinsert of either table visibly reassigns IDs.
	seedDiffSession(t, d, "stale-batch-neighbor", []Message{
		diffTestMsg("stale-batch-neighbor", 0, "assistant", "neighbor", func(m *Message) {
			m.HasToolUse = true
			m.ToolCalls = []ToolCall{{
				ToolName: "Read", Category: "Read", ToolUseID: "neighbor-call",
			}}
		}),
	})

	msgIDsBefore := messageIDsByOrdinal(t, d, sessionID)
	require.Len(t, msgIDsBefore, 4)
	note := "keep pin across stale upgrade"
	_, err = d.PinMessage(ctx, sessionID, msgIDsBefore[1], &note)
	require.NoError(t, err)

	readToolIDs := func() map[string]int64 {
		rows, qerr := d.getReader().Query(ctx,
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
		_, _ = d.getWriter().Exec(context.WithoutCancel(ctx), "DROP TRIGGER IF EXISTS temp.reject_wide_message_update")
	})
	schemaBefore := readSchemaVersion(t, d)

	// Upgrade all 4 messages (>50%) with new dialogue_text and token_usage while
	// keeping content, role, and tool calls identical. Clone ToolCalls with nil
	// observations to match a freshly parsed session; ReplaceMessages is false
	// with ReplaceIfStale true to verify stale full-parse promotion uses the
	// in-place diff path without rewriting unchanged tool calls.
	v2 := make([]Message, len(v1))
	for i, m := range v1 {
		if len(m.ToolCalls) > 0 {
			calls := make([]ToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				tc.ObservedOutcome = nil
				tc.ObservedRepeat = nil
				tc.SequenceEnding = nil
				if len(tc.ResultEvents) > 0 {
					tc.ResultEvents = append([]ToolResultEvent(nil), tc.ResultEvents...)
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

	upgradeResult, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
		Session: Session{
			ID: sessionID, Project: "proj", Machine: defaultMachine, Agent: "codex",
			MessageCount: len(v2), UserMessageCount: 2,
		},
		Messages:        v2,
		Signals:         SessionSignalUpdate{ToolObservations: obs},
		DataVersion:     CurrentDataVersion(),
		ReplaceMessages: false,
		ReplaceIfStale:  true,
	}})
	require.NoError(t, err)
	require.Equal(t, 1, upgradeResult.WrittenSessions)

	assert.Equal(t, msgIDsBefore, messageIDsByOrdinal(t, d, sessionID),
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
	require.NoError(t, d.getReader().QueryRow(ctx,
		"SELECT usage_output_tokens FROM messages WHERE id = ?", msgIDsBefore[1],
	).Scan(&storedOutputTokens))
	assert.Equal(t, 15, storedOutputTokens, "usage_output_tokens should update with token_usage")

	var ftsHits int
	require.NoError(t, d.getReader().QueryRow(ctx,
		"SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'uniqueupgradeword'",
	).Scan(&ftsHits))
	assert.Equal(t, 1, ftsHits, "FTS index should reflect updated dialogue_text")
}

func TestWriteSessionBatchInPlaceDiffWritesRepositoryTouches(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	const sessionID = "diff-repo-touches"
	baseMsg := diffTestMsg(sessionID, 0, "assistant", "reading file", func(m *Message) {
		m.HasToolUse = true
		m.ToolCalls = []ToolCall{{
			ToolName: "Read", Category: "Read", ToolUseID: "call-touch",
			InputJSON: `{"path":"README.md"}`,
		}}
	})
	_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
		Session:         Session{ID: sessionID, Project: "proj", Machine: defaultMachine, Agent: "codex", MessageCount: 1},
		Messages:        []Message{baseMsg},
		DataVersion:     CurrentDataVersion() - 1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)

	withTouches := baseMsg
	withTouches.ToolCalls = []ToolCall{{
		ToolName: "Read", Category: "Read", ToolUseID: "call-touch",
		InputJSON: `{"path":"README.md"}`, RepositoryTouches: testTouch("app"),
	}}
	res, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
		Session:         Session{ID: sessionID, Project: "proj", Machine: defaultMachine, Agent: "codex", MessageCount: 1},
		Messages:        []Message{withTouches},
		DataVersion:     CurrentDataVersion(),
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	require.Equal(t, 1, res.WrittenSessions)

	var storedTouches string
	require.NoError(t, d.getReader().QueryRow(ctx,
		"SELECT COALESCE(repository_touches, '') FROM tool_calls WHERE session_id = ?", sessionID,
	).Scan(&storedTouches))
	assert.NotEmpty(t, storedTouches, "in-place diff must persist newly observed repository_touches")
}

func TestWriteSessionBatchStalePartialWritePreservesOmittedMessagesAndPins(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		incoming []Message
		wantLen  int
	}{
		{
			name:     "append_only_keeps_earlier_rows",
			incoming: []Message{diffTestMsg("stale-partial", 2, "user", "new turn")},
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
			initial := []Message{
				diffTestMsg(sessionID, 0, "user", "original prompt"),
				diffTestMsg(sessionID, 1, "assistant", "original reply"),
			}
			first, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
				Session: Session{
					ID: sessionID, Project: "proj", Machine: defaultMachine, Agent: "chatgpt",
					MessageCount: len(initial), UserMessageCount: 1,
				},
				Messages:        initial,
				DataVersion:     CurrentDataVersion() - 1,
				ReplaceMessages: true,
			}})
			require.NoError(t, err)
			require.Equal(t, 1, first.WrittenSessions)

			idsBefore := messageIDsByOrdinal(t, d, sessionID)
			note := "pin on original prompt"
			_, err = d.PinMessage(ctx, sessionID, idsBefore[0], &note)
			require.NoError(t, err)

			res, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
				Session: Session{
					ID: sessionID, Project: "proj", Machine: defaultMachine, Agent: "chatgpt",
					MessageCount: tc.wantLen, UserMessageCount: 1,
				},
				Messages:        tc.incoming,
				DataVersion:     CurrentDataVersion(),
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

			idsAfter := messageIDsByOrdinal(t, d, sessionID)
			assert.Equal(t, idsBefore[0], idsAfter[0])
			assert.Equal(t, idsBefore[1], idsAfter[1])

			pins, err := d.ListPinnedMessages(ctx, sessionID, "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, idsBefore[0], pins[0].MessageID)
		})
	}
}

func seedToolSignalSession(t *testing.T, d *DB, id string) SessionBatchWrite {
	t.Helper()
	w := SessionBatchWrite{
		Session: Session{
			ID: id, Project: "proj", Machine: defaultMachine,
			Agent: "codex", MessageCount: 3, UserMessageCount: 1,
		},
		Messages: []Message{
			diffTestMsg(id, 0, "user", "run command"),
			diffTestMsg(id, 1, "assistant", "running", func(m *Message) {
				m.HasToolUse = true
				m.ToolCalls = []ToolCall{{
					ToolName: "Bash", Category: "Bash", ToolUseID: "tu-1",
					ResultContent: "out", ResultContentLength: 3,
				}}
			}),
			diffTestMsg(id, 2, "assistant", "done"),
		},
		DataVersion:     CurrentDataVersion() - 1,
		ReplaceMessages: true,
	}
	_, err := d.WriteSessionBatchAtomic(t.Context(), []SessionBatchWrite{w})
	require.NoError(t, err)
	_, err = d.getWriter().Exec(t.Context(),
		`UPDATE tool_calls SET observed_outcome='content', observed_repeat='none', sequence_ending='x' WHERE session_id=?`,
		id,
	)
	require.NoError(t, err)
	return w
}

func TestIdenticalRewriteWithoutObservationsPreservesToolSignals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		run  func(t *testing.T, d *DB, w SessionBatchWrite)
	}{
		{
			name: "ReplaceSessionMessages",
			run: func(t *testing.T, d *DB, w SessionBatchWrite) {
				t.Helper()
				require.NoError(t, d.ReplaceSessionMessages(t.Context(), w.Session.ID, w.Messages))
			},
		},
		{
			name: "ReplaceSessionMessagesWithToolResultImages",
			run: func(t *testing.T, d *DB, w SessionBatchWrite) {
				t.Helper()
				require.NoError(t, d.ReplaceSessionMessagesWithToolResultImages(
					t.Context(), w.Session.ID, w.Messages, config.ToolResultImagesKeep,
				))
			},
		},
		{
			name: "WriteSessionBatchAtomic_SkipSignalUpdates",
			run: func(t *testing.T, d *DB, w SessionBatchWrite) {
				t.Helper()
				w.SkipSignalUpdates = true
				w.DataVersion = CurrentDataVersion()
				_, err := d.WriteSessionBatchAtomic(t.Context(), []SessionBatchWrite{w})
				require.NoError(t, err)
			},
		},
		{
			name: "WriteSessionBatchAtomic_NilObservations",
			run: func(t *testing.T, d *DB, w SessionBatchWrite) {
				t.Helper()
				w.SkipSignalUpdates = false
				w.Signals.ToolObservations = nil
				w.DataVersion = CurrentDataVersion()
				_, err := d.WriteSessionBatchAtomic(t.Context(), []SessionBatchWrite{w})
				require.NoError(t, err)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d := testDB(t)
			w1 := seedToolSignalSession(t, d, "s1")
			// Seed a second session so s1's tool_calls.id is not the max rowid.
			_ = seedToolSignalSession(t, d, "s2")

			var toolIDBefore int64
			require.NoError(t, d.getReader().QueryRow(ctx,
				`SELECT id FROM tool_calls WHERE session_id = ?`, "s1",
			).Scan(&toolIDBefore))

			tc.run(t, d, w1)

			var toolIDAfter int64
			var outcome, repeat, seqEnd sql.NullString
			require.NoError(t, d.getReader().QueryRow(ctx,
				`SELECT id, observed_outcome, observed_repeat, sequence_ending FROM tool_calls WHERE session_id = ?`,
				"s1",
			).Scan(&toolIDAfter, &outcome, &repeat, &seqEnd))
			assert.Equal(t, toolIDBefore, toolIDAfter, "unchanged tool call rowid should be preserved")
			assert.Equal(t, sql.NullString{String: "content", Valid: true}, outcome)
			assert.Equal(t, sql.NullString{String: "none", Valid: true}, repeat)
			assert.Equal(t, sql.NullString{String: "x", Valid: true}, seqEnd)
		})
	}
}

func TestInPlaceDiffUpdatesToolObservationsWithoutToolRewrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)

	w1 := seedToolSignalSession(t, d, "s1")
	_ = seedToolSignalSession(t, d, "s2")

	var toolIDBefore int64
	require.NoError(t, d.getReader().QueryRow(ctx,
		`SELECT id FROM tool_calls WHERE session_id = ?`, "s1",
	).Scan(&toolIDBefore))

	// Supplying changed observations on an otherwise identical batch updates
	// the observation columns in place without churning tool_calls.id.
	w1.DataVersion = CurrentDataVersion()
	newEnd := "y"
	w1.Signals.ToolObservations = []ToolObservation{{
		MessageOrdinal: 1, CallIndex: 0,
		Outcome: "errored", Repeat: "repeat", SequenceEnding: &newEnd,
	}}
	_, err := d.WriteSessionBatchAtomic(ctx, []SessionBatchWrite{w1})
	require.NoError(t, err)

	var toolIDAfter int64
	var outcome, repeat, seqEnd sql.NullString
	require.NoError(t, d.getReader().QueryRow(ctx,
		`SELECT id, observed_outcome, observed_repeat, sequence_ending FROM tool_calls WHERE session_id = ?`,
		"s1",
	).Scan(&toolIDAfter, &outcome, &repeat, &seqEnd))
	assert.Equal(t, toolIDBefore, toolIDAfter, "observation update should not delete+reinsert tool_calls")
	assert.Equal(t, sql.NullString{String: "errored", Valid: true}, outcome)
	assert.Equal(t, sql.NullString{String: "repeat", Valid: true}, repeat)
	assert.Equal(t, sql.NullString{String: "y", Valid: true}, seqEnd)

	// An explicit empty (non-nil) observation slice via ReplaceSessionContent
	// clears the stored observations in place without churning tool_calls.id.
	require.NoError(t, d.ReplaceSessionContent(
		ctx, "s1", w1.Messages,
		SessionSignalUpdate{ToolObservations: []ToolObservation{}},
		nil,
	))
	require.NoError(t, d.getReader().QueryRow(ctx,
		`SELECT id, observed_outcome, observed_repeat, sequence_ending FROM tool_calls WHERE session_id = ?`,
		"s1",
	).Scan(&toolIDAfter, &outcome, &repeat, &seqEnd))
	assert.Equal(t, toolIDBefore, toolIDAfter, "clearing observations should keep tool_calls rowid")
	assert.False(t, outcome.Valid)
	assert.False(t, repeat.Valid)
	assert.False(t, seqEnd.Valid)
}

func TestStaleWriteWithRepositoryTouchesSkipsToolCallRewrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)

	w1 := seedToolSignalSession(t, d, "s1")
	_ = seedToolSignalSession(t, d, "s2")

	rawTouches, err := encodeRepositoryTouches(ToolCall{RepositoryTouches: testTouch("app")})
	require.NoError(t, err)
	_, err = d.getWriter().Exec(ctx,
		`UPDATE tool_calls SET repository_touches = ? WHERE session_id = ?`,
		rawTouches, "s1",
	)
	require.NoError(t, err)

	var toolIDBefore int64
	require.NoError(t, d.getReader().QueryRow(ctx,
		`SELECT id FROM tool_calls WHERE session_id = ?`, "s1",
	).Scan(&toolIDBefore))

	w1.ReplaceMessages = false
	w1.ReplaceIfStale = true
	w1.DataVersion = CurrentDataVersion()
	end := "x"
	w1.Signals.ToolObservations = []ToolObservation{{
		MessageOrdinal: 1, CallIndex: 0,
		Outcome: "content", Repeat: "none", SequenceEnding: &end,
	}}
	_, err = d.WriteSessionBatchAtomic(ctx, []SessionBatchWrite{w1})
	require.NoError(t, err)

	var toolIDAfter int64
	var storedTouches string
	require.NoError(t, d.getReader().QueryRow(ctx,
		`SELECT id, COALESCE(repository_touches, '') FROM tool_calls WHERE session_id = ?`,
		"s1",
	).Scan(&toolIDAfter, &storedTouches))
	assert.Equal(t, toolIDBefore, toolIDAfter, "stale write with repository_touches should keep tool_calls rowid")
	assert.Equal(t, rawTouches, storedTouches, "repository_touches should be preserved")
}

func TestWriteSessionBatchReplaceIfStaleClearsStaleCheckpoint(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)

	const sessionID = "stale-claude-checkpoint"
	initial := []Message{
		diffTestMsg(sessionID, 0, "user", "hello"),
		diffTestMsg(sessionID, 1, "assistant", "world"),
	}
	_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
		Session: Session{
			ID: sessionID, Project: "proj", Machine: defaultMachine,
			Agent: "claude", MessageCount: len(initial), UserMessageCount: 1,
		},
		Messages:        initial,
		DataVersion:     CurrentDataVersion() - 1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	require.NoError(t, d.UpsertParserCheckpoint(
		ctx,
		ParserCheckpoint{
			SessionID: sessionID,
			Agent:     "claude",
			FilePath:  "/tmp/stale-claude.jsonl",
			Offset:    128,
		},
		ParserCheckpointBlobs{
			SessionID: sessionID,
			Cursor:    []byte(`{"v":1}`),
		},
	))
	_, foundBefore, err := d.GetParserCheckpoint(ctx, sessionID)
	require.NoError(t, err)
	require.True(t, foundBefore, "seed checkpoint should exist")

	idsBefore := messageIDsByOrdinal(t, d, sessionID)

	// Mimic a Claude batched scoped upgrade: ReplaceMessages is false,
	// ReplaceIfStale is true, Checkpoint is nil, and only dialogue_text
	// updates in place.
	upgraded := append([]Message(nil), initial...)
	upgraded[1].DialogueText = new("world dialogue")
	res, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
		Session: Session{
			ID: sessionID, Project: "proj", Machine: defaultMachine,
			Agent: "claude", MessageCount: len(upgraded), UserMessageCount: 1,
		},
		Messages:        upgraded,
		DataVersion:     CurrentDataVersion(),
		ReplaceMessages: false,
		ReplaceIfStale:  true,
		Checkpoint:      nil,
		CheckpointBlobs: nil,
	}})
	require.NoError(t, err)
	require.Equal(t, 1, res.WrittenSessions)

	assert.Equal(t, idsBefore, messageIDsByOrdinal(t, d, sessionID),
		"stale upgrade should take the in-place diff path")
	_, foundAfter, err := d.GetParserCheckpoint(ctx, sessionID)
	require.NoError(t, err)
	assert.False(t, foundAfter, "stale parser_checkpoints row must be deleted on ReplaceIfStale upgrade")
	_, blobsAfter, err := d.GetParserCheckpointBlobs(ctx, sessionID)
	require.NoError(t, err)
	assert.False(t, blobsAfter, "stale parser_checkpoint_blobs row must be deleted on ReplaceIfStale upgrade")
}
