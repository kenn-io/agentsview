package db_test

import (
	"fmt"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestLateResultBatchWithinSQLiteVariableLimit(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s1", "project-a")
	coretest.InsertMessages(t, d, db.Message{
		SessionID: "s1", Ordinal: 0, Role: "assistant",
		ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "exec_command", Category: "Bash"}},
	})
	conn, err := d.Writer().Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).SetLimit(sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, 999)
		return nil
	}))
	require.NoError(t, conn.Close())

	// All events belong to one call and one summary participant. Chunking
	// must preserve the first occurrence and the latest result across batches.
	events := make([]db.ToolResultEvent, 350)
	for i := range events {
		events[i] = db.ToolResultEvent{Content: fmt.Sprintf("result %d", i), Source: "function_call_output"}
	}
	_, err = d.WriteSessionIncremental(t.Context(), "s1", nil, db.IncrementalSessionUpdate{
		MsgCount: 1, NextOrdinal: 1,
		ToolCallResultUpdates: []db.ToolCallResultUpdate{{
			ToolUseID: "call", Position: db.ToolCallPosition{}, Events: events,
		}},
	})
	require.NoError(t, err)
	msgs, err := d.GetAllMessages(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Len(t, msgs[0].ToolCalls, 1)
	call := msgs[0].ToolCalls[0]
	assert.Len(t, call.ResultEvents, 350)
	assert.Equal(t, "result 349", call.ResultContent)
	var first, latest int
	require.NoError(t, d.Reader().QueryRow(t.Context(), `
		SELECT first_event_index, latest_event_index
		FROM tool_call_occurrence_agent_state
		WHERE session_id = 's1' AND message_ordinal = 0 AND call_index = 0 AND agent_id = ''`,
	).Scan(&first, &latest))
	assert.Equal(t, 0, first)
	assert.Equal(t, 349, latest)
}

func TestLateResultAgentBackfillWithinSQLiteVariableLimit(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s1", "project-a")
	events := make([]db.ToolResultEvent, 350)
	for i := range events {
		events[i] = db.ToolResultEvent{
			AgentID: fmt.Sprintf("agent-%03d", i), Content: "original",
			Source: "wait_output", EventIndex: i,
		}
		db.PrepareToolResultEvent(&events[i])
	}
	coretest.InsertMessages(t, d, db.Message{
		SessionID: "s1", Ordinal: 0, Role: "assistant",
		ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "wait_agent", ResultEvents: events}},
	})
	conn, err := d.Writer().Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).SetLimit(sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, 999)
		return nil
	}))
	require.NoError(t, conn.Close())

	_, err = d.WriteSessionIncremental(t.Context(), "s1", nil, db.IncrementalSessionUpdate{
		MsgCount: 1, NextOrdinal: 1,
		ToolCallResultUpdates: []db.ToolCallResultUpdate{{
			ToolUseID: "call", Position: db.ToolCallPosition{},
			Events: []db.ToolResultEvent{{AgentID: "agent-000", Content: "updated", Source: "wait_output"}},
		}},
	})
	require.NoError(t, err)
	msgs, err := d.GetAllMessages(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Len(t, msgs[0].ToolCalls, 1)
	call := msgs[0].ToolCalls[0]
	assert.Len(t, call.ResultEvents, 351)
	assert.Contains(t, call.ResultContent, "agent-000:\nupdated\n\nagent-001:\noriginal")
	var first, latest, participants int
	require.NoError(t, d.Reader().QueryRow(t.Context(), `
		SELECT first_event_index, latest_event_index
		FROM tool_call_occurrence_agent_state
		WHERE session_id = 's1' AND message_ordinal = 0 AND call_index = 0 AND agent_id = 'agent-000'`,
	).Scan(&first, &latest))
	require.NoError(t, d.Reader().QueryRow(t.Context(), `
		SELECT COUNT(*) FROM tool_call_occurrence_agent_state WHERE session_id = 's1'`,
	).Scan(&participants))
	assert.Equal(t, 0, first)
	assert.Equal(t, 350, latest)
	assert.Equal(t, 350, participants)
}

func TestWriteSessionIncrementalPreservesRawResultContract(t *testing.T) {
	for _, tt := range []struct {
		name        string
		contents    []string
		blocked     bool
		wantSummary string
		wantLength  int
		wantCount   int
		wantUnknown bool
	}{
		{"image_then_sanitized", []string{"[image]", "\x00"}, false, "", 0, 2, true},
		{"whitespace", []string{"useful", " \t"}, false, "useful", 6, 2, false},
		{"first_participant", []string{" \t", "useful", " "}, false, "useful", 6, 3, false},
		{"all_blank", []string{" ", "\t"}, false, "", 0, 2, false},
		{"sanitized_participant", []string{"\x00", "text"}, false, "text", 4, 2, false},
		{"control_identity", []string{"x\x01", "x\x02"}, false, "x", 1, 2, false},
		{"blocked_identity", []string{"yy", "zz"}, true, "", 2, 2, false},
		{"blocked_whitespace", []string{"useful", " \t"}, true, "", 6, 2, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := coretest.Open(t)
			coretest.InsertSession(t, d, "s1", "proj")
			coretest.InsertMessages(t, d, db.Message{
				SessionID: "s1", Ordinal: 0, Role: "assistant",
				HasToolUse: true, ToolCalls: []db.ToolCall{{
					SessionID: "s1",
					ToolName:  "exec_command", Category: "Bash", ToolUseID: "call",
				}},
			})
			for _, content := range tt.contents {
				_, err := d.WriteSessionIncremental(t.Context(), "s1", nil, db.IncrementalSessionUpdate{
					MsgCount: 1, NextOrdinal: 1,
					BlockedResultCategories: map[string]bool{"Bash": tt.blocked},
					ToolCallResultUpdates: []db.ToolCallResultUpdate{{
						ToolUseID: "call", Position: db.ToolCallPosition{},
						Events: []db.ToolResultEvent{{ToolUseID: "call", Source: "function_call_output", Content: content, ContentLength: len(content)}},
					}},
				})
				require.NoError(t, err)
			}
			msgs, err := d.GetAllMessages(t.Context(), "s1")
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			require.Len(t, msgs[0].ToolCalls, 1)
			call := msgs[0].ToolCalls[0]
			assert.Equal(t, tt.wantSummary, call.ResultContent)
			assert.Equal(t, tt.wantLength, call.ResultContentLength)
			assert.Len(t, call.ResultEvents, tt.wantCount)
			tx, err := d.Writer().Begin(t.Context())
			require.NoError(t, err)
			facts, err := db.NewSignalTxQueryForTest(tx, "s1").ToolCallsByPosition(t.Context(), []db.ToolCallPosition{{}})
			require.NoError(t, err)
			require.Len(t, facts, 1)
			assert.Equal(t, tt.wantUnknown, facts[0].ResultContentUnknown)
			require.NoError(t, tx.Rollback())
		})
	}
}

func TestLateResultKeepsRawAnonymousParticipation(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s1", "proj")
	coretest.InsertMessages(t, d, db.Message{
		SessionID: "s1", Ordinal: 0, Role: "assistant",
		HasToolUse: true, ToolCalls: []db.ToolCall{{
			SessionID: "s1",
			ToolName:  "exec_command", Category: "Bash", ToolUseID: "call",
		}},
	})
	for _, event := range []db.ToolResultEvent{{AgentID: "a", Content: "named"}, {Content: "\x01"}} {
		_, err := d.WriteSessionIncremental(t.Context(), "s1", nil, db.IncrementalSessionUpdate{
			MsgCount: 1, NextOrdinal: 1,
			ToolCallResultUpdates: []db.ToolCallResultUpdate{{
				ToolUseID: "call", Position: db.ToolCallPosition{},
				Events: []db.ToolResultEvent{event},
			}},
		})
		require.NoError(t, err)
	}
	msgs, err := d.GetAllMessages(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Len(t, msgs[0].ToolCalls, 1)
	assert.Equal(t, "named\n\n", msgs[0].ToolCalls[0].ResultContent)
	assert.Equal(t, 7, msgs[0].ToolCalls[0].ResultContentLength)
}

func TestLateResultRequiresMetadataForArchivedEvents(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s1", "proj")
	coretest.InsertMessages(t, d, db.Message{
		SessionID: "s1", Ordinal: 0, Role: "assistant",
		HasToolUse: true, ToolCalls: []db.ToolCall{{
			SessionID: "s1",
			ToolName:  "exec_command", Category: "Bash", ToolUseID: "call",
			ResultContent: "old",
			ResultEvents:  []db.ToolResultEvent{{ToolUseID: "call", Content: "old", ContentLength: 3}},
		}},
	})
	missing, err := d.HasMissingToolResultMetadata(t.Context(), "s1", []db.ToolCallPosition{{}})
	require.NoError(t, err)
	assert.True(t, missing, "the source must be reparsed before a late update")
	missing, err = d.HasMissingToolResultMetadata(t.Context(), "s1", []db.ToolCallPosition{{MessageOrdinal: 1}})
	require.NoError(t, err)
	assert.False(t, missing, "other call occurrences do not force a reparse")
	tx, err := d.Writer().Begin(t.Context())
	require.NoError(t, err)
	require.NoError(t, db.EnsureToolCallAgentStateTx(t.Context(), tx, "s1", db.ToolCallPosition{}))
	require.NoError(t, tx.Commit())
	_, err = d.WriteSessionIncremental(t.Context(), "s1", nil, db.IncrementalSessionUpdate{
		MsgCount: 1, NextOrdinal: 1,
		ToolCallResultUpdates: []db.ToolCallResultUpdate{{
			ToolUseID: "call", Position: db.ToolCallPosition{},
			Events: []db.ToolResultEvent{{Content: "new"}},
		}},
	})
	require.ErrorIs(t, err, db.ErrToolResultMetadataMissing)
	msgs, err := d.GetAllMessages(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Len(t, msgs[0].ToolCalls, 1)
	assert.Equal(t, "old", msgs[0].ToolCalls[0].ResultContent)
	assert.Len(t, msgs[0].ToolCalls[0].ResultEvents, 1)
}

func TestLateResultIdentitySurvivesTranscriptReplacement(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s1", "proj")
	event := db.ToolResultEvent{ToolUseID: "call", Content: "x\x01", ContentLength: 2}
	db.PrepareToolResultEvent(&event)
	call := db.ToolCall{
		SessionID: "s1",
		ToolName:  "exec_command", Category: "Bash", ToolUseID: "call",
		ResultContent: "x\x01", ResultContentLength: 2,
		ResultEvents: []db.ToolResultEvent{event},
	}
	db.SanitizeToolCall(&call)
	require.NoError(t, d.ReplaceSessionContent(t.Context(), "s1", []db.Message{{
		SessionID: "s1", Ordinal: 0, Role: "assistant",
		HasToolUse: true, ToolCalls: []db.ToolCall{call},
	}}, db.SessionSignalUpdate{}, nil))
	missing, err := d.HasMissingToolResultMetadata(t.Context(), "s1", []db.ToolCallPosition{{}})
	require.NoError(t, err)
	assert.False(t, missing, "known raw metadata allows incremental append")
	msgs, err := d.GetAllMessages(t.Context(), "s1")
	require.NoError(t, err)
	rev, err := d.TranscriptRevision(t.Context(), "s1")
	require.NoError(t, err)
	require.NoError(t, d.ReplaceSessionContent(t.Context(), "s1", msgs, db.SessionSignalUpdate{}, nil))
	after, err := d.TranscriptRevision(t.Context(), "s1")
	require.NoError(t, err)
	assert.Equal(t, rev, after, "replacing the same stored transcript preserves revision")
	for _, content := range []string{"x\x02", "x\x01"} {
		_, err = d.WriteSessionIncremental(t.Context(), "s1", nil, db.IncrementalSessionUpdate{
			MsgCount: 1, NextOrdinal: 1,
			ToolCallResultUpdates: []db.ToolCallResultUpdate{{
				ToolUseID: "call", Position: db.ToolCallPosition{},
				Events: []db.ToolResultEvent{{Content: content}},
			}},
		})
		require.NoError(t, err)
	}
	msgs, err = d.GetAllMessages(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Len(t, msgs[0].ToolCalls, 1)
	assert.Len(t, msgs[0].ToolCalls[0].ResultEvents, 2, "raw identity survives sanitation, archive loading, and no-op replacement")
	assert.Equal(t, "x", msgs[0].ToolCalls[0].ResultContent)
}

func TestRepeatedResultFillsMissingSubagentIdentity(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "parent", "project-a")
	events := []db.ToolResultEvent{
		{Content: "done", Source: "tool_result", EventIndex: 0},
		{Content: "done", Source: "tool_result", EventIndex: 1},
		{Content: "done", Source: "tool_result", EventIndex: 2, SubagentSessionID: "agent-other"},
	}
	for i := range events {
		db.PrepareToolResultEvent(&events[i])
	}
	coretest.InsertMessages(t, d, db.Message{
		SessionID: "parent", Ordinal: 0, Role: "assistant",
		ToolCalls: []db.ToolCall{{
			ToolUseID: "call", ToolName: "Agent", Category: "Task", ResultEvents: events,
		}},
	})
	before, err := d.TranscriptRevision(t.Context(), "parent")
	require.NoError(t, err)
	for _, step := range []struct {
		child   string
		changed bool
	}{{"", false}, {"agent-child", true}, {"agent-child", false}} {
		_, err = d.WriteSessionIncremental(t.Context(), "parent", nil, db.IncrementalSessionUpdate{
			MsgCount: 1, NextOrdinal: 1,
			ToolCallResultUpdates: []db.ToolCallResultUpdate{{
				ToolUseID: "call", Events: []db.ToolResultEvent{{
					Content: "done", Source: "tool_result", SubagentSessionID: step.child,
				}},
			}},
		})
		require.NoError(t, err)
		messages, err := d.GetAllMessages(t.Context(), "parent")
		require.NoError(t, err)
		require.Len(t, messages, 1)
		require.Len(t, messages[0].ToolCalls, 1)
		call := messages[0].ToolCalls[0]
		require.Len(t, call.ResultEvents, 3, "link updates must not add result events")
		assert.Equal(t, step.child, call.ResultEvents[0].SubagentSessionID)
		assert.Equal(t, step.child, call.ResultEvents[1].SubagentSessionID)
		assert.Equal(t, "agent-other", call.ResultEvents[2].SubagentSessionID)
		after, err := d.TranscriptRevision(t.Context(), "parent")
		require.NoError(t, err)
		if step.changed {
			assert.NotEqual(t, before, after, "metadata-only updates refresh exports")
		} else {
			assert.Equal(t, before, after, "replay without new identity is a no-op")
		}
		before = after
	}
}
