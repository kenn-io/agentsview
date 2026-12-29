package sync_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/almafixture"
	"go.kenn.io/agentsview/internal/sync"
)

func newAlmaSyncEngine(t *testing.T, root string) (*sync.Engine, *archivedb.DB) {
	t.Helper()
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAlma: {root}},
		Machine:   "local",
	})
	return engine, database
}

func almaContents(t *testing.T, database *archivedb.DB, id string) []string {
	t.Helper()
	messages, err := database.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	var out []string
	for _, m := range messages {
		out = append(out, m.Content)
	}
	return out
}

func TestSyncAlmaReplyArrivesWhenItsTurnEnds(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	source := almafixture.Open(t, root)
	source.AddTaskThread(t, "th")
	engine, database := newAlmaSyncEngine(t, root)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Synced, "nothing changed")

	source.Run(t, `UPDATE chat_threads SET is_generating = 1`)
	source.AddMessage(t, almafixture.Message{
		ID: "ask", ThreadID: "th", Role: "user", Timestamp: "2026-11-12T05:31:00.000Z",
		Parts: []map[string]any{almafixture.Text("Thanks")},
	})
	source.AddMessage(t, almafixture.Message{
		ID: "answer", ThreadID: "th", Role: "assistant", Timestamp: "2026-11-12T05:31:01.000Z",
		Parts: []map[string]any{almafixture.Text("You are")},
	})
	source.Run(t, `UPDATE chat_threads SET metadata = '{}'`)
	engine.SyncPaths([]string{source.Path + "-wal"})
	assert.Equal(t, []string{"Review the parser", "The parser is fine.", "Thanks"},
		almaContents(t, database, "alma:th"), "the reply is still being written")

	// A usage row means the reply is complete, even if the mark is still set.
	source.Run(t, `UPDATE chat_messages SET message = replace(message, 'You are', 'You are welcome')
		WHERE id = 'answer'`)
	source.AddUsage(t, "th", "answer", almafixture.Usage{
		Model: "p1:m", Input: 5, Output: 1, Timestamp: almafixture.Updated,
	})
	engine.SyncPaths([]string{source.Path + "-wal"})
	assert.Equal(t, []string{"Review the parser", "The parser is fine.", "Thanks", "You are welcome"},
		almaContents(t, database, "alma:th"))
}

func TestSyncAlmaEditIsCaughtByFullSync(t *testing.T) {
	t.Parallel()
	for _, edit := range []string{
		`UPDATE chat_messages SET message = replace(message, 'fine', 'fine now') WHERE id = 'th--reply'`,
		`UPDATE chat_messages SET message = replace(message, 'fine', 'good') WHERE id = 'th--reply'`,
		`UPDATE chat_threads SET title = 'Renamed'`,
		`UPDATE usage_records SET reasoning_tokens = 51`,
	} {
		root := t.TempDir()
		source := almafixture.Open(t, root)
		source.AddTaskThread(t, "th")
		engine, _ := newAlmaSyncEngine(t, root)
		require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
		source.Run(t, edit)
		assert.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced, edit)
	}
}

func TestSyncAlmaDeletedThreadKeepsArchive(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	source := almafixture.Open(t, root)
	source.AddTaskThread(t, "gone")
	source.AddTaskThread(t, "kept")
	engine, database := newAlmaSyncEngine(t, root)
	require.Equal(t, 4, engine.SyncAll(t.Context(), nil).Synced)

	source.Run(t, `DELETE FROM chat_threads WHERE id = 'gone'`)
	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	for _, id := range []string{"alma:gone", "alma:gone:subagent:task-gone"} {
		session, err := database.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.NotNil(t, session.SourceMissingAt)
	}
	assert.Equal(t, []string{"Review the parser", "The parser is fine."},
		almaContents(t, database, "alma:gone"))
	kept, err := database.GetSessionFull(t.Context(), "alma:kept")
	require.NoError(t, err)
	assert.Nil(t, kept.SourceMissingAt)
}

func TestSyncAlmaRemovedDatabaseKeepsArchive(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	source := almafixture.Open(t, root)
	source.AddTaskThread(t, "th")
	engine, database := newAlmaSyncEngine(t, root)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)

	require.NoError(t, source.Close())
	require.NoError(t, os.Remove(source.Path))
	engine.SyncPaths([]string{source.Path})
	assert.Len(t, almaContents(t, database, "alma:th"), 2)
}

// Alma deletes auxiliary usage rows after 90 days. The spend stays archived.
func TestSyncAlmaPrunedAuxiliaryUsageStaysArchived(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	source := almafixture.Open(t, root)
	source.AddTaskThread(t, "th")
	engine, database := newAlmaSyncEngine(t, root)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	before, err := database.GetSessionFull(t.Context(), "alma:th")
	require.NoError(t, err)

	source.Run(t, `DELETE FROM aux_usage_records`)
	source.AddAuxUsage(t, "th", "aux-new", "tool", almafixture.Usage{
		Model: "p2:gpt-5-mini", Input: 50, Output: 7, Timestamp: almafixture.Updated,
	})
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)

	events, err := database.GetUsageEvents(t.Context(), "alma:th")
	require.NoError(t, err)
	var keys []string
	for _, event := range events {
		keys = append(keys, event.DedupKey)
	}
	assert.ElementsMatch(t, []string{"turn:th--reply", "aux:aux-th", "aux:aux-new"}, keys)
	after, err := database.GetSessionFull(t.Context(), "alma:th")
	require.NoError(t, err)
	assert.Equal(t, before.TotalOutputTokens+7, after.TotalOutputTokens)
}

// A turn's usage row sums its model calls, so it can pass the limit AgentsView
// puts on the tokens of one request.
func TestSyncAlmaLongTurnKeepsAllTokens(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	source := almafixture.Open(t, root)
	source.AddTaskThread(t, "th")
	source.Run(t, `UPDATE usage_records SET input_tokens = 3000400`)
	engine, database := newAlmaSyncEngine(t, root)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)

	events, err := database.GetUsageEvents(t.Context(), "alma:th")
	require.NoError(t, err)
	require.NotEmpty(t, events)
	assert.Equal(t, "turn:th--reply", events[0].DedupKey)
	assert.Equal(t, 3_000_000, events[0].InputTokens)
}

func TestSyncAlmaLinksSubagentStartedAfterItsParentWasImported(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	source := almafixture.Open(t, root)
	source.AddTaskThread(t, "th")
	source.Run(t, `UPDATE chat_messages
		SET message = json_insert(message, '$.parts[#]', json('{"type":"tool-Task","toolCallId":"dig","state":"input-available","input":{"description":"Dig","prompt":"dig"}}'))
		WHERE parent_tool_call_id = 'call-th'`)
	engine, database := newAlmaSyncEngine(t, root)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)

	source.AddMessage(t, almafixture.Message{
		ID: "inner", ThreadID: "th", Role: "assistant", Timestamp: "2026-11-12T05:30:03.000Z",
		ParentToolCall: "dig", Metadata: map[string]any{"subagentTaskId": "task-dig"},
		Parts: []map[string]any{almafixture.Text("dug")},
	})
	engine.SyncPaths([]string{source.Path})

	messages, err := database.GetAllMessages(t.Context(), "alma:th:subagent:task-th")
	require.NoError(t, err)
	var linked []string
	for _, m := range messages {
		for _, call := range m.ToolCalls {
			linked = append(linked, call.SubagentSessionID)
		}
	}
	assert.Equal(t, []string{"alma:th:subagent:task-dig"}, linked)
}
