package db_test

import (
	"slices"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestToolCallsByPositionResultEvidence(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s1", "project-a")
	cases := []struct {
		summary string
		events  []db.ToolResultEvent
		unknown bool
		length  int
	}{
		{"[image]", nil, true, 7},
		{"[image]", []db.ToolResultEvent{{Content: ""}}, false, 7},
		{"", nil, false, 7},
		{"", []db.ToolResultEvent{{Content: ""}}, false, 0},
		{"", []db.ToolResultEvent{{AgentID: " a ", Content: "content"}, {AgentID: "a", Content: "[image]"}, {AgentID: "a", Content: ""}}, true, 0},
	}
	positions := make([]db.ToolCallPosition, len(cases))
	for i, fixture := range cases {
		for j := range fixture.events {
			fixture.events[j].EventIndex = j
		}
		positions[i] = db.ToolCallPosition{MessageOrdinal: i}
		coretest.InsertMessages(t, d, db.Message{SessionID: "s1", Ordinal: i, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", Category: "Read", ResultContent: fixture.summary, ResultContentLength: fixture.length, ResultEvents: fixture.events}}})
	}
	tx, err := d.Writer().Begin(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	facts, err := db.NewSignalTxQueryForTest(tx, "s1").ToolCallsByPosition(t.Context(), positions)
	require.NoError(t, err)
	require.Len(t, facts, len(cases))
	for _, fact := range facts {
		assert.Equal(t, cases[fact.MessageOrdinal].length, fact.ResultContentLength)
		assert.Equal(t, cases[fact.MessageOrdinal].unknown, fact.ResultContentUnknown, "incremental classification %d", fact.MessageOrdinal)
	}
}

func TestToolCallsByPositionWithinSQLiteVariableLimit(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s1", "project-a")
	calls := make([]db.ToolCall, 501)
	positions := make([]db.ToolCallPosition, len(calls))
	for i := range calls {
		calls[i] = db.ToolCall{ToolName: "exec_command", Category: "Bash"}
		positions[i] = db.ToolCallPosition{CallIndex: i}
	}
	coretest.InsertMessages(t, d, db.Message{SessionID: "s1", Ordinal: 0, Role: "assistant", ToolCalls: calls})
	conn, err := d.Writer().Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).SetLimit(sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, 999)
		return nil
	}))
	require.NoError(t, conn.Close())
	tx, err := d.Writer().Begin(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	q := db.NewSignalTxQueryForTest(tx, "s1")
	// Repeating the first position after the chunk boundary must not repeat its fact.
	queryPositions := append(slices.Clone(positions), positions[0])
	facts, err := q.ToolCallsByPosition(t.Context(), queryPositions)
	require.NoError(t, err)
	got := make([]db.ToolCallPosition, len(facts))
	for i, fact := range facts {
		got[i] = db.ToolCallPosition{MessageOrdinal: fact.MessageOrdinal, CallIndex: fact.CallIndex}
	}
	assert.ElementsMatch(t, positions, got)
}

func TestToolCallsByPositionKeepsExactOccurrences(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	for _, sessionID := range []string{"s1", "s2"} {
		coretest.InsertSession(t, d, sessionID, "project-a")
		for ordinal := range 2 {
			coretest.InsertMessages(t, d, db.Message{
				SessionID: sessionID, Ordinal: ordinal, Role: "assistant", HasToolUse: true,
				ToolCalls: []db.ToolCall{
					{SessionID: sessionID, ToolName: "exec_command", Category: "Bash", ToolUseID: "reused", ResultContent: "first"},
					{SessionID: sessionID, ToolName: "exec_command", Category: "Bash", ToolUseID: "reused", ResultContent: "second"},
				},
			})
		}
	}
	tx, err := d.Writer().Begin(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	q := db.NewSignalTxQueryForTest(tx, "s1")
	facts, err := q.ToolCallsByPosition(t.Context(), []db.ToolCallPosition{
		{MessageOrdinal: 1, CallIndex: 0},
		{MessageOrdinal: 0, CallIndex: 1},
		{MessageOrdinal: 0, CallIndex: 1},
		{MessageOrdinal: 9, CallIndex: 0},
	})
	require.NoError(t, err)
	require.Len(t, facts, 2, "repeated positions and other sessions must not add facts")
	got := make(map[db.ToolCallPosition]string)
	for _, fact := range facts {
		got[db.ToolCallPosition{MessageOrdinal: fact.MessageOrdinal, CallIndex: fact.CallIndex}] = fact.ResultContent
	}
	assert.Equal(t, map[db.ToolCallPosition]string{
		{MessageOrdinal: 1, CallIndex: 0}: "first",
		{MessageOrdinal: 0, CallIndex: 1}: "second",
	}, got)
}

func TestWaitOutcomeStatus(t *testing.T) {
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s1", "project-a")
	for i, source := range []string{"wait_output", "subagent_notification"} {
		events := []db.ToolResultEvent{
			{Source: "wait_output", AgentID: "a", Status: "errored", Timestamp: "2026-01-01T00:00:00Z", Content: "failed"},
			{Source: source, AgentID: "b", Status: "completed", Timestamp: "2026-01-01T00:00:01Z", EventIndex: 1, Content: "done"},
		}
		assert.Equal(t, &events[0], db.OutcomeToolResultEvent(events))
		coretest.InsertMessages(t, d, db.Message{SessionID: "s1", Ordinal: i, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "wait", ResultEvents: events}}})
	}
	tx, err := d.Writer().Begin(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	q := db.NewSignalTxQueryForTest(tx, "s1")
	trailing, err := q.TrailingToolCalls(t.Context(), 2)
	require.NoError(t, err)
	positions, err := q.ToolCallsByPosition(t.Context(), []db.ToolCallPosition{{}, {MessageOrdinal: 1}})
	require.NoError(t, err)
	for _, facts := range [][]db.ToolCallSignalFact{trailing, positions} {
		require.Len(t, facts, 2)
		for _, fact := range facts {
			assert.Equal(t, "errored", fact.EventStatus)
		}
	}
}

func TestWaitOutcomeRecovery(t *testing.T) {
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s1", "project-a")
	events := []db.ToolResultEvent{
		{Source: "wait_output", AgentID: "a", Status: "errored", Content: "failed"},
		{Source: "subagent_notification", AgentID: "a", Status: "completed", EventIndex: 1, Content: "done"},
	}
	assert.Equal(t, &events[1], db.OutcomeToolResultEvent(events))
	coretest.InsertMessages(t, d, db.Message{SessionID: "s1", Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "wait", ResultEvents: events}}})
	tx, err := d.Writer().Begin(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	q := db.NewSignalTxQueryForTest(tx, "s1")
	facts, err := q.TrailingToolCalls(t.Context(), 1)
	require.NoError(t, err)
	require.Len(t, facts, 1)
	assert.Equal(t, "completed", facts[0].EventStatus)
}
