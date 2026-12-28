package db_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// TestReplaceSessionMessagesUpdatesChangedRowsInPlace verifies the
// streaming chunk-merge shape: a replace whose new message set only
// extends the stored tail and appends must keep the rowids of every
// stored message — unchanged rows untouched, the merged tail updated
// in place — instead of delete+reinserting the whole session.
func TestReplaceSessionMessagesUpdatesChangedRowsInPlace(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)

	v1 := []db.Message{
		coretest.DiffTestMsg("diff-a", 0, "user", "hello there"),
		coretest.DiffTestMsg("diff-a", 1, "assistant", "partial chunk",
			func(m *db.Message) {
				m.ClaudeMessageID = "m1"
				m.ToolCalls = []db.ToolCall{{
					ToolName: "Bash",
					Category: "execution",
					ResultEvents: []db.ToolResultEvent{{
						Source: "result", Status: "ok",
						Content: "one",
					}},
				}}
			}),
	}
	coretest.SeedDiffSession(t, d, "diff-a", v1)
	// A second session claims MAX(id), so a delete+reinsert of
	// diff-a would visibly reassign its rowids.
	coretest.SeedDiffSession(t, d, "diff-b", []db.Message{
		coretest.DiffTestMsg("diff-b", 0, "user", "other session"),
	})
	before := coretest.MessageIDsByOrdinal(t, d, "diff-a")
	require.Len(t, before, 2)

	v2 := []db.Message{
		v1[0],
		coretest.DiffTestMsg("diff-a", 1, "assistant",
			"partial chunk plus merged tail zqmergetoken",
			func(m *db.Message) {
				m.ClaudeMessageID = "m1"
				m.ToolCalls = v1[1].ToolCalls
			}),
		coretest.DiffTestMsg("diff-a", 2, "assistant", "follow-up"),
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "diff-a", v2))

	after := coretest.MessageIDsByOrdinal(t, d, "diff-a")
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
		require.NoError(t, d.Reader().QueryRow(t.Context(),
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
	base := func(sid string) []db.Message {
		return []db.Message{
			coretest.DiffTestMsg(sid, 0, "user", "question",
				func(m *db.Message) {
					m.ToolCalls = []db.ToolCall{{
						ToolName:  "Read",
						Category:  "file",
						InputJSON: `{"path":"a.go"}`,
					}}
				}),
			coretest.DiffTestMsg(sid, 1, "assistant", "partial answer",
				func(m *db.Message) {
					m.ClaudeMessageID = "m1"
					m.ContextTokens = 100
					m.HasContextTokens = true
					m.ToolCalls = []db.ToolCall{{
						ToolName:  "Task",
						Category:  "agent",
						ToolUseID: "tu1",
						ResultEvents: []db.ToolResultEvent{{
							Source: "progress", Status: "running",
							Content: "spawning",
						}},
					}}
				}),
		}
	}

	cases := []struct {
		name string
		v2   func(sid string) []db.Message
	}{
		{"identical no-op", func(sid string) []db.Message {
			return base(sid)
		}},
		{"chunk merge tail plus append", func(sid string) []db.Message {
			msgs := base(sid)
			msgs[1].Content = "partial answer now completed"
			msgs[1].ContentLength = len(msgs[1].Content)
			return append(msgs, coretest.DiffTestMsg(sid, 2, "user", "thanks"))
		}},
		{"subagent linkage event appended", func(sid string) []db.Message {
			msgs := base(sid)
			tc := &msgs[1].ToolCalls[0]
			tc.SubagentSessionID = "sub-1"
			tc.ResultEvents = append(tc.ResultEvents, db.ToolResultEvent{
				Source: "result", Status: "ok",
				Content: "done", AgentID: "agent-9",
			})
			return msgs
		}},
		{"token fields updated", func(sid string) []db.Message {
			msgs := base(sid)
			msgs[1].OutputTokens = 42
			msgs[1].HasOutputTokens = true
			return msgs
		}},
		{"tool input changed", func(sid string) []db.Message {
			msgs := base(sid)
			msgs[0].ToolCalls[0].InputJSON = `{"path":"b.go"}`
			return msgs
		}},
		{"truncated", func(sid string) []db.Message {
			return base(sid)[:1]
		}},
		{"wholesale rewrite", func(sid string) []db.Message {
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
			got := coretest.Open(t)
			coretest.SeedDiffSession(t, got, "par", base("par"))
			require.NoError(t, got.ReplaceSessionMessages(t.Context(), "par", tc.v2("par")))

			want := coretest.Open(t)
			coretest.SeedDiffSession(t, want, "par", tc.v2("par"))

			gotMsgs, err := got.GetAllMessages(
				t.Context(), "par",
			)
			require.NoError(t, err)
			wantMsgs, err := want.GetAllMessages(
				t.Context(), "par",
			)
			require.NoError(t, err)
			assert.Equal(t,
				coretest.StripRowIdentity(wantMsgs), coretest.StripRowIdentity(gotMsgs),
				"replaced state must match a from-scratch insert")
		})
	}
}

func TestMessagePinIdentityStableRequiresSameUniqueUUID(t *testing.T) {
	t.Parallel()
	old := coretest.DiffTestMsg("pin-identity", 1, "assistant", "old content",
		func(m *db.Message) { m.SourceUUID = "uuid-old" })
	incoming := coretest.DiffTestMsg(
		"pin-identity", 1, "assistant", "replacement content",
		func(m *db.Message) { m.SourceUUID = "uuid-new" },
	)

	assert.False(t, db.MessagePinIdentityStableForTest(
		old, incoming,
		map[string]int{"uuid-old": 1},
		map[string]int{"uuid-new": 1},
	), "different unique UUIDs are different pin identities")
}

func TestIsTextExtension(t *testing.T) {
	t.Parallel()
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
		assert.Equal(t, tt.want, db.IsTextExtension(tt.stored, tt.incoming),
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
			assert.Equal(t, tt.want, db.RestoresImages(tt.stored, tt.incoming))
		})
	}
	assert.True(t, db.CompletesText("look\n"+missing, "look\n"+link), "restored images complete text")
	assert.True(t, db.CompletesText("look", "look more"), "extensions complete text")
	assert.False(t, db.CompletesText("look", "changed"))
}

func TestCompletesStoredText(t *testing.T) {
	for _, tt := range []struct {
		name, stored string
		incoming     db.Message
		want         bool
	}{
		{"stored is the earlier parse", "raw <Entity value=\"x\"/>", db.Message{Content: "raw x", PriorContent: "raw <Entity value=\"x\"/>"}, true},
		{"earlier parse extends stored", `Use <Entity value="x"/>`, db.Message{Content: "Use x today.", PriorContent: `Use <Entity value="x"/> today.`}, true},
		{"earlier parse changed the stored prefix", `Use <Entity value="y"/>`, db.Message{Content: "Use x today.", PriorContent: `Use <Entity value="x"/> today.`}, false},
		{"empty stored with earlier parse", "", db.Message{Content: "Use x today.", PriorContent: `Use <Entity value="x"/> today.`}, false},
		{"earlier parse extends stored but current parse is unchanged", "Use x", db.Message{Content: "Use x", PriorContent: "Use x<Divider/>"}, false},
		{"no prior text", "raw", db.Message{Content: "clean"}, false},
		{"structured code changed", "Hello...", db.Message{Role: "assistant", Content: "Hello…"}, false},
		{"incoming extends stored text", "start", db.Message{Content: "start and finish"}, true},
		{"stored differs from the earlier parse", "other", db.Message{Content: "clean", PriorContent: "raw"}, false},
		{"already the current parse", "clean", db.Message{Content: "clean", PriorContent: "clean"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, db.CompletesStoredText(tt.stored, tt.incoming))
		})
	}
}

func TestPlanSessionMessageDiffRejectsSharedGainedSourceUUID(t *testing.T) {
	t.Parallel()
	v1 := []db.Message{
		coretest.DiffTestMsg("s", 0, "user", "question"),
		coretest.DiffTestMsg("s", 1, "assistant", "answer"),
	}
	v2 := append([]db.Message(nil), v1...)
	v2[0].SourceUUID = "shared"
	v2[1].SourceUUID = "shared"
	_, ok := db.PlanSessionMessageDiff(v1, v2)
	assert.False(t, ok, "an ID used twice identifies neither row")
}

func TestPlanSessionMessageDiffRejectsOrdinalShiftingRewrite(t *testing.T) {
	t.Parallel()
	v1 := []db.Message{
		coretest.DiffTestMsg("s", 0, "user", "first prompt"),
		coretest.DiffTestMsg("s", 1, "assistant", "first reply"),
		coretest.DiffTestMsg("s", 2, "user", "second prompt"),
	}
	v2 := []db.Message{
		coretest.DiffTestMsg("s", 0, "user", "completely different prompt"),
		coretest.DiffTestMsg("s", 1, "assistant", "completely different reply"),
		coretest.DiffTestMsg("s", 2, "user", "second prompt"),
	}
	_, ok := db.PlanSessionMessageDiff(v1, v2)
	assert.False(t, ok, "replacing body text on >50%% of rows should fall back to full replace")
}

func TestWriteSessionBatchInPlaceDiffWritesRepositoryTouches(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()

	const sessionID = "diff-repo-touches"
	baseMsg := coretest.DiffTestMsg(sessionID, 0, "assistant", "reading file", func(m *db.Message) {
		m.HasToolUse = true
		m.ToolCalls = []db.ToolCall{{
			ToolName: "Read", Category: "Read", ToolUseID: "call-touch",
			InputJSON: `{"path":"README.md"}`,
		}}
	})
	_, err := d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{
		Session:         db.Session{ID: sessionID, Project: "proj", Machine: coretest.DefaultMachine, Agent: "codex", MessageCount: 1},
		Messages:        []db.Message{baseMsg},
		DataVersion:     db.CurrentDataVersion() - 1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)

	withTouches := baseMsg
	withTouches.ToolCalls = []db.ToolCall{{
		ToolName: "Read", Category: "Read", ToolUseID: "call-touch",
		InputJSON: `{"path":"README.md"}`, RepositoryTouches: coretest.TestTouch("app"),
	}}
	res, err := d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{
		Session:         db.Session{ID: sessionID, Project: "proj", Machine: coretest.DefaultMachine, Agent: "codex", MessageCount: 1},
		Messages:        []db.Message{withTouches},
		DataVersion:     db.CurrentDataVersion(),
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	require.Equal(t, 1, res.WrittenSessions)

	var storedTouches string
	require.NoError(t, d.Reader().QueryRow(ctx,
		"SELECT COALESCE(repository_touches, '') FROM tool_calls WHERE session_id = ?", sessionID,
	).Scan(&storedTouches))
	assert.NotEmpty(t, storedTouches, "in-place diff must persist newly observed repository_touches")
}

func seedToolSignalSession(t *testing.T, d *db.DB, id string) db.SessionBatchWrite {
	t.Helper()
	w := db.SessionBatchWrite{
		Session: db.Session{
			ID: id, Project: "proj", Machine: coretest.DefaultMachine,
			Agent: "codex", MessageCount: 3, UserMessageCount: 1,
		},
		Messages: []db.Message{
			coretest.DiffTestMsg(id, 0, "user", "run command"),
			coretest.DiffTestMsg(id, 1, "assistant", "running", func(m *db.Message) {
				m.HasToolUse = true
				m.ToolCalls = []db.ToolCall{{
					ToolName: "Bash", Category: "Bash", ToolUseID: "tu-1",
					ResultContent: "out", ResultContentLength: 3,
				}}
			}),
			coretest.DiffTestMsg(id, 2, "assistant", "done"),
		},
		DataVersion:     db.CurrentDataVersion() - 1,
		ReplaceMessages: true,
	}
	_, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{w})
	require.NoError(t, err)
	_, err = d.Writer().Exec(t.Context(),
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
		run  func(t *testing.T, d *db.DB, w db.SessionBatchWrite)
	}{
		{
			name: "ReplaceSessionMessages",
			run: func(t *testing.T, d *db.DB, w db.SessionBatchWrite) {
				t.Helper()
				require.NoError(t, d.ReplaceSessionMessages(t.Context(), w.Session.ID, w.Messages))
			},
		},
		{
			name: "ReplaceSessionMessagesWithToolResultImages",
			run: func(t *testing.T, d *db.DB, w db.SessionBatchWrite) {
				t.Helper()
				require.NoError(t, d.ReplaceSessionMessagesWithToolResultImages(
					t.Context(), w.Session.ID, w.Messages, config.ToolResultImagesKeep,
				))
			},
		},
		{
			name: "WriteSessionBatchAtomic_SkipSignalUpdates",
			run: func(t *testing.T, d *db.DB, w db.SessionBatchWrite) {
				t.Helper()
				w.SkipSignalUpdates = true
				w.DataVersion = db.CurrentDataVersion()
				_, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{w})
				require.NoError(t, err)
			},
		},
		{
			name: "WriteSessionBatchAtomic_NilObservations",
			run: func(t *testing.T, d *db.DB, w db.SessionBatchWrite) {
				t.Helper()
				w.SkipSignalUpdates = false
				w.Signals.ToolObservations = nil
				w.DataVersion = db.CurrentDataVersion()
				_, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{w})
				require.NoError(t, err)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d := coretest.Open(t)
			w1 := seedToolSignalSession(t, d, "s1")
			// Seed a second session so s1's tool_calls.id is not the max rowid.
			_ = seedToolSignalSession(t, d, "s2")

			var toolIDBefore int64
			require.NoError(t, d.Reader().QueryRow(ctx,
				`SELECT id FROM tool_calls WHERE session_id = ?`, "s1",
			).Scan(&toolIDBefore))

			tc.run(t, d, w1)

			var toolIDAfter int64
			var outcome, repeat, seqEnd sql.NullString
			require.NoError(t, d.Reader().QueryRow(ctx,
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
	d := coretest.Open(t)

	w1 := seedToolSignalSession(t, d, "s1")
	_ = seedToolSignalSession(t, d, "s2")

	var toolIDBefore int64
	require.NoError(t, d.Reader().QueryRow(ctx,
		`SELECT id FROM tool_calls WHERE session_id = ?`, "s1",
	).Scan(&toolIDBefore))

	// Supplying changed observations on an otherwise identical batch updates
	// the observation columns in place without churning tool_calls.id.
	w1.DataVersion = db.CurrentDataVersion()
	newEnd := "y"
	w1.Signals.ToolObservations = []db.ToolObservation{{
		MessageOrdinal: 1, CallIndex: 0,
		Outcome: "errored", Repeat: "repeat", SequenceEnding: &newEnd,
	}}
	_, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{w1})
	require.NoError(t, err)

	var toolIDAfter int64
	var outcome, repeat, seqEnd sql.NullString
	require.NoError(t, d.Reader().QueryRow(ctx,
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
		db.SessionSignalUpdate{ToolObservations: []db.ToolObservation{}},
		nil,
	))
	require.NoError(t, d.Reader().QueryRow(ctx,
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
	d := coretest.Open(t)

	w1 := seedToolSignalSession(t, d, "s1")
	_ = seedToolSignalSession(t, d, "s2")

	rawTouches, err := db.EncodeRepositoryTouches(db.ToolCall{RepositoryTouches: coretest.TestTouch("app")})
	require.NoError(t, err)
	_, err = d.Writer().Exec(ctx,
		`UPDATE tool_calls SET repository_touches = ? WHERE session_id = ?`,
		rawTouches, "s1",
	)
	require.NoError(t, err)

	var toolIDBefore int64
	require.NoError(t, d.Reader().QueryRow(ctx,
		`SELECT id FROM tool_calls WHERE session_id = ?`, "s1",
	).Scan(&toolIDBefore))

	w1.ReplaceMessages = false
	w1.ReplaceIfStale = true
	w1.DataVersion = db.CurrentDataVersion()
	end := "x"
	w1.Signals.ToolObservations = []db.ToolObservation{{
		MessageOrdinal: 1, CallIndex: 0,
		Outcome: "content", Repeat: "none", SequenceEnding: &end,
	}}
	_, err = d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{w1})
	require.NoError(t, err)

	var toolIDAfter int64
	var storedTouches string
	require.NoError(t, d.Reader().QueryRow(ctx,
		`SELECT id, COALESCE(repository_touches, '') FROM tool_calls WHERE session_id = ?`,
		"s1",
	).Scan(&toolIDAfter, &storedTouches))
	assert.Equal(t, toolIDBefore, toolIDAfter, "stale write with repository_touches should keep tool_calls rowid")
	assert.Equal(t, rawTouches, storedTouches, "repository_touches should be preserved")
}

func TestWriteSessionBatchReplaceIfStaleClearsStaleCheckpoint(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := coretest.Open(t)

	const sessionID = "stale-claude-checkpoint"
	initial := []db.Message{
		coretest.DiffTestMsg(sessionID, 0, "user", "hello"),
		coretest.DiffTestMsg(sessionID, 1, "assistant", "world"),
	}
	_, err := d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: sessionID, Project: "proj", Machine: coretest.DefaultMachine,
			Agent: "claude", MessageCount: len(initial), UserMessageCount: 1,
		},
		Messages:        initial,
		DataVersion:     db.CurrentDataVersion() - 1,
		ReplaceMessages: true,
	}})
	require.NoError(t, err)
	require.NoError(t, d.UpsertParserCheckpoint(
		ctx,
		db.ParserCheckpoint{
			SessionID: sessionID,
			Agent:     "claude",
			FilePath:  "/tmp/stale-claude.jsonl",
			Offset:    128,
		},
		db.ParserCheckpointBlobs{
			SessionID: sessionID,
			Cursor:    []byte(`{"v":1}`),
		},
	))
	_, foundBefore, err := d.GetParserCheckpoint(ctx, sessionID)
	require.NoError(t, err)
	require.True(t, foundBefore, "seed checkpoint should exist")

	idsBefore := coretest.MessageIDsByOrdinal(t, d, sessionID)

	// Mimic a Claude batched scoped upgrade: ReplaceMessages is false,
	// ReplaceIfStale is true, Checkpoint is nil, and only dialogue_text
	// updates in place.
	upgraded := append([]db.Message(nil), initial...)
	upgraded[1].DialogueText = new("world dialogue")
	res, err := d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: sessionID, Project: "proj", Machine: coretest.DefaultMachine,
			Agent: "claude", MessageCount: len(upgraded), UserMessageCount: 1,
		},
		Messages:        upgraded,
		DataVersion:     db.CurrentDataVersion(),
		ReplaceMessages: false,
		ReplaceIfStale:  true,
		Checkpoint:      nil,
		CheckpointBlobs: nil,
	}})
	require.NoError(t, err)
	require.Equal(t, 1, res.WrittenSessions)

	assert.Equal(t, idsBefore, coretest.MessageIDsByOrdinal(t, d, sessionID),
		"stale upgrade should take the in-place diff path")
	_, foundAfter, err := d.GetParserCheckpoint(ctx, sessionID)
	require.NoError(t, err)
	assert.False(t, foundAfter, "stale parser_checkpoints row must be deleted on ReplaceIfStale upgrade")
	_, blobsAfter, err := d.GetParserCheckpointBlobs(ctx, sessionID)
	require.NoError(t, err)
	assert.False(t, blobsAfter, "stale parser_checkpoint_blobs row must be deleted on ReplaceIfStale upgrade")
}
