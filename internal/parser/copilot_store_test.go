package parser

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/money"
)

func createCopilotUsageStore(t *testing.T, root string) *sql.DB {
	t.Helper()
	store, err := sql.Open("sqlite3", filepath.Join(root, "session-store.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
 CREATE TABLE sessions (id TEXT PRIMARY KEY);
 CREATE TABLE assistant_usage_events (
 id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT, model TEXT,
 input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER,
 cache_write_tokens INTEGER, reasoning_tokens INTEGER, created_at TEXT);
 CREATE INDEX idx_assistant_usage_events_session ON assistant_usage_events(session_id, id);`)
	require.NoError(t, err)
	return store
}

func TestCopilotStoreSubagentOwnership(t *testing.T) {
	for _, mode := range []string{"agent", "parent tool", "legacy store", "store only"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			store := createCopilotUsageStore(t, root)
			_, err := store.ExecContext(t.Context(), `INSERT INTO sessions VALUES ('owned');
INSERT INTO assistant_usage_events(id,session_id,model,input_tokens,output_tokens,created_at)
VALUES (1,'owned','gpt-5.4',100,7,'2026-11-01T10:00:02Z'),
       (2,'owned','gpt-5.4',200,11,'2026-11-01T10:00:03Z');`)
			require.NoError(t, err)
			if mode != "legacy store" {
				_, err = store.ExecContext(t.Context(), `ALTER TABLE assistant_usage_events ADD COLUMN agent_id TEXT;
ALTER TABLE assistant_usage_events ADD COLUMN parent_tool_call_id TEXT;`)
				require.NoError(t, err)
				if mode == "parent tool" {
					_, err = store.ExecContext(t.Context(), `UPDATE assistant_usage_events SET parent_tool_call_id='spawn' WHERE id=2`)
				} else {
					_, err = store.ExecContext(t.Context(), `UPDATE assistant_usage_events SET agent_id='child' WHERE id=2`)
				}
				require.NoError(t, err)
			}
			lines := []string{
				`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"owned"}}`,
				`{"type":"session.usage_record","timestamp":"2026-11-01T10:00:02Z","data":{"usage":{"model":"gpt-5.4","outputTokens":2}}}`,
				`{"type":"assistant.message","timestamp":"2026-11-01T10:00:02Z","data":{"content":"Main answer","model":"gpt-5.4","outputTokens":2,"toolRequests":[{"name":"task","toolCallId":"spawn"}]}}`,
			}
			if mode != "store only" {
				lines = append(lines,
					`{"type":"subagent.started","agentId":"child","data":{"toolCallId":"spawn","agentName":"explore"}}`,
					`{"type":"session.usage_record","agentId":"child","timestamp":"2026-11-01T10:00:03Z","data":{"usage":{"model":"gpt-5.4","outputTokens":3}}}`,
					`{"type":"assistant.message","agentId":"child","timestamp":"2026-11-01T10:00:03Z","data":{"content":"Child answer","model":"gpt-5.4","outputTokens":3}}`,
				)
			}
			path := writeCopilotJSONL(t, lines...)
			results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", filepath.Join(root, "session-store.db"))
			require.NoError(t, err)
			require.Len(t, results, 2)
			assert.Equal(t, "copilot:owned:agent:child", results[1].Session.ID)
			assert.Equal(t, "copilot:owned", results[1].Session.ParentSessionID)
			if mode == "legacy store" {
				assert.Equal(t, []int{2, 3}, []int{results[0].Session.TotalOutputTokens, results[1].Session.TotalOutputTokens})
				assert.Equal(t, "usage-record", results[1].UsageEvents[0].Source)
			} else {
				assert.Equal(t, []int{7, 11}, []int{results[0].Session.TotalOutputTokens, results[1].Session.TotalOutputTokens})
				require.Len(t, results[1].UsageEvents, 1)
				assert.Equal(t, "session-store:2", results[1].UsageEvents[0].DedupKey)
				assert.Equal(t, 200, results[1].UsageEvents[0].InputTokens)
			}
			if mode == "store only" {
				assert.Empty(t, results[1].Messages)
				assert.Equal(t, "2026-11-01T10:00:03Z", results[1].Session.StartedAt.Format(time.RFC3339))
			}
		})
	}
}

func TestCopilotStoreLinksNestedSubagentsWithoutStarts(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows string
	}{
		{"parent tool first", `(NULL,'spawn-b',11),('child-a','spawn-a',7),('child-b','spawn-b',13)`},
		{"explicit agent first", `('child-b','spawn-b',13),('child-a','spawn-a',7),(NULL,'spawn-b',11)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			store := createCopilotUsageStore(t, root)
			_, err := store.ExecContext(t.Context(), `ALTER TABLE assistant_usage_events ADD COLUMN agent_id TEXT;
ALTER TABLE assistant_usage_events ADD COLUMN parent_tool_call_id TEXT;
INSERT INTO sessions VALUES ('store-nested');
INSERT INTO assistant_usage_events(agent_id,parent_tool_call_id,output_tokens) VALUES `+tc.rows+`;
UPDATE assistant_usage_events SET session_id='store-nested', model='gpt-5.4', created_at='2026-11-01T10:00:03Z';`)
			require.NoError(t, err)
			path := filepath.Join(root, "session-state", "store-nested", "events.jsonl")
			writeSourceFile(t, path, `{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"store-nested"}}
{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Delegate inspection","model":"gpt-5.4","outputTokens":2,"toolRequests":[{"name":"task","toolCallId":"spawn-a"}]}}
{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:02Z","data":{"toolRequests":[{"name":"task","toolCallId":"spawn-b"}]}}
`)
			provider := newCopilotTestProvider(t, root)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)
			outcome, err := provider.Parse(t.Context(), ParseRequest{Source: sources[0], Machine: "local"})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 3, "partial ownership must not create a duplicate synthetic child")
			parent, a, b := outcome.Results[0].Result, outcome.Results[1].Result, outcome.Results[2].Result
			assert.Equal(t, "copilot:store-nested:agent:child-a", a.Session.ID)
			assert.Equal(t, "copilot:store-nested:agent:child-b", b.Session.ID)
			assert.Equal(t, "copilot:store-nested", a.Session.ParentSessionID)
			assert.Equal(t, "copilot:store-nested:agent:child-a", b.Session.ParentSessionID)
			require.Len(t, parent.Messages, 1)
			require.Len(t, a.Messages, 1)
			require.Len(t, parent.Messages[0].ToolCalls, 1)
			require.Len(t, a.Messages[0].ToolCalls, 1)
			assert.Equal(t, "copilot:store-nested:agent:child-a", parent.Messages[0].ToolCalls[0].SubagentSessionID)
			assert.Equal(t, "copilot:store-nested:agent:child-b", a.Messages[0].ToolCalls[0].SubagentSessionID)
			assert.Equal(t, []int{2, 7, 24}, []int{parent.Session.TotalOutputTokens, a.Session.TotalOutputTokens, b.Session.TotalOutputTokens})
			require.Len(t, b.UsageEvents, 2)
			assert.Equal(t, "copilot:store-nested:agent:child-b", b.UsageEvents[0].SessionID)
			assert.Equal(t, "copilot:store-nested:agent:child-b", b.UsageEvents[1].SessionID)
		})
	}
}

func TestCopilotStoreGapRetainsOnlyAggregateOutputRemainder(t *testing.T) {
	for _, tc := range []struct {
		name          string
		source        string
		firstModel    string
		requestOutput int
		wantTotal     int
		wantRemainder int
	}{
		{"missing first call/session-store", "session-store", "gpt-5.4", 7, 10, 3},
		{"missing first call/receipts", "usage-record", "gpt-5.4", 7, 10, 3},
		{"all calls stored", "session-store", "gpt-5.4", 10, 10, 0},
		{"store has extra calls", "session-store", "gpt-5.4", 20, 20, 0},
		{"missing other model", "session-store", "gpt-5.5", 20, 23, 3},
		{"unknown model overlaps store", "session-store", "", 10, 10, 0},
		{"unknown model excess", "session-store", "", 7, 10, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.source == "session-store" {
				store := createCopilotUsageStore(t, root)
				_, err := store.ExecContext(t.Context(), `INSERT INTO sessions VALUES ('gap');
INSERT INTO assistant_usage_events(session_id,model,input_tokens,output_tokens,created_at)
VALUES ('gap','gpt-5.4',100,?,'2026-09-08T12:00:03Z')`, tc.requestOutput)
				require.NoError(t, err)
			}

			lines := []string{
				`{"type":"session.start","timestamp":"2026-09-08T12:00:00Z","data":{"sessionId":"gap"}}`,
				fmt.Sprintf(`{"type":"assistant.message","timestamp":"2026-09-08T12:00:01Z","data":{"content":"First","model":%q,"outputTokens":3}}`, tc.firstModel),
				`{"type":"assistant.message","timestamp":"2026-09-08T12:00:02Z","data":{"content":"Later","model":"gpt-5.4","outputTokens":7}}`,
			}
			if tc.source == "usage-record" {
				lines = append(lines, fmt.Sprintf(`{"type":"session.usage_record","timestamp":"2026-09-08T12:00:03Z","data":{"usage":{"model":"gpt-5.4","outputTokens":%d}}}`, tc.requestOutput))
			}
			path := writeCopilotJSONL(t, lines...)
			sess, msgs, events, err := newCopilotTestProvider(t).parseSessionWithStore(t.Context(), path, "local", filepath.Join(root, "session-store.db"))
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.Equal(t, tc.wantTotal, sess.TotalOutputTokens)
			for _, msg := range msgs {
				assert.Empty(t, msg.TokenUsage, "no invented request-to-response correlation")
			}
			require.NotEmpty(t, events)
			assert.Equal(t, tc.source, events[0].Source)
			assert.Equal(t, tc.requestOutput, events[0].OutputTokens)
			if tc.wantRemainder == 0 {
				require.Len(t, events, 1)
			} else {
				require.Len(t, events, 2)
				assert.Equal(t, "transcript-output-remainder", events[1].Source)
				assert.Equal(t, tc.firstModel, events[1].Model)
				assert.Equal(t, tc.wantRemainder, events[1].OutputTokens)
				assert.Nil(t, events[1].MessageOrdinal)
			}
		})
	}
}

func TestCopilotRequestUsageBeforeAssistantReplies(t *testing.T) {
	for _, source := range []string{"session-store", "usage-record"} {
		t.Run(source, func(t *testing.T) {
			root := t.TempDir()
			if source == "session-store" {
				store := createCopilotUsageStore(t, root)
				_, err := store.ExecContext(t.Context(), `INSERT INTO assistant_usage_events
(session_id,model,input_tokens,output_tokens,created_at)
VALUES ('receipt-first','gpt-5.4',100,5,'2026-11-01T10:00:01Z')`)
				require.NoError(t, err)
			}
			path := writeCopilotJSONL(t,
				`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"receipt-first"}}`,
				`{"type":"session.usage_record","timestamp":"2026-11-01T10:00:01Z","data":{"usage":{"model":"gpt-5.4","inputTokens":100,"outputTokens":5}}}`,
				`{"type":"assistant.message","timestamp":"2026-11-01T10:00:02Z","data":{"content":"First part","model":"gpt-5.4","outputTokens":2}}`,
				`{"type":"assistant.message","timestamp":"2026-11-01T10:00:03Z","data":{"content":"Second part","model":"gpt-5.4","outputTokens":3}}`,
			)
			provider := newCopilotTestProvider(t)
			session, messages, usage, err := provider.parseSessionWithStore(t.Context(), path, "local", filepath.Join(root, "session-store.db"))
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, 5, session.TotalOutputTokens)
			require.Len(t, usage, 1)
			assert.Equal(t, source, usage[0].Source)
			for _, message := range messages {
				assert.Empty(t, message.TokenUsage, "later persistence is not an extra request")
			}
			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
			require.NoError(t, err)
			_, err = file.WriteString(`{"type":"assistant.message","timestamp":"2026-11-01T10:00:04Z","data":{"content":"Unindexed request","model":"gpt-5.4","outputTokens":7}}` + "\n")
			require.NoError(t, err)
			require.NoError(t, file.Close())
			session, _, usage, err = provider.parseSessionWithStore(t.Context(), path, "local", filepath.Join(root, "session-store.db"))
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, 12, session.TotalOutputTokens)
			require.Len(t, usage, 2)
			assert.Equal(t, "transcript-output-remainder", usage[1].Source)
			assert.Equal(t, 7, usage[1].OutputTokens, "genuinely missing output is still retained")
		})
	}
}

func TestCopilotStoreResolvesParentToolCallEventsWithoutStart(t *testing.T) {
	t.Run("store identifies agent and parent tool call", func(t *testing.T) {
		root := t.TempDir()
		store := createCopilotUsageStore(t, root)
		_, err := store.ExecContext(t.Context(), `ALTER TABLE assistant_usage_events ADD COLUMN agent_id TEXT;
ALTER TABLE assistant_usage_events ADD COLUMN parent_tool_call_id TEXT;
INSERT INTO sessions VALUES ('no-start');
INSERT INTO assistant_usage_events(session_id,agent_id,parent_tool_call_id,model,input_tokens,output_tokens,created_at) VALUES
('no-start',NULL,NULL,'gpt-5.4',100,4,'2026-11-01T10:00:01Z'),
('no-start','child-a','spawn-a','gpt-5.4',200,9,'2026-11-01T10:00:03Z');`)
		require.NoError(t, err)

		path := writeCopilotJSONL(t,
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"no-start"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Spawning child","model":"gpt-5.4","outputTokens":4,"toolRequests":[{"name":"task","toolCallId":"spawn-a"}]}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:02Z","data":{"parentToolCallId":"spawn-a","content":"Inspecting","model":"gpt-5.4","outputTokens":3,"toolRequests":[{"name":"view","toolCallId":"read-1"}]}}`,
			`{"type":"tool.execution_complete","timestamp":"2026-11-01T10:00:02.5Z","data":{"parentToolCallId":"spawn-a","toolCallId":"read-1","result":"module body","success":true}}`,
			`{"type":"session.usage_record","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"spawn-a","usage":{"model":"gpt-5.4","outputTokens":9}}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"spawn-a","content":"Child answer","model":"gpt-5.4","outputTokens":6}}`,
		)
		results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", filepath.Join(root, "session-store.db"))
		require.NoError(t, err)
		require.Len(t, results, 2)

		parent, child := results[0], results[1]
		assert.Equal(t, "copilot:no-start", parent.Session.ID)
		require.Len(t, parent.Messages, 1, "child messages and tool results must not stay on the parent")
		assert.Equal(t, "Spawning child", parent.Messages[0].Content)
		assert.Equal(t, "copilot:no-start:agent:child-a", parent.Messages[0].ToolCalls[0].SubagentSessionID)
		assert.Equal(t, 4, parent.Session.TotalOutputTokens)

		assert.Equal(t, "copilot:no-start:agent:child-a", child.Session.ID)
		assert.Equal(t, "copilot:no-start", child.Session.ParentSessionID)
		require.Len(t, child.Messages, 3)
		assert.Equal(t, "Inspecting", child.Messages[0].Content)
		require.Len(t, child.Messages[0].ToolCalls, 1)
		require.Len(t, child.Messages[0].ToolCalls[0].ResultEvents, 1)
		assert.Equal(t, "module body", child.Messages[0].ToolCalls[0].ResultEvents[0].Content)
		assert.Equal(t, "Child answer", child.Messages[2].Content)
		assert.Equal(t, 9, child.Session.TotalOutputTokens)
	})

	t.Run("store with parent tool call only stays flattened on parent", func(t *testing.T) {
		root := t.TempDir()
		store := createCopilotUsageStore(t, root)
		_, err := store.ExecContext(t.Context(), `ALTER TABLE assistant_usage_events ADD COLUMN agent_id TEXT;
ALTER TABLE assistant_usage_events ADD COLUMN parent_tool_call_id TEXT;
INSERT INTO sessions VALUES ('tool-only');
INSERT INTO assistant_usage_events(session_id,agent_id,parent_tool_call_id,model,input_tokens,output_tokens,created_at) VALUES
('tool-only',NULL,NULL,'gpt-5.4',100,2,'2026-11-01T10:00:01Z'),
('tool-only',NULL,'spawn-a','gpt-5.4',150,5,'2026-11-01T10:00:02Z');`)
		require.NoError(t, err)

		path := writeCopilotJSONL(t,
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"tool-only"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main","model":"gpt-5.4","outputTokens":2,"toolRequests":[{"name":"task","toolCallId":"spawn-a"}]}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:02Z","data":{"parentToolCallId":"spawn-a","content":"Child","model":"gpt-5.4","outputTokens":5}}`,
		)
		results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", filepath.Join(root, "session-store.db"))
		require.NoError(t, err)
		require.Len(t, results, 1, "parent-tool-only rows without any observed agentId must stay on the parent")
		assert.Equal(t, "copilot:tool-only", results[0].Session.ID)
		assert.Empty(t, results[0].Messages[0].ToolCalls[0].SubagentSessionID)
		require.Len(t, results[0].Messages, 2)
		assert.Equal(t, 7, results[0].Session.TotalOutputTokens)
	})

	t.Run("nested child spawned from store-resolved child without starts", func(t *testing.T) {
		root := t.TempDir()
		store := createCopilotUsageStore(t, root)
		_, err := store.ExecContext(t.Context(), `ALTER TABLE assistant_usage_events ADD COLUMN agent_id TEXT;
ALTER TABLE assistant_usage_events ADD COLUMN parent_tool_call_id TEXT;
INSERT INTO sessions VALUES ('nested-no-start');
INSERT INTO assistant_usage_events(session_id,agent_id,parent_tool_call_id,model,input_tokens,output_tokens,created_at) VALUES
('nested-no-start',NULL,NULL,'gpt-5.4',100,2,'2026-11-01T10:00:01Z'),
('nested-no-start','child-a','spawn-a','gpt-5.4',100,3,'2026-11-01T10:00:02Z'),
('nested-no-start','child-b','spawn-b','gpt-5.4',100,5,'2026-11-01T10:00:03Z');`)
		require.NoError(t, err)

		path := writeCopilotJSONL(t,
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"nested-no-start"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main","model":"gpt-5.4","outputTokens":2,"toolRequests":[{"name":"task","toolCallId":"spawn-a"}]}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:02Z","data":{"parentToolCallId":"spawn-a","content":"Outer","model":"gpt-5.4","outputTokens":3,"toolRequests":[{"name":"task","toolCallId":"spawn-b"}]}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"spawn-b","content":"Inner","model":"gpt-5.4","outputTokens":5}}`,
		)
		results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", filepath.Join(root, "session-store.db"))
		require.NoError(t, err)
		require.Len(t, results, 3)
		assert.Equal(t, "copilot:nested-no-start:agent:child-a", results[1].Session.ID)
		assert.Equal(t, "copilot:nested-no-start", results[1].Session.ParentSessionID)
		assert.Equal(t, "copilot:nested-no-start:agent:child-b", results[2].Session.ID)
		assert.Equal(t, "copilot:nested-no-start:agent:child-a", results[2].Session.ParentSessionID)
		assert.Equal(t, results[2].Session.ID, results[1].Messages[0].ToolCalls[0].SubagentSessionID)
		assert.Equal(t, []int{2, 3, 5}, []int{results[0].Session.TotalOutputTokens, results[1].Session.TotalOutputTokens, results[2].Session.TotalOutputTokens})
	})
}

func TestCopilotStoreMergesProvisionalStartWithConfirmedAgent(t *testing.T) {
	for _, tc := range []struct {
		name      string
		storeRows string
		extraLine string
		wantChild int
		wantMsgs  int
	}{
		{
			name:      "store confirms agent_id for idless start",
			storeRows: `(NULL,NULL,2),('child-a','spawn',3)`,
			wantChild: 3,
			wantMsgs:  1,
		},
		{
			name:      "store parent-tool row precedes confirmed agent_id row",
			storeRows: `(NULL,NULL,2),(NULL,'spawn',4),('child-a','spawn',3)`,
			wantChild: 7,
			wantMsgs:  1,
		},
		{
			name:      "transcript subagent.completed confirms agent_id without store",
			extraLine: `{"type":"subagent.completed","agentId":"child-a","timestamp":"2026-11-01T10:00:04Z","data":{"toolCallId":"spawn","agentName":"explore"}}`,
			wantChild: 3,
			wantMsgs:  1,
		},
		{
			name:      "idless start confirmed then resumed via second tool call",
			storeRows: `(NULL,NULL,2),('child-a','spawn',3),('child-a','spawn-2',5)`,
			extraLine: `{"type":"subagent.started","agentId":"child-a","timestamp":"2026-11-01T10:00:04Z","data":{"toolCallId":"spawn-2","agentName":"explore","agentDisplayName":"module-explorer","model":"gpt-5.4"}}` + "\n" +
				`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:05Z","data":{"parentToolCallId":"spawn-2","content":"Resumed answer","outputTokens":5}}`,
			wantChild: 8,
			wantMsgs:  2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			storePath := ""
			if tc.storeRows != "" {
				store := createCopilotUsageStore(t, root)
				_, err := store.ExecContext(t.Context(), `ALTER TABLE assistant_usage_events ADD COLUMN agent_id TEXT;
ALTER TABLE assistant_usage_events ADD COLUMN parent_tool_call_id TEXT;
INSERT INTO sessions VALUES ('merge-provisional');
INSERT INTO assistant_usage_events(agent_id,parent_tool_call_id,output_tokens) VALUES `+tc.storeRows+`;
UPDATE assistant_usage_events SET session_id='merge-provisional', model='gpt-5.4', input_tokens=100, created_at='2026-11-01T10:00:03Z';`)
				require.NoError(t, err)
				storePath = filepath.Join(root, "session-store.db")
			}
			lines := []string{
				`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"merge-provisional"}}`,
				`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main","model":"gpt-5.4","outputTokens":2,"toolRequests":[{"name":"task","toolCallId":"spawn"}]}}`,
				`{"type":"subagent.started","timestamp":"2026-11-01T10:00:02Z","data":{"toolCallId":"spawn","agentName":"explore","agentDisplayName":"module-explorer","model":"gpt-5.4"}}`,
				`{"type":"assistant.message","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"spawn","content":"Child answer","outputTokens":3}}`,
			}
			if tc.extraLine != "" {
				lines = append(lines, tc.extraLine)
			}
			path := writeCopilotJSONL(t, lines...)
			results, err := newCopilotTestProvider(t).parseSessionsWithStore(t.Context(), path, "local", storePath)
			require.NoError(t, err)
			require.Len(t, results, 2, "all spawns for child-a must merge into one child")

			parent, child := results[0], results[1]
			assert.Equal(t, "copilot:merge-provisional:agent:child-a", child.Session.ID)
			assert.Equal(t, "copilot:merge-provisional", child.Session.ParentSessionID)
			assert.Equal(t, "module-explorer", child.Session.SessionName)
			assert.Equal(t, "explore", child.Session.AgentLabel)
			assert.Equal(t, child.Session.ID, parent.Messages[0].ToolCalls[0].SubagentSessionID)
			require.Len(t, child.Messages, tc.wantMsgs)
			assert.Equal(t, "Child answer", child.Messages[0].Content)
			assert.Equal(t, "gpt-5.4", child.Messages[0].Model)
			assert.Equal(t, 2, parent.Session.TotalOutputTokens)
			assert.Equal(t, tc.wantChild, child.Session.TotalOutputTokens)
		})
	}
}

func TestParseCopilotSession_StoreUsageSupersedesShutdown(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "session-store.db")
	store, err := sql.Open("sqlite3", storePath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.ExecContext(t.Context(), `
		CREATE TABLE assistant_usage_events (
			id INTEGER PRIMARY KEY, session_id TEXT, model TEXT,
			input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER,
			cache_write_tokens INTEGER, reasoning_tokens INTEGER,
			total_nano_aiu INTEGER, created_at TEXT
		);
		INSERT INTO assistant_usage_events VALUES
			(42, 'store-wins', 'gpt-5.6-sol', 200, 50, 100, 20, 10,
			 250000000, '2026-09-04T17:40:54.970Z');
	`)
	require.NoError(t, err)
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"store-wins"},"timestamp":"2026-09-04T17:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2026-09-04T17:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi.","model":"gpt-5.6-sol","outputTokens":3},"timestamp":"2026-09-04T17:00:02Z"}`,
		`{"type":"session.shutdown","data":{"totalNanoAiu":100000000,"modelMetrics":{"gpt-5.6-sol":{"usage":{"inputTokens":10,"outputTokens":3}}}},"timestamp":"2026-09-04T17:00:03Z"}`,
		`{"type":"session.usage_record","timestamp":"2026-09-04T17:00:04Z","data":{"usage":{"model":"gpt-5.6-sol","inputTokens":20,"outputTokens":9}}}`,
	)

	sess, _, usage, err := newCopilotTestProvider(t).parseSessionWithStore(t.Context(),
		path, "local", storePath,
	)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Len(t, usage, 2)
	assert.True(t, sess.HasTotalOutputTokens)
	assert.Equal(t, 50, sess.TotalOutputTokens)
	assert.Equal(t, "session-store", usage[0].Source)
	assert.Equal(t, 80, usage[0].InputTokens)
	assert.Equal(t, 50, usage[0].OutputTokens)
	assert.Nil(t, usage[0].Cost)
	assert.Empty(t, usage[0].CostSource)
	assert.Equal(t, "2026-09-04T17:40:54.970Z", usage[0].OccurredAt)
	assert.Equal(t, "session-store:42", usage[0].DedupKey)
	assert.Equal(t, "shutdown", usage[1].Source)
	assert.Zero(t, usage[1].InputTokens)
	assert.Zero(t, usage[1].OutputTokens)
	assert.Zero(t, usage[1].CacheCreationInputTokens)
	assert.Zero(t, usage[1].CacheReadInputTokens)
	assert.Zero(t, usage[1].ReasoningTokens)
	require.NotNil(t, usage[1].Cost)
	assert.Equal(t, money.MustParseDollars("0.001"), *usage[1].Cost)
	assert.Equal(t, copilotReportedCostSource, usage[1].CostSource)
	assert.Equal(t, "2026-09-04T17:00:03Z", usage[1].OccurredAt)
}

func TestLoadCopilotStoreUsage(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "session-store.db")
	store, err := sql.Open("sqlite3", storePath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.ExecContext(t.Context(), `
		CREATE TABLE assistant_usage_events (
			id INTEGER PRIMARY KEY, session_id TEXT, model TEXT,
			input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER,
			cache_write_tokens INTEGER, reasoning_tokens INTEGER,
			total_nano_aiu INTEGER, created_at TEXT
		);
		INSERT INTO assistant_usage_events VALUES
			(7, 'session-1', 'claude-sonnet-4.6', 100, 30, 60, 10, 4,
			 125050000, '2026-09-04T17:40:54.970Z'),
			(8, 'other-session', 'gpt-5.6-sol', 9, 8, 0, 0, 0,
			 5000000, '2026-09-04T17:41:00Z');
	`)
	require.NoError(t, err)

	events, err := loadCopilotStoreUsage(t.Context(), storePath, "session-1")
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, "session-store", events[0].Source)
	assert.Equal(t, "claude-sonnet-4-6", events[0].Model)
	assert.Equal(t, 30, events[0].InputTokens)
	assert.Equal(t, 30, events[0].OutputTokens)
	assert.Equal(t, 60, events[0].CacheReadInputTokens)
	assert.Equal(t, 10, events[0].CacheCreationInputTokens)
	assert.Equal(t, 4, events[0].ReasoningTokens)
	assert.Nil(t, events[0].Cost)
	assert.Empty(t, events[0].CostSource)
	assert.Equal(t, "2026-09-04T17:40:54.970Z", events[0].OccurredAt)
	assert.Equal(t, "session-store:7", events[0].DedupKey)
}

func TestParseCopilotSession_StoreWithoutUsageSchema(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(fmt.Sprintf("shutdown=%t", shutdown), func(t *testing.T) {
			storePath := filepath.Join(t.TempDir(), "session-store.db")
			store, err := sql.Open("sqlite3", storePath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			// Copilot 1.0.60 stores sessions but has no assistant_usage_events.
			_, err = store.ExecContext(t.Context(), `CREATE TABLE sessions (id TEXT PRIMARY KEY)`)
			require.NoError(t, err)
			lines := []string{
				`{"type":"session.start","timestamp":"2026-06-05T12:00:00Z","data":{"sessionId":"no-store-usage"}}`,
				`{"type":"assistant.message","timestamp":"2026-06-05T12:00:01Z","data":{"content":"Hello","model":"gpt-5.4","outputTokens":3}}`,
			}
			if shutdown {
				lines = append(lines, `{"type":"session.shutdown","timestamp":"2026-06-05T12:00:02Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":10,"outputTokens":3}}}}}`)
			}
			path := writeCopilotJSONL(t, lines...)
			sess, messages, usage, err := newCopilotTestProvider(t).parseSessionWithStore(t.Context(), path, "local", storePath)
			require.NoError(t, err)
			require.NotNil(t, sess)
			require.Len(t, messages, 1)
			assert.Equal(t, "Hello", messages[0].Content)
			assert.Equal(t, 3, sess.TotalOutputTokens)
			if shutdown {
				require.Len(t, usage, 1)
				assert.Equal(t, "shutdown", usage[0].Source)
				assert.Equal(t, 10, usage[0].InputTokens)
				assert.Equal(t, 3, usage[0].OutputTokens)
				assert.Empty(t, messages[0].TokenUsage)
			} else {
				assert.Empty(t, usage)
				assert.JSONEq(t, `{"output_tokens":3}`, string(messages[0].TokenUsage))
			}
		})
	}
}

func TestCopilotFingerprintRejectsUnreadableStoreState(t *testing.T) {
	for _, suffix := range []string{"", "-wal"} {
		t.Run("session-store.db"+suffix, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "session-state", "fingerprint.jsonl")
			writeSourceFile(t, path, `{"type":"session.start","timestamp":"2026-09-08T12:00:00Z","data":{"sessionId":"fingerprint"}}`)
			provider := newCopilotTestProvider(t, root)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)
			absent, err := provider.Fingerprint(t.Context(), sources[0])
			require.NoError(t, err, "a missing optional store is valid")

			store := createCopilotUsageStore(t, root)
			_, err = store.ExecContext(t.Context(), `INSERT INTO assistant_usage_events(session_id,model,output_tokens,created_at)
				VALUES ('fingerprint','gpt-5.4',3,'2026-09-08T12:00:01Z')`)
			require.NoError(t, err)
			require.NoError(t, store.Close())
			storePath := filepath.Join(root, "session-store.db")
			original, err := os.ReadFile(storePath)
			require.NoError(t, err)
			// A deterministic failed capture exercises the same retry contract
			// as a header read racing a real WAL checkpoint.
			require.NoError(t, os.WriteFile(storePath+suffix, make([]byte, 100), 0o644))
			_, err = provider.Fingerprint(t.Context(), sources[0])
			require.Error(t, err, "an unreadable marker must not become a valid fingerprint")

			if suffix == "" {
				require.NoError(t, os.WriteFile(storePath, original, 0o644))
			} else {
				require.NoError(t, os.Remove(storePath+suffix))
			}
			recovered, err := provider.Fingerprint(t.Context(), sources[0])
			require.NoError(t, err)
			assert.NotEqual(t, absent.Hash, recovered.Hash, "recovery must expose the available store")
		})
	}
}

func TestCopilotStoreFingerprintRefreshesOnOwnershipSchemaUpgrade(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session-state", "schema-upgrade.jsonl")
	writeSourceFile(t, path, `{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"schema-upgrade"}}`)
	store := createCopilotUsageStore(t, root)
	_, err := store.ExecContext(t.Context(), `INSERT INTO sessions VALUES ('schema-upgrade');
INSERT INTO assistant_usage_events(id,session_id,model,input_tokens,output_tokens,created_at)
VALUES (1,'schema-upgrade','gpt-5.4',100,5,'2026-11-01T10:00:01Z');`)
	require.NoError(t, err)

	provider := newCopilotTestProvider(t, root)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	before, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)

	_, err = store.ExecContext(t.Context(), `ALTER TABLE assistant_usage_events ADD COLUMN agent_id TEXT;
UPDATE assistant_usage_events SET agent_id = 'child-a' WHERE id = 1;`)
	require.NoError(t, err)

	after, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.NotEqual(t, before.Hash, after.Hash, "adding ownership columns in place must invalidate cached store hashes")
}
