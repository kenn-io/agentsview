package opencode

import (
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/opencodefixture"
)

func TestOpenCodeV2BetaWorkflow(t *testing.T) {
	t.Parallel()
	// The beta CLI produced these tables through four real prompts. Keeping
	// its schema catches assumptions about legacy tables that hand-built
	// projection-only fixtures cannot catch.
	raw, err := os.ReadFile("../testdata/opencode_v2/beta.sql")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "opencode.db")
	writer, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { writer.Close() })
	_, err = writer.ExecContext(t.Context(), string(raw))
	require.NoError(t, err)

	const id = "ses_f78f34fafffeIugr4PB2oXkVD0"
	metas, err := ListOpenCodeSessionMeta(t.Context(), path)
	require.NoError(t, err)
	require.Len(t, metas, 3)
	watermarks, err := ListOpenCodeSessionWatermarkMeta(t.Context(), path)
	require.NoError(t, err)
	require.Len(t, watermarks, 3)
	assert.True(t, watermarks[0].WatermarkOnly)
	assert.True(t, OpenCodeSQLiteSessionExists(t.Context(), path, id))
	_, composite, found, err := openCodeSQLiteSessionWatermarkOnly(t.Context(), path, id)
	require.NoError(t, err)
	assert.True(t, composite)
	assert.True(t, found)

	sess, msgs, err := parseOpenCodeDBSession(path, id, "host-a")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "/workspace/project-a", sess.Cwd)
	assert.Equal(t, 2, sess.UserMessageCount)
	assert.True(t, time.UnixMilli(1788972159327).Equal(sess.EndedAt))
	require.Len(t, msgs, 5)
	assert.Contains(t, msgs[0].Content, "Read input.txt using the read tool.")
	require.Len(t, msgs[1].ToolCalls, 1)
	call := msgs[1].ToolCalls[0]
	assert.Equal(t, "read", call.ToolName)
	assert.JSONEq(t, `{"path":"/workspace/project-a/input.txt"}`, call.InputJSON)
	require.Len(t, call.ResultEvents, 2)
	assert.Equal(t, "Read file /workspace/project-a/input.txt, lines 1-3\n1: alpha\n2: beta\n3: gamma", call.ResultEvents[1].Content)
	assert.Contains(t, msgs[2].Content, "**Number of lines:** 3")
	assert.Contains(t, msgs[4].Content, "[/Thinking]\nbeta")
	assert.Contains(t, msgs[4].ThinkingText, "recall the second word")
	assert.Equal(t, "big-pickle", msgs[4].Model)
	assert.Equal(t, 26, msgs[4].OutputTokens)
	assert.Equal(t, 7154, msgs[4].ContextTokens)

	_, failed, err := parseOpenCodeDBSession(path, "ses_f78ee770effebwbWXea2fzwUIu", "host-a")
	require.NoError(t, err)
	require.Len(t, failed, 3)
	require.Len(t, failed[1].ToolCalls, 1)
	shell := failed[1].ToolCalls[0]
	assert.Equal(t, "shell", shell.ToolName)
	require.Len(t, shell.ResultEvents, 2)
	assert.Equal(t, "errored", shell.ResultEvents[1].Status)
	assert.Contains(t, shell.ResultEvents[1].Content, "Command exited with code 7.")

	// Opening the project changes its timestamp, but only a move should
	// change the digest in either discovery or a single-session lookup.
	projectDigest := func() string {
		t.Helper()
		listed, err := ListOpenCodeSessionMeta(t.Context(), path)
		require.NoError(t, err)
		require.Len(t, listed, len(metas))
		require.Equal(t, metas[0].SessionID, listed[0].SessionID)
		_, hash, _, err := openCodeSessionCompositeMtime(t.Context(), writer, path, listed[0].SessionID)
		require.NoError(t, err)
		require.Equal(t, listed[0].ChildDigest, hash)
		return hash
	}
	_, err = writer.ExecContext(t.Context(), "UPDATE project SET time_updated = time_updated + 1000000")
	require.NoError(t, err)
	assert.Equal(t, metas[0].ChildDigest, projectDigest())
	_, err = writer.ExecContext(t.Context(), "UPDATE project SET worktree = '/workspace/renamed'")
	require.NoError(t, err)
	assert.NotEqual(t, metas[0].ChildDigest, projectDigest())

	// Streaming finalization updates only the projection, not session metadata.
	before, digest, composite, err := openCodeSessionCompositeMtime(t.Context(), writer, path, id)
	require.NoError(t, err)
	assert.True(t, composite)
	_, err = writer.ExecContext(t.Context(), `UPDATE session_message SET time_updated = 1788972160000,
	 data = json_set(data, '$.content[1].text', 'updated beta') WHERE session_id = ? AND seq = 25`, id)
	require.NoError(t, err)
	after, err := OpenCodeSourceMtime(t.Context(), path+"#"+id)
	require.NoError(t, err)
	assert.Greater(t, after, before*1_000_000)
	_, updatedDigest, _, err := openCodeSessionCompositeMtime(t.Context(), writer, path, id)
	require.NoError(t, err)
	assert.NotEqual(t, digest, updatedDigest)
	_, msgs, err = parseOpenCodeDBSession(path, id, "host-a")
	require.NoError(t, err)
	require.Len(t, msgs, 5)
	assert.Contains(t, msgs[4].Content, "[/Thinking]\nupdated beta")

	// An empty v2 session must not try to load nonexistent v1 message tables.
	_, err = writer.ExecContext(t.Context(), "DELETE FROM session_message WHERE session_id = ?", id)
	require.NoError(t, err)
	sess, msgs, err = parseOpenCodeDBSession(path, id, "host-a")
	require.NoError(t, err)
	assert.Nil(t, sess)
	assert.Empty(t, msgs)
}

func TestOpenCodeV2CapturedWorkflow(t *testing.T) {
	t.Parallel()
	// Generated by OpenCode 1.18.25's /api/session v2 API, with scratch paths
	// replaced. This fixture is producer output, not assembled by the simulator.
	raw, err := os.ReadFile("../testdata/opencode_v2/messages.json")
	require.NoError(t, err)
	var rows []struct {
		ID      string         `json:"id"`
		Type    string         `json:"type"`
		Seq     int64          `json:"seq"`
		Created int64          `json:"time_created"`
		Updated int64          `json:"time_updated"`
		Data    jsontext.Value `json:"data"`
	}
	require.NoError(t, json.Unmarshal(raw, &rows))
	path, seed, writer := opencodefixture.NewDB(t)
	seed.AddProject("project-a", "/workspace/project-a")
	seed.AddSession("ses_captured", "project-a", "", "Count lines", 1788899250985, 1788899253026)
	_, err = writer.ExecContext(t.Context(), openCodeV2TestSchema)
	require.NoError(t, err)
	for _, row := range rows {
		_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES (?, 'ses_captured', ?, ?, ?, ?, ?)`, row.ID, row.Type, row.Seq, row.Created, row.Updated, string(row.Data))
		require.NoError(t, err)
	}
	sess, msgs, err := parseOpenCodeDBSession(path, "ses_captured", "host-a")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Len(t, msgs, 4)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, "Read input.txt using the read tool. Reply with the three words in order and the number of lines. Do not edit files or run other commands.", msgs[0].Content)
	assert.True(t, msgs[1].HasThinking)
	require.Len(t, msgs[1].ToolCalls, 1)
	call := msgs[1].ToolCalls[0]
	assert.Equal(t, "read", call.ToolName)
	assert.JSONEq(t, `{"path":"input.txt"}`, call.InputJSON)
	require.Len(t, call.ResultEvents, 2)
	assert.Equal(t, "alpha\nbeta\ngamma\n", call.ResultEvents[1].Content)
	assert.True(t, msgs[2].IsSystem)
	assert.Equal(t, "The three words in order are: **alpha**, **beta**, **gamma**.\n\nThe file has **3 lines**.", msgs[3].Content)
	assert.Equal(t, "big-pickle", msgs[3].Model)
	assert.Equal(t, 25, msgs[3].OutputTokens)
	assert.Equal(t, 3487, msgs[3].ContextTokens)
}

// Projection schema from anomalyco/opencode dff8fbc149fb, core/src/session/sql.ts.
// The producer retains session/message/part for v1 sessions in the same DB.
const openCodeV2TestSchema = `CREATE TABLE session_message (
 id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
 type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
 time_updated INTEGER NOT NULL, data TEXT NOT NULL
);
CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
CREATE INDEX session_message_time_created_idx ON session_message(time_created);`

func TestOpenCodeV2Projection(t *testing.T) {
	t.Parallel()
	path, seed, writer := opencodefixture.NewDB(t)
	t.Cleanup(func() { writer.Close() })
	seed.AddProject("project-a", "/workspace/project-a")
	seed.AddSession("ses_v2", "project-a", "ses_parent", "", 1700000000000, 1700000060000)
	_, err := writer.ExecContext(t.Context(), openCodeV2TestSchema)
	require.NoError(t, err)
	// IDs and timestamps deliberately disagree with event sequence order.
	_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES
 ('msg_a', 'ses_v2', 'assistant', 20, 1700000000000, 1700000000000,
 '{"agent":"build","model":{"id":"gpt-5.4","providerID":"openai"},"time":{"created":1700000000000},"content":[{"type":"text","id":"txt_a","text":"Draft"}]}'),
 ('msg_z', 'ses_v2', 'user', 10, 1700000000100, 1700000000100,
 '{"text":"Check the query","files":[],"agents":[],"time":{"created":1700000000100}}')`)
	require.NoError(t, err)
	sess, msgs, err := parseOpenCodeDBSession(path, "ses_v2", "host-a")
	require.NoError(t, err)
	require.NotNil(t, sess, "v2 conversation must be imported")
	require.Len(t, msgs, 2)
	assert.Equal(t, "Check the query", msgs[0].Content)
	assert.Equal(t, "Draft", msgs[1].Content)
	assert.Equal(t, "opencode:ses_parent", sess.ParentSessionID)
	assert.Equal(t, "Check the query", sess.FirstMessage)
	assert.Equal(t, "/workspace/project-a", sess.Cwd)
	before, err := ListOpenCodeSessionMeta(t.Context(), path)
	require.NoError(t, err)

	// Text.Ended, Tool.Success and Step.Ended update a projection in place.
	// A high session timestamp must not hide this child-only update.
	_, err = writer.ExecContext(t.Context(), `UPDATE session_message SET time_updated = 1700000001000, data =
 '{"agent":"build","model":{"id":"gpt-5.4","providerID":"openai"},
 "time":{"created":1700000000000,"completed":1700000001000},
 "tokens":{"input":100,"output":20,"reasoning":5,"cache":{"read":30,"write":0}},
 "content":[{"type":"reasoning","id":"z","text":"Inspect the plan"},
 {"type":"tool","id":"call_a","name":"bash","time":{"created":1700000000000,"completed":1700000000900},
 "state":{"status":"completed","input":{"command":"explain query"},"structured":{},"content":[{"type":"text","text":"Index scan"}]}},
 {"type":"text","id":"a","text":"Use the index"}]}' WHERE id = 'msg_a'`)
	require.NoError(t, err)
	after, err := ListOpenCodeSessionMeta(t.Context(), path)
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, before[0].FileMtime, after[0].FileMtime)
	assert.NotEqual(t, before[0].ChildDigest, after[0].ChildDigest)
	mtime, digest, composite, err := openCodeSessionCompositeMtime(t.Context(), writer, path, "ses_v2")
	require.NoError(t, err)
	assert.True(t, composite)
	assert.Equal(t, after[0].ChildDigest, digest)
	assert.Equal(t, after[0].FileMtime, mtime*1_000_000)
	sess, msgs, err = parseOpenCodeDBSession(path, "ses_v2", "host-a")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Len(t, msgs, 2)
	assert.Equal(t, "[Thinking]\nInspect the plan\n[/Thinking]\nUse the index", msgs[1].Content)
	assert.Equal(t, "Inspect the plan", msgs[1].ThinkingText)
	assert.True(t, msgs[1].HasThinking)
	assert.Equal(t, "gpt-5.4", msgs[1].Model)
	// v2 writers store output without reasoning; stored output adds it back.
	assert.JSONEq(t, `{"input_tokens":100,"output_tokens":25,"reasoning_tokens":5,"cache_read_input_tokens":30,"cache_creation_input_tokens":0}`, string(msgs[1].TokenUsage))
	assert.Equal(t, 25, msgs[1].OutputTokens)
	require.Len(t, msgs[1].ToolCalls, 1)
	call := msgs[1].ToolCalls[0]
	assert.Equal(t, "call_a", call.ToolUseID)
	assert.Equal(t, "bash", call.ToolName)
	assert.JSONEq(t, `{"command":"explain query"}`, call.InputJSON)
	require.Len(t, call.ResultEvents, 1)
	assert.Equal(t, "completed", call.ResultEvents[0].Status)
	assert.Equal(t, "Index scan", call.ResultEvents[0].Content)

	// Revert.Committed removes later projection rows without lowering session time.
	_, err = writer.ExecContext(t.Context(), `DELETE FROM session_message WHERE session_id = 'ses_v2' AND seq > 10`)
	require.NoError(t, err)
	reverted, err := ListOpenCodeSessionMeta(t.Context(), path)
	require.NoError(t, err)
	assert.NotEqual(t, after[0].ChildDigest, reverted[0].ChildDigest)
	_, msgs, err = parseOpenCodeDBSession(path, "ses_v2", "host-a")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, "Check the query", msgs[0].Content)
}

func TestOpenCodeV2MixedDatabase(t *testing.T) {
	path, seed, writer := opencodefixture.NewDB(t)
	_, err := writer.ExecContext(t.Context(), openCodeV2TestSchema)
	require.NoError(t, err)
	seed.AddProject("project-a", "/workspace/project-a")
	for _, id := range []string{"ses_v1", "ses_v2"} {
		seed.AddSession(id, "project-a", "", "Conversation", 1700000000000, 1700000001000)
		seed.AddMessage("msg_"+id, id, 1700000000000, 1700000000000, `{"role":"user"}`)
		seed.AddPart("prt_"+id, "msg_"+id, id, 1700000000000, 1700000000000, `{"type":"text","text":"Legacy conversation"}`)
	}
	_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES ('msg_ses_v2', 'ses_v2', 'user', 1, 1700000000000, 1700000000000, '{"text":"Projected conversation"}')`)
	require.NoError(t, err)
	for _, tc := range []struct{ id, text string }{{"ses_v1", "Legacy conversation"}, {"ses_v2", "Projected conversation"}} {
		t.Run(tc.id, func(t *testing.T) {
			assert.True(t, OpenCodeSQLiteSessionExists(t.Context(), path, tc.id))
			_, msgs, err := parseOpenCodeDBSession(path, tc.id, "host-a")
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			assert.Equal(t, tc.text, msgs[0].Content)
		})
	}
}

func TestOpenCodeV2PatchFiles(t *testing.T) {
	path, seed, writer := opencodefixture.NewDB(t)
	seed.AddProject("project-a", "/workspace/project-a")
	seed.AddSession("ses_a", "project-a", "", "", 1700000000000, 1700000001000)
	_, err := writer.ExecContext(t.Context(), openCodeV2TestSchema)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES ('msg_a', 'ses_a', 'assistant', 1, 1700000000000, 1700000001000, ?)`,
		`{"content":[{"type":"tool","id":"call_a","name":"patch","state":{"status":"completed","input":{"patchText":"*** Begin Patch\n*** Add File: a\n+hello\n*** Delete File: b\n*** End Patch"}}}]}`)
	require.NoError(t, err)
	_, msgs, err := parseOpenCodeDBSession(path, "ses_a", "host-a")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Len(t, msgs[0].ToolCalls, 2)
	assert.Equal(t, "Edit", msgs[0].ToolCalls[0].Category)
	assert.Equal(t, "a", msgs[0].ToolCalls[0].FilePath)
	assert.Equal(t, "b", msgs[0].ToolCalls[1].FilePath)
}

func TestOpenCodeV2ToolStates(t *testing.T) {
	for _, tc := range []struct{ name, tool, state, status, text string }{
		{"task", "task", `{"status":"completed","metadata":{"sessionId":"ses_child"},"content":[]}`, "completed", ""},
		{"subagent", "subagent", `{"status":"completed","metadata":{"sessionID":"ses_child"},"content":[]}`, "completed", ""},
		{"structured", "custom", `{"status":"completed","input":{},"structured":{"content":[1,2],"exit":"other"},"content":[{"type":"text","text":"Done"}]}`, "completed", "Done"},
		{"pending", "bash", `{"status":"pending","input":"{\"command\":"}`, "", ""},
		{"streaming", "shell", `{"status":"streaming","input":"{\"command\":"}`, "", ""},
		{"running", "bash", `{"status":"running","input":{"command":"query"},"structured":{},"content":[]}`, "", ""},
		{"failed", "read", `{"status":"error","input":{"path":"missing.txt"},"structured":{},"content":[],"error":{"type":"unknown","message":"File missing"}}`, "errored", "File missing"},
		{"exit", "bash", `{"status":"completed","input":{"command":"false"},"structured":{"exit":1},"content":[{"type":"text","text":"Command exited with code 1."}]}`, "errored", "Command exited with code 1."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, seed, writer := opencodefixture.NewDB(t)
			seed.AddProject("project-a", "/workspace/project-a")
			seed.AddSession("ses_a", "project-a", "", "", 1700000000000, 1700000001000)
			_, err := writer.ExecContext(t.Context(), openCodeV2TestSchema)
			require.NoError(t, err)
			_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES ('msg_a', 'ses_a', 'assistant', 1, 1700000000000, 1700000001000, ?)`,
				fmt.Sprintf(`{"content":[{"type":"tool","id":"call_a","name":%q,"state":%s,"time":{"created":1700000000000,"completed":1700000001000}}]}`, tc.tool, tc.state))
			require.NoError(t, err)
			_, msgs, err := parseOpenCodeDBSession(path, "ses_a", "host-a")
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			require.Len(t, msgs[0].ToolCalls, 1)
			call := msgs[0].ToolCalls[0]
			if tc.tool == "subagent" || tc.tool == "task" {
				assert.Equal(t, "opencode:ses_child", call.SubagentSessionID)
			}
			if tc.status == "" {
				assert.Empty(t, call.ResultEvents)
			} else {
				require.Len(t, call.ResultEvents, 1)
				assert.Equal(t, tc.status, call.ResultEvents[0].Status)
				assert.Equal(t, tc.text, call.ResultEvents[0].Content)
			}
		})
	}
}

func TestOpenCodeV2DispatchTiming(t *testing.T) {
	for _, tc := range []struct {
		name, status   string
		ran, completed int64
		wantEvents     int
		wantTerminal   string
	}{
		{name: "completed", status: "completed", ran: 1700000005000, completed: 1700000027000, wantEvents: 2, wantTerminal: "completed"},
		{name: "errored", status: "error", ran: 1700000030000, completed: 1700000030000, wantEvents: 2, wantTerminal: "errored"},
		{name: "missing-ran", status: "completed", completed: 1700000040000, wantEvents: 1, wantTerminal: "completed"},
		{name: "reversed", status: "completed", ran: 1700000060000, completed: 1700000050000, wantEvents: 1, wantTerminal: "completed"},
		{name: "zero-ran", status: "completed", completed: 1700000070000, wantEvents: 1, wantTerminal: "completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, seed, writer := opencodefixture.NewDB(t)
			seed.AddProject("project-a", "/workspace/project-a")
			seed.AddSession("ses_timing", "project-a", "", "", 1700000000000, 1700000080000)
			_, err := writer.ExecContext(t.Context(), openCodeV2TestSchema)
			require.NoError(t, err)
			data := fmt.Sprintf(
				`{"content":[{"type":"tool","id":"call_timing","name":"read","state":{"status":%q,"input":{"path":"file.txt"},"content":[{"type":"text","text":"done"}]},"time":{"created":1700000000000,"ran":%d,"completed":%d}}]}`,
				tc.status, tc.ran, tc.completed,
			)
			if tc.name == "missing-ran" {
				data = fmt.Sprintf(
					`{"content":[{"type":"tool","id":"call_timing","name":"read","state":{"status":%q,"input":{"path":"file.txt"},"content":[{"type":"text","text":"done"}]},"time":{"created":1700000000000,"completed":%d}}]}`,
					tc.status, tc.completed,
				)
			}
			_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES ('msg_timing', 'ses_timing', 'assistant', 1, 1700000000000, 1700000080000, ?)`, data)
			require.NoError(t, err)
			_, messages, err := parseOpenCodeDBSession(path, "ses_timing", "host-a")
			require.NoError(t, err)
			require.Len(t, messages, 1)
			require.Len(t, messages[0].ToolCalls, 1)
			events := messages[0].ToolCalls[0].ResultEvents
			require.Len(t, events, tc.wantEvents)
			terminal := events[len(events)-1]
			assert.Equal(t, tc.wantTerminal, terminal.Status)
			if tc.wantEvents == 2 {
				assert.Equal(t, "tool_execution", events[0].Source)
				assert.Equal(t, "started", events[0].Status)
				assert.Equal(t, time.UnixMilli(tc.ran), events[0].Timestamp)
				assert.Equal(t, "tool_execution", terminal.Source)
			}
			if tc.wantEvents == 1 {
				assert.Empty(t, terminal.Source)
			}
			assert.Equal(t, "done", terminal.Content)
		})
	}
}

func TestOpenCodeV2MessageKinds(t *testing.T) {
	for _, tc := range []struct {
		kind, data, content, attachment       string
		system, compact, tool, usage, invalid bool
	}{
		{kind: "system", data: `{"text":"System context"}`, content: "System context", system: true},
		{kind: "synthetic", data: `{"text":"Injected context"}`, content: "Injected context", system: true},
		{kind: "skill", data: `{"skill":"skill_a","name":"review","text":"Review instructions"}`, content: "Review instructions", system: true},
		{kind: "compaction", data: `{"status":"completed","summary":"Earlier work summary","recent":"recent context","reason":"auto"}`, content: "Earlier work summary", system: true, compact: true},
		{kind: "compaction", data: `{"status":"running","summary":"Partial summary","recent":"","reason":"manual"}`, content: "Partial summary", system: true},
		{kind: "user", data: `{"text":"","files":[{"name":"input.txt","mime":"text/plain","data":"YWxwaGEK","source":{"type":"inline"}}]}`, content: "[Attachment: input.txt]", attachment: "[Attachment: input.txt]\nalpha\n"},
		{kind: "user", data: `{"text":"","files":[{"mime":"image/png"}]}`, content: "[image]"},
		{kind: "user", data: `{"text":"Inspect this","files":[{"name":"plot.png","mime":"image/png","data":"","source":{"type":"inline"}}]}`, content: "Inspect this\n[image]\n[Attachment: plot.png]"},
		{kind: "user", data: `{"text":"","files":[{"name":"input.txt","mime":"text/plain","uri":"file:///workspace/project-a/input.txt"}]}`, content: "[Attachment: input.txt]"},
		{kind: "shell", data: `{"command":"echo hello","callID":"call_shell","output":"hello\n","time":{"created":1700000000000,"completed":1700000001000}}`, content: "echo hello", tool: true},
		{kind: "shell", data: `{"command":"echo hello","shellID":"shell_a","status":"exited","exit":0,"output":{"output":"hello\n","cursor":6,"size":6,"truncated":false},"time":{"created":1700000000000,"completed":1700000001000}}`, content: "echo hello", tool: true},
		{kind: "assistant", data: `{"model":{"id":"gpt-5.4"},"content":[],"tokens":{"input":0,"output":0,"reasoning":0,"cache":{"read":0,"write":0}}}`, usage: true},
		{kind: "user", data: `{"text":`, invalid: true},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			path, seed, writer := opencodefixture.NewDB(t)
			seed.AddProject("project-a", "/workspace/project-a")
			seed.AddSession("ses_a", "project-a", "", "", 1700000000000, 1700000001000)
			_, err := writer.ExecContext(t.Context(), openCodeV2TestSchema)
			require.NoError(t, err)
			_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES ('msg_a', 'ses_a', ?, 1, 1700000000000, 1700000001000, ?)`, tc.kind, tc.data)
			require.NoError(t, err)
			sess, msgs, err := parseOpenCodeDBSession(path, "ses_a", "host-a")
			if tc.invalid {
				require.Error(t, err)
				assert.Nil(t, sess)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, sess)
			if tc.attachment != "" {
				require.Len(t, msgs, 2)
				assert.Equal(t, tc.attachment, msgs[1].Content)
				assert.Equal(t, parser.SourceSubtypeToolResult, msgs[1].SourceSubtype)
			} else {
				require.Len(t, msgs, 1)
			}
			assert.Equal(t, tc.content, msgs[0].Content)
			assert.Equal(t, tc.system, msgs[0].IsSystem)
			assert.Equal(t, tc.compact, msgs[0].IsCompactBoundary)
			assert.Equal(t, tc.tool, msgs[0].HasToolUse)
			if tc.system {
				assert.Zero(t, sess.UserMessageCount)
			}
			if tc.tool {
				require.Len(t, msgs[0].ToolCalls, 1)
				assert.JSONEq(t, `{"command":"echo hello"}`, msgs[0].ToolCalls[0].InputJSON)
				require.Len(t, msgs[0].ToolCalls[0].ResultEvents, 1)
				assert.Equal(t, "hello\n", msgs[0].ToolCalls[0].ResultEvents[0].Content)
			}
			if tc.usage {
				assert.Equal(t, "gpt-5.4", msgs[0].Model)
				assert.True(t, msgs[0].HasContextTokens)
				assert.True(t, msgs[0].HasOutputTokens)
				assert.JSONEq(t, `{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`, string(msgs[0].TokenUsage))
			}
		})
	}
}

func TestOpenCodeV2CrossPathHistory(t *testing.T) {
	t.Parallel()
	// Reproduced with 1.18.25: the v2 API accepts an existing CLI session
	// and appends projections without converting its older message/part rows.
	path, seed, writer := opencodefixture.NewDB(t)
	seed.AddProject("project-a", "/workspace/project-a")
	seed.AddSession("ses_a", "project-a", "", "", 1000, 5000)
	for i, text := range []string{"Earlier CLI prompt", "Legacy copy", "Later CLI prompt"} {
		id := fmt.Sprintf("msg_%d", i)
		seed.AddMessage(id, "ses_a", int64(i+1)*1000, int64(i+1)*1000, `{"role":"user"}`)
		seed.AddPart("prt_"+id, id, "ses_a", int64(i+1)*1000, int64(i+1)*1000, fmt.Sprintf(`{"type":"text","text":%q}`, text))
	}
	_, err := writer.ExecContext(t.Context(), openCodeV2TestSchema)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES
 ('msg_1','ses_a','user',10,2000,2000,'{"text":"Projected copy"}'),
 ('msg_a','ses_a','assistant',20,2500,2500,'{"content":[{"type":"text","text":"First projected reply"}]}'),
 ('msg_b','ses_a','assistant',30,2400,2500,'{"content":[{"type":"text","text":"Second projected reply"}]}')`)
	require.NoError(t, err)
	sess, msgs, err := parseOpenCodeDBSession(path, "ses_a", "host-a")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Len(t, msgs, 5)
	assert.Equal(t, 3, sess.UserMessageCount)
	for i, want := range []string{"Earlier CLI prompt", "Projected copy", "First projected reply", "Second projected reply", "Later CLI prompt"} {
		assert.Equal(t, want, msgs[i].Content)
		assert.Equal(t, i, msgs[i].Ordinal)
	}
}

func TestOpenCodeV2UpgradeCoexistence(t *testing.T) {
	t.Parallel()
	path, seed, writer := opencodefixture.NewDB(t)
	seed.AddProject("project-a", "/workspace/project-a")
	for _, id := range []string{"ses_a", "ses_b"} {
		seed.AddSession(id, "project-a", "", "", 1000, 2000)
		seed.AddMessage("msg_"+id, id, 1000, 1000, `{"role":"user"}`)
		seed.AddPart("prt_"+id, "msg_"+id, id, 1000, 1000, `{"type":"text","text":"Legacy prompt"}`)
	}
	// The beta migration leaves session/message/part in place and commits
	// session_v2 metadata plus all its projections together, one session at a time.
	_, err := writer.ExecContext(t.Context(), `CREATE TABLE session_v2 (
 id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
 directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
 time_idle INTEGER);
 INSERT INTO session_v2 VALUES ('ses_b','project-a',NULL,NULL,'/workspace/project-a',1000,2000,4000),
 ('ses_c','project-a',NULL,NULL,'/workspace/project-a',1000,2000,5000);`)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES
 ('msg_ses_b','ses_b','user',1,1000,1000,'{"text":"Migrated prompt"}'),
 ('msg_ses_b_v2','ses_b','assistant',2,3000,3000,'{"content":[{"type":"text","text":"Post-upgrade v2 reply"}]}'),
 ('msg_ses_c','ses_c','user',1,1000,1000,'{"text":"Beta prompt"}')`)
	require.NoError(t, err)
	full, err := ListOpenCodeSessionMeta(t.Context(), path)
	require.NoError(t, err)
	watermarks, err := ListOpenCodeSessionWatermarkMeta(t.Context(), path)
	require.NoError(t, err)
	require.Len(t, full, 3)
	require.Len(t, watermarks, 3)
	for i, tc := range []struct {
		id    string
		texts []string
		ended int64
	}{
		{"ses_a", []string{"Legacy prompt"}, 2000},
		{"ses_b", []string{"Legacy prompt", "Post-upgrade v2 reply"}, 4000},
		{"ses_c", []string{"Beta prompt"}, 5000},
	} {
		assert.Equal(t, tc.id, full[i].SessionID)
		assert.Equal(t, tc.id, watermarks[i].SessionID)
		assert.True(t, OpenCodeSQLiteSessionExists(t.Context(), path, tc.id))
		mtime, digest, composite, err := openCodeSessionCompositeMtime(t.Context(), writer, path, tc.id)
		require.NoError(t, err)
		assert.True(t, composite)
		assert.Equal(t, full[i].FileMtime, mtime*1_000_000)
		assert.Equal(t, full[i].ChildDigest, digest)
		sess, msgs, err := parseOpenCodeDBSession(path, tc.id, "host-a")
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.Len(t, msgs, len(tc.texts))
		for j, want := range tc.texts {
			assert.Equal(t, want, msgs[j].Content)
		}
		assert.True(t, time.UnixMilli(tc.ended).Equal(sess.EndedAt))
	}
	// Execution completion alone must advance both passive and active freshness.
	_, err = writer.ExecContext(t.Context(), "UPDATE session_v2 SET time_idle = 6000 WHERE id = 'ses_c'")
	require.NoError(t, err)
	next, err := ListOpenCodeSessionWatermarkMeta(t.Context(), path)
	require.NoError(t, err)
	require.Len(t, next, 3)
	assert.Equal(t, int64(6000_000_000), next[2].FileMtime)
	mtime, err := OpenCodeSourceMtime(t.Context(), path+"#ses_c")
	require.NoError(t, err)
	assert.Equal(t, int64(6000_000_000), mtime)
	// The producer keeps v1 rows after migration, including after v2 deletion.
	// Its descending cursor excludes copied IDs while older IDs remain visible.
	_, err = writer.ExecContext(t.Context(), `CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
 INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"sessions","cursor":"ses_b"}');
 DELETE FROM session_v2 WHERE id = 'ses_b'`)
	require.NoError(t, err)
	full, err = ListOpenCodeSessionMeta(t.Context(), path)
	require.NoError(t, err)
	require.Len(t, full, 2)
	assert.Equal(t, "ses_a", full[0].SessionID)
	assert.Equal(t, "ses_c", full[1].SessionID)
	assert.False(t, OpenCodeSQLiteSessionExists(t.Context(), path, "ses_b"))
	_, _, found, err := openCodeSQLiteSessionWatermarkOnly(t.Context(), path, "ses_b")
	require.NoError(t, err)
	assert.False(t, found)
	_, err = writer.ExecContext(t.Context(), `UPDATE kv SET value = '{"phase":"completed"}' WHERE key = 'migration.v1-v2'`)
	require.NoError(t, err)
	watermarks, err = ListOpenCodeSessionWatermarkMeta(t.Context(), path)
	require.NoError(t, err)
	require.Len(t, watermarks, 1)
	assert.Equal(t, "ses_c", watermarks[0].SessionID)
	assert.False(t, OpenCodeSQLiteSessionExists(t.Context(), path, "ses_a"))
}

func TestOpenCodeV2UpgradePreservesV1TurnsTokensAndCost(t *testing.T) {
	t.Parallel()
	path, seed, writer := opencodefixture.NewDB(t)
	seed.AddProject("project-a", "/workspace/project-a")
	seed.AddSession("ses_up", "project-a", "", "Upgraded chat", 1000, 9000)

	// Turn 1: ordinary user prompt + synthetic system reminder (which v1-migration splits).
	seed.AddMessage("msg_01_user", "ses_up", 1000, 1000, `{"role":"user"}`)
	seed.AddPart("prt_01a", "msg_01_user", "ses_up", 1000, 1000, `{"type":"text","text":"Check this repo"}`)
	seed.AddPart("prt_01b", "msg_01_user", "ses_up", 1001, 1001, `{"type":"text","text":"System reminder","synthetic":true}`)
	seed.AddMessage("msg_02_asst", "ses_up", 2000, 2000, `{"role":"assistant","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}`)
	seed.AddPart("prt_02a", "msg_02_asst", "ses_up", 2000, 2000, `{"type":"text","text":"Initial answer"}`)
	seed.AddPart("prt_02b", "msg_02_asst", "ses_up", 2001, 2001, `{"type":"step-finish","cost":0.0135}`)

	// Turn 2: /review subtask command + assistant task answer (both dropped by v1-migration).
	seed.AddMessage("msg_03_subtask", "ses_up", 3000, 3000, `{"role":"user"}`)
	seed.AddPart("prt_03a", "msg_03_subtask", "ses_up", 3000, 3000, `{"type":"subtask","prompt":"Review the diff","command":"review","agent":"review"}`)
	seed.AddMessage("msg_04_review", "ses_up", 4000, 4000, `{"role":"assistant","parentID":"msg_03_subtask","modelID":"claude-sonnet-4-5","tokens":{"input":200,"output":1000,"cache":{"read":0,"write":0}},"cost":0.065}`)
	seed.AddPart("prt_04a", "msg_04_review", "ses_up", 4000, 4000, `{"type":"tool","callID":"call_rev","tool":"task","state":{"status":"completed","input":{"description":"review"},"output":"No issues found","metadata":{"sessionId":"ses_child"}}}`)
	seed.AddPart("prt_04b", "msg_04_review", "ses_up", 4001, 4001, `{"type":"step-finish","cost":0.065}`)

	// Turn 3: completed compaction (v1-migration writes msg_05_compact without tokens/cost and drops msg_06_summary).
	seed.AddMessage("msg_05_compact", "ses_up", 5000, 5000, `{"role":"user"}`)
	seed.AddPart("prt_05a", "msg_05_compact", "ses_up", 5000, 5000, `{"type":"compaction","auto":true}`)
	seed.AddMessage("msg_06_summary", "ses_up", 6000, 6000, `{"role":"assistant","parentID":"msg_05_compact","summary":true,"finish":"stop","modelID":"claude-sonnet-4-5","tokens":{"input":500,"output":6000,"cache":{"read":0,"write":0}},"cost":0.40}`)
	seed.AddPart("prt_06a", "msg_06_summary", "ses_up", 6000, 6000, `{"type":"text","text":"Compacted conversation summary"}`)
	seed.AddPart("prt_06b", "msg_06_summary", "ses_up", 6001, 6001, `{"type":"step-finish","cost":0.40}`)

	// Turn 4: failed compaction summary (omitted completely by v1-migration).
	seed.AddMessage("msg_07_fail_req", "ses_up", 7000, 7000, `{"role":"user"}`)
	seed.AddPart("prt_07a", "msg_07_fail_req", "ses_up", 7000, 7000, `{"type":"compaction","auto":true}`)
	seed.AddMessage("msg_08_fail_sum", "ses_up", 8000, 8000, `{"role":"assistant","parentID":"msg_07_fail_req","summary":true,"error":{"name":"APIError"},"modelID":"claude-sonnet-4-5","tokens":{"input":50,"output":25,"cache":{"read":0,"write":0}},"cost":0.005}`)
	seed.AddPart("prt_08a", "msg_08_fail_sum", "ses_up", 8000, 8000, `{"type":"text","text":"Partial failed summary"}`)
	seed.AddPart("prt_08b", "msg_08_fail_sum", "ses_up", 8001, 8001, `{"type":"step-finish","cost":0.005}`)

	// Also seed a second session that was migrated and then deleted in v2.
	seed.AddSession("ses_del", "project-a", "", "Deleted in v2", 1000, 2000)
	seed.AddMessage("msg_del_1", "ses_del", 1000, 1000, `{"role":"user"}`)
	seed.AddPart("prt_del_1", "msg_del_1", "ses_del", 1000, 1000, `{"type":"text","text":"Should stay deleted"}`)

	// Simulate OpenCode 2's v1-to-v2 migration output + a brand new v2 turn,
	// including a split synthetic row for msg_01_user at the same timestamp.
	const splitSynthID = "msg_01_user_synth"

	_, err := writer.ExecContext(t.Context(), `
		CREATE TABLE session_v2 (
			id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
			directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
			time_idle INTEGER
		);
		INSERT INTO session_v2 VALUES ('ses_up','project-a',NULL,'Upgraded chat','/workspace/project-a',1000,11000,11000);
		CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
	`)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `
		INSERT INTO session_message VALUES
		('msg_01_user','ses_up','user',1,1000,1000,'{"text":"Check this repo"}'),
		(?,'ses_up','synthetic',2,1000,1000,'{"text":"System reminder"}'),
		('msg_02_asst','ses_up','assistant',3,2000,2000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Initial answer"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}'),
		('msg_05_compact','ses_up','compaction',4,5000,6000,'{"status":"completed","summary":"Compacted conversation summary"}'),
		('msg_09_v2_user','ses_up','user',5,10000,10000,'{"text":"Follow up after v2 upgrade"}'),
		('msg_10_v2_asst','ses_up','assistant',6,11000,11000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Post-upgrade answer"}],"tokens":{"input":80,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":11000}}')
	`, splitSynthID)
	require.NoError(t, err)

	// Deleted v2 session must not come back.
	meta, err := ListOpenCodeSessionMeta(t.Context(), path)
	require.NoError(t, err)
	require.Len(t, meta, 1)
	assert.Equal(t, "ses_up", meta[0].SessionID)
	assert.False(t, OpenCodeSQLiteSessionExists(t.Context(), path, "ses_del"))

	sess, msgs, err := parseOpenCodeDBSession(path, "ses_up", "host-a")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, SourceVersionV2V1, sess.SourceVersion)

	// Expected messages:
	// 0: msg_01_user ("Check this repo")
	// 1: msg_01_user:attached ("System reminder") — splitSynthID NOT duplicated!
	// 2: msg_02_asst ("Initial answer", 300 out)
	// 3: msg_03_subtask ("/review\nReview the diff") — /review prompt preserved!
	// 4: msg_04_review (task tool call, 1000 out)
	// 5: msg_06_summary (compaction boundary, 6000 out, $0.40) — msg_05_compact NOT duplicated!
	// 6: msg_08_fail_sum ("Partial failed summary", 25 out)
	// 7: msg_09_v2_user ("Follow up after v2 upgrade")
	// 8: msg_10_v2_asst ("Post-upgrade answer", 150 out)
	var uuids []string
	var totalOut int
	var compactCount int
	for _, m := range msgs {
		uuids = append(uuids, m.SourceUUID)
		totalOut += m.OutputTokens
		if m.IsCompactBoundary {
			compactCount++
		}
	}
	assert.Equal(t, []string{
		"msg_01_user",
		"msg_01_user:attached",
		"msg_02_asst",
		"msg_03_subtask",
		"msg_04_review",
		"msg_06_summary",
		"msg_08_fail_sum",
		"msg_09_v2_user",
		"msg_10_v2_asst",
	}, uuids)
	assert.Equal(t, "/review\nReview the diff", msgs[3].Content)
	assert.Equal(t, parser.RoleUser, msgs[3].Role)
	assert.Equal(t, 1, compactCount, "v2 compaction copy must not duplicate v1 compaction summary")
	assert.Equal(t, 300+1000+6000+25+150, totalOut, "must retain v1 review, compaction, and failed-compaction tokens alongside v2 turns")
	assert.Equal(t, 300+1000+6000+25+150, sess.TotalOutputTokens)
	assert.Equal(t, int64(400000), gjson.GetBytes(msgs[5].TokenUsage, "recorded_cost_microdollars").Int())
}

func TestOpenCodeV2UpgradePreservesMarkdownAttachments(t *testing.T) {
	t.Parallel()
	path, seed, writer := opencodefixture.NewDB(t)
	seed.AddProject("project-a", "/workspace/project-a")
	seed.AddSession("ses_md", "project-a", "", "Markdown attachment chat", 1000, 6000)

	// Turn 1: user message with an inline data:text/markdown attachment.
	seed.AddMessage("msg_01_user", "ses_md", 1000, 1000, `{"role":"user"}`)
	seed.AddPart("prt_01a", "msg_01_user", "ses_md", 1000, 1000, `{"type":"text","text":"Read attached notes"}`)
	seed.AddPart("prt_01b", "msg_01_user", "ses_md", 1001, 1001, `{"type":"file","filename":"notes.md","mime":"text/markdown","url":"data:text/markdown;base64,IyBOb3RlcwpTZWFyY2hhYmxlIGJvZHkK"}`)
	seed.AddMessage("msg_02_asst", "ses_md", 2000, 2000, `{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":20,"cache":{"read":0,"write":0}}}`)
	seed.AddPart("prt_02a", "msg_02_asst", "ses_md", 2000, 2000, `{"type":"text","text":"Read it"}`)

	_, err := writer.ExecContext(t.Context(), `
		CREATE TABLE session_v2 (
			id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
			directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
			time_idle INTEGER
		);
		INSERT INTO session_v2 VALUES ('ses_md','project-a',NULL,'Markdown attachment chat','/workspace/project-a',1000,6000,6000);
		CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
	`)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `
		INSERT INTO session_message VALUES
		('msg_01_user','ses_md','user',1,1000,1000,'{"text":"Read attached notes","files":[{"name":"notes.md","mime":"text/markdown","data":"IyBOb3RlcwpTZWFyY2hhYmxlIGJvZHkK"}]}'),
		('msg_02_asst','ses_md','assistant',2,2000,2000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Read it"}],"tokens":{"input":10,"output":20,"cache":{"read":0,"write":0}}}'),
		('msg_05_new_user','ses_md','user',3,5000,5000,'{"text":"Follow up turn"}')
	`)
	require.NoError(t, err)

	sess, msgs, err := parseOpenCodeDBSession(path, "ses_md", "host-a")
	require.NoError(t, err)
	require.NotNil(t, sess)

	var uuids []string
	for _, m := range msgs {
		uuids = append(uuids, m.SourceUUID)
	}
	assert.Equal(t, []string{"msg_01_user", "msg_01_user:attached", "msg_02_asst", "msg_05_new_user"}, uuids)
	assert.Contains(t, msgs[1].Content, "Searchable body", "inline markdown attachment must remain searchable")
	assert.Equal(t, 20, sess.TotalOutputTokens)
}

func TestOpenCodeV2FreshnessTracksAuthoritativeV1Rows(t *testing.T) {
	t.Parallel()
	path, seed, writer := opencodefixture.NewDB(t)
	seed.AddProject("project-a", "/workspace/project-a")
	seed.AddSession("ses_fresh", "project-a", "", "Freshness", 1000, 3000)
	seed.AddMessage("msg_01", "ses_fresh", 1000, 1000, `{"role":"user"}`)
	seed.AddPart("prt_01", "msg_01", "ses_fresh", 1000, 1000, `{"type":"text","text":"hi"}`)
	seed.AddMessage("msg_02", "ses_fresh", 2000, 2000, `{"role":"assistant","parentID":"msg_01","summary":true,"finish":"stop","modelID":"claude-sonnet-4-5"}`)
	seed.AddPart("prt_02", "msg_02", "ses_fresh", 2000, 2000, `{"type":"text","text":"old summary"}`)

	_, err := writer.ExecContext(t.Context(), `
		CREATE TABLE session_v2 (
			id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
			directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
			time_idle INTEGER
		);
		INSERT INTO session_v2 VALUES ('ses_fresh','project-a',NULL,'Freshness','/workspace/project-a',1000,3000,3000);
	`)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `
		INSERT INTO session_message VALUES ('msg_01','ses_fresh','user',1,1000,1000,'{"text":"hi"}')
	`)
	require.NoError(t, err)

	metaBefore, err := ListOpenCodeSessionMeta(t.Context(), path)
	require.NoError(t, err)
	require.Len(t, metaBefore, 1)
	require.True(t, metaBefore[0].CompositeMtime)

	dbConn, err := openOpenCodeDB(path)
	require.NoError(t, err)
	defer dbConn.Close()
	mtimeBefore, digestBefore, compBefore, err := openCodeSessionCompositeMtime(t.Context(), dbConn, path, "ses_fresh")
	require.NoError(t, err)
	require.True(t, compBefore)
	assert.Equal(t, metaBefore[0].ChildDigest, digestBefore)

	// Update only a legacy v1 part row without touching session_v2 or session_message.
	_, err = writer.ExecContext(t.Context(), `UPDATE part SET time_updated = 9000, data = '{"type":"text","text":"updated summary"}' WHERE id = 'prt_02'`)
	require.NoError(t, err)

	metaAfter, err := ListOpenCodeSessionMeta(t.Context(), path)
	require.NoError(t, err)
	require.Len(t, metaAfter, 1)
	assert.Equal(t, int64(9000_000_000), metaAfter[0].FileMtime)
	assert.NotEqual(t, metaBefore[0].ChildDigest, metaAfter[0].ChildDigest)

	mtimeAfter, digestAfter, _, err := openCodeSessionCompositeMtime(t.Context(), dbConn, path, "ses_fresh")
	require.NoError(t, err)
	assert.Greater(t, mtimeAfter, mtimeBefore)
	assert.Equal(t, metaAfter[0].ChildDigest, digestAfter)
	assert.NotEqual(t, digestBefore, digestAfter)
}

func TestOpenCodeV2UpgradePreservesUnmigratedCompactionWithoutCompletedTimeAndSchemaInvalidAssistant(t *testing.T) {
	t.Parallel()
	path, seed, writer := opencodefixture.NewDB(t)
	seed.AddProject("project-a", "/workspace/project-a")
	seed.AddSession("ses_strict", "project-a", "", "Strict schema omissions", 1000, 9000)

	// Valid SessionV1 user and assistant migrated to session_message.
	seed.AddMessage("msg_01_user", "ses_strict", 1000, 1000,
		`{"role":"user","time":{"created":1000},"agent":"build","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}`)
	seed.AddPart("prt_01a", "msg_01_user", "ses_strict", 1000, 1000, `{"type":"text","text":"Check repo"}`)
	seed.AddMessage("msg_02_asst", "ses_strict", 2000, 2000,
		`{"role":"assistant","time":{"created":2000,"completed":2000},"parentID":"msg_01_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"build","agent":"build","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}}}`)
	seed.AddPart("prt_02a", "msg_02_asst", "ses_strict", 2000, 2000, `{"type":"text","text":"Initial answer"}`)

	// Compaction summary has finish="stop" but NO time.completed: AgentsView
	// decodes it, while OpenCode v1-migration omits it completely.
	seed.AddMessage("msg_03_compact", "ses_strict", 3000, 3000,
		`{"role":"user","time":{"created":3000},"agent":"build","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}`)
	seed.AddPart("prt_03a", "msg_03_compact", "ses_strict", 3000, 3000, `{"type":"compaction","auto":true}`)
	seed.AddMessage("msg_04_summary", "ses_strict", 4000, 4000,
		`{"role":"assistant","time":{"created":4000},"parentID":"msg_03_compact","summary":true,"finish":"stop","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"build","agent":"build","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.40,"tokens":{"input":500,"output":6000,"reasoning":0,"cache":{"read":0,"write":0}}}`)
	seed.AddPart("prt_04a", "msg_04_summary", "ses_strict", 4000, 4000, `{"type":"text","text":"Summary without time.completed"}`)

	// Trailing assistant missing required SessionV1.Assistant fields (path,
	// providerID, mode, agent, tokens.reasoning): OpenCode's strict schema
	// skips it as invalid-message, so it must not be mistaken for a revert.
	seed.AddMessage("msg_05_invalid", "ses_strict", 5000, 5000,
		`{"role":"assistant","time":{"created":5000},"parentID":"msg_01_user","modelID":"claude-sonnet-4-5","tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}}}`)
	seed.AddPart("prt_05a", "msg_05_invalid", "ses_strict", 5000, 5000, `{"type":"text","text":"Schema-skipped assistant"}`)

	_, err := writer.ExecContext(t.Context(), `
		CREATE TABLE session_v2 (
			id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
			directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
			time_idle INTEGER
		);
		INSERT INTO session_v2 VALUES ('ses_strict','project-a',NULL,'Strict schema omissions','/workspace/project-a',1000,9000,9000);
	`)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `
		INSERT INTO session_message VALUES
		('msg_01_user','ses_strict','user',1,1000,1000,'{"text":"Check repo"}'),
		('msg_02_asst','ses_strict','assistant',2,2000,2000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Initial answer"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}')
	`)
	require.NoError(t, err)

	sess, msgs, err := parseOpenCodeDBSession(path, "ses_strict", "host-a")
	require.NoError(t, err)
	require.NotNil(t, sess)
	var uuids []string
	for _, m := range msgs {
		uuids = append(uuids, m.SourceUUID)
	}
	assert.Equal(t, []string{"msg_01_user", "msg_02_asst", "msg_04_summary", "msg_05_invalid"}, uuids)
	assert.Equal(t, 300+6000+150, sess.TotalOutputTokens)
}

func TestOpenCodeV2UpgradePreservesV1060SessionAndMalformedAPIError(t *testing.T) {
	t.Parallel()
	path, seed, writer := opencodefixture.NewDB(t)
	seed.AddProject("project-a", "/workspace/project-a")
	seed.AddSession("ses_1060", "project-a", "", "OpenCode 1.0.60 chat", 1000, 9000)

	// OpenCode 1.0.60 omitted User.agent/User.model and Assistant.agent, so
	// OpenCode 2's v1-migration skips EVERY legacy message in this session.
	seed.AddMessage("msg_01_user", "ses_1060", 1000, 1000,
		`{"role":"user","time":{"created":1000}}`)
	seed.AddPart("prt_01a", "msg_01_user", "ses_1060", 1000, 1000, `{"type":"text","text":"Early 1.0.60 prompt"}`)
	seed.AddPart("prt_01b", "msg_01_user", "ses_1060", 1001, 1001, `{"type":"text","text":"plain file body","synthetic":true}`)
	seed.AddPart("prt_01c", "msg_01_user", "ses_1060", 1002, 1002, `{"type":"file","filename":"plain.txt","mime":"text/plain","url":"data:text/plain;base64,cGxhaW4gZmlsZSBib2R5"}`)
	seed.AddMessage("msg_02_asst", "ses_1060", 2000, 2000,
		`{"role":"assistant","time":{"created":2000,"completed":2000},"parentID":"msg_01_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"build","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}}}`)
	seed.AddPart("prt_02a", "msg_02_asst", "ses_1060", 2000, 2000, `{"type":"text","text":"Early 1.0.60 reply"}`)

	// Trailing assistant with a malformed APIError (string statusCode "429")
	// and another with fractional StructuredOutputError retries (1.5) are both
	// rejected by SessionV1 decoding and must not be mistaken for reverts.
	seed.AddMessage("msg_03_bad_err", "ses_1060", 3000, 3000,
		`{"role":"assistant","time":{"created":3000,"completed":3000},"parentID":"msg_01_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"build","agent":"build","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.005,"tokens":{"input":40,"output":50,"reasoning":0,"cache":{"read":0,"write":0}},"error":{"name":"APIError","data":{"message":"rate limited","isRetryable":true,"statusCode":"429"}}}`)
	seed.AddPart("prt_03a", "msg_03_bad_err", "ses_1060", 3000, 3000, `{"type":"text","text":"Partial before error"}`)
	seed.AddMessage("msg_03b_bad_retries", "ses_1060", 3500, 3500,
		`{"role":"assistant","time":{"created":3500,"completed":3500},"parentID":"msg_01_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"build","agent":"build","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.002,"tokens":{"input":10,"output":25,"reasoning":0,"cache":{"read":0,"write":0}},"error":{"name":"StructuredOutputError","data":{"message":"bad json","retries":1.5}}}`)
	seed.AddPart("prt_03b", "msg_03b_bad_retries", "ses_1060", 3500, 3500, `{"type":"text","text":"Partial before structured error"}`)

	_, err := writer.ExecContext(t.Context(), `
		CREATE TABLE session_v2 (
			id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
			directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
			time_idle INTEGER
		);
		INSERT INTO session_v2 VALUES ('ses_1060','project-a',NULL,'OpenCode 1.0.60 chat','/workspace/project-a',1000,9000,9000);
	`)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
	require.NoError(t, err)
	// Migration produced zero migrated v1 rows; user then sent one v2 prompt.
	_, err = writer.ExecContext(t.Context(), `
		INSERT INTO session_message VALUES
		('msg_04_v2_user','ses_1060','user',1,8000,8000,'{"text":"New v2 prompt"}')
	`)
	require.NoError(t, err)

	sess, msgs, err := parseOpenCodeDBSession(path, "ses_1060", "host-a")
	require.NoError(t, err)
	require.NotNil(t, sess)
	var uuids []string
	for _, m := range msgs {
		uuids = append(uuids, m.SourceUUID)
	}
	assert.Equal(t, []string{"msg_01_user", "msg_01_user:attached", "msg_02_asst", "msg_03_bad_err", "msg_03b_bad_retries", "msg_04_v2_user"}, uuids)
	assert.Equal(t, 300+50+25, sess.TotalOutputTokens)
	assert.Equal(t, 1, strings.Count(msgs[1].Content, "plain file body"), "plain-text attachment body must not be duplicated when synthetic text already contains it")
}

func TestOpenCodeMixedSchemaV1SessionTagsSourceVersionV1(t *testing.T) {
	t.Parallel()
	path, seed, writer := opencodefixture.NewDB(t)
	seed.AddProject("project-a", "/workspace/project-a")
	seed.AddSession("ses_mixed_v1", "project-a", "", "Unmigrated v1 in mixed schema", 1000, 2000)
	seed.AddMessage("msg_01_user", "ses_mixed_v1", 1000, 1000, `{"role":"user"}`)
	seed.AddPart("prt_01a", "msg_01_user", "ses_mixed_v1", 1000, 1000, `{"type":"text","text":"Legacy prompt"}`)
	seed.AddMessage("msg_02_asst", "ses_mixed_v1", 2000, 2000, `{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":20,"cache":{"read":0,"write":0}}}`)
	seed.AddPart("prt_02a", "msg_02_asst", "ses_mixed_v1", 2000, 2000, `{"type":"text","text":"Legacy reply"}`)

	// Database has session_message table (mixed schema), but ses_mixed_v1 still
	// lives only in the legacy session/message/part tables.
	_, err := writer.ExecContext(t.Context(), openCodeV2TestSchema)
	require.NoError(t, err)

	sess, msgs, err := parseOpenCodeDBSession(path, "ses_mixed_v1", "host-a")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Len(t, msgs, 2)
	assert.Equal(t, SourceVersionV1, sess.SourceVersion)
}

func TestOpenCodeV2CapturedAttachmentCompaction(t *testing.T) {
	t.Parallel()
	// Captured from beta 19381's prompt and compact APIs. The request had no
	// prompt text and carried input.txt as an inline text attachment.
	raw, err := os.ReadFile("../testdata/opencode_v2/attachment_compaction.json")
	require.NoError(t, err)
	var rows []struct {
		ID      string         `json:"id"`
		Type    string         `json:"type"`
		Seq     int64          `json:"seq"`
		Created int64          `json:"time_created"`
		Updated int64          `json:"time_updated"`
		Data    jsontext.Value `json:"data"`
	}
	require.NoError(t, json.Unmarshal(raw, &rows))
	path, seed, writer := opencodefixture.NewDB(t)
	seed.AddProject("project-a", "/workspace/project-a")
	seed.AddSession("ses_a", "project-a", "", "", 1788977900000, 1788977920000)
	_, err = writer.ExecContext(t.Context(), openCodeV2TestSchema)
	require.NoError(t, err)
	for _, row := range rows {
		_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES (?, 'ses_a', ?, ?, ?, ?, ?)`, row.ID, row.Type, row.Seq, row.Created, row.Updated, string(row.Data))
		require.NoError(t, err)
	}
	sess, msgs, err := parseOpenCodeDBSession(path, "ses_a", "host-a")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Len(t, msgs, 5)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, "[Attachment: input.txt]", msgs[0].Content)
	assert.Equal(t, parser.SourceSubtypeToolResult, msgs[1].SourceSubtype)
	assert.Equal(t, "[Attachment: input.txt]\nalpha\nbeta\ngamma\n", msgs[1].Content)
	assert.True(t, msgs[4].IsSystem)
	assert.True(t, msgs[4].IsCompactBoundary)
	assert.Contains(t, msgs[4].Content, "The user shared a file `input.txt` containing three lines")
}

func TestOpenCodeV2ToolFiles(t *testing.T) {
	// The file records follow the beta read tool's toModelContent output.
	raw, err := os.ReadFile("../testdata/opencode_v2/tool_files.json")
	require.NoError(t, err)
	var source struct {
		Content []struct {
			State struct {
				Content []map[string]string `json:"content"`
			} `json:"state"`
		} `json:"content"`
	}
	require.NoError(t, json.Unmarshal(raw, &source))
	for _, status := range []string{"completed", "error"} {
		t.Run(status, func(t *testing.T) {
			path, seed, writer := opencodefixture.NewDB(t)
			seed.AddProject("project-a", "/workspace/project-a")
			seed.AddSession("ses_files", "project-a", "", "Files", 1700000000000, 1700000002000)
			_, err := writer.ExecContext(t.Context(), openCodeV2TestSchema)
			require.NoError(t, err)
			data := string(raw)
			if status == "error" {
				data = strings.ReplaceAll(data, `"status": "completed"`, `"status": "error", "error": {"message": "Read failed"}`)
			}
			_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES ('msg_files', 'ses_files', 'assistant', 1, 1700000000000, 1700000002000, ?)`, data)
			require.NoError(t, err)
			_, messages, err := parseOpenCodeDBSession(path, "ses_files", "host-a")
			require.NoError(t, err)
			require.Len(t, messages, 1)
			require.Len(t, messages[0].ToolCalls, 2)
			for i, call := range messages[0].ToolCalls {
				require.Len(t, call.ResultEvents, 2)
				var blocks []map[string]string
				require.NoError(t, json.Unmarshal([]byte(call.ResultEvents[1].Content), &blocks))
				want := source.Content[i].State.Content
				if status == "error" {
					require.Len(t, blocks, len(want)+1)
					assert.Equal(t, map[string]string{"type": "text", "text": "Read failed"}, blocks[len(want)])
					assert.Equal(t, "errored", call.ResultEvents[1].Status)
				} else {
					require.Len(t, blocks, len(want))
					assert.Equal(t, "completed", call.ResultEvents[1].Status)
				}
				if i == 0 {
					assert.Equal(t, want[0], blocks[0])
					assert.Equal(t, "input_image", blocks[1]["type"])
					assert.Equal(t, want[1]["uri"], blocks[1]["image_url"])
					assert.Equal(t, "plot.png", blocks[1]["name"])
					assert.NotContains(t, blocks[1], "uri", "image policy must own the only payload copy")
					assert.Equal(t, want[2], blocks[2])
				} else {
					assert.Equal(t, want, blocks[:len(want)], "PDF, text payload, and external reference survive unchanged")
				}
			}
		})
	}
}

func TestOpenCodeV2LoneSurrogate(t *testing.T) {
	t.Parallel()
	path, seed, writer := opencodefixture.NewDB(t)
	seed.AddProject("project-a", "/workspace/project-a")
	seed.AddSession("ses_surrogate", "project-a", "", "Lone Surrogate", 1700000000000, 1700000003000)
	_, err := writer.ExecContext(t.Context(), openCodeV2TestSchema)
	require.NoError(t, err)

	assistantData := `{"role":"assistant","model":{"id":"claude-sonnet"},"content":[{"type":"tool","id":"call_1","name":"read","state":{"status":"completed","input":{"path":"a.txt"},"content":[{"type":"text","text":"before \ud835\n\nTi after"}]}}]}`
	userData := `{"text":"prompt \ud800 end"}`
	shellData := `{"command":"echo \udfff","output":"ok","callID":"call_sh","time":{"created":1700000002000,"completed":1700000002500}}`

	_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES
		('msg_u', 'ses_surrogate', 'user', 1, 1700000000000, 1700000000000, ?),
		('msg_a', 'ses_surrogate', 'assistant', 2, 1700000001000, 1700000001000, ?),
		('msg_s', 'ses_surrogate', 'shell', 3, 1700000002000, 1700000003000, ?)`,
		userData, assistantData, shellData)
	require.NoError(t, err)

	_, messages, err := parseOpenCodeDBSession(path, "ses_surrogate", "host-a")
	require.NoError(t, err)
	require.Len(t, messages, 3)

	assert.Contains(t, messages[0].Content, "prompt \ufffd end")
	require.Len(t, messages[1].ToolCalls, 1)
	require.Len(t, messages[1].ToolCalls[0].ResultEvents, 1)
	assert.Contains(t, messages[1].ToolCalls[0].ResultEvents[0].Content, "before \ufffd\n\nTi after")
	require.Len(t, messages[2].ToolCalls, 1)
	assert.Contains(t, messages[2].ToolCalls[0].InputJSON, "echo \ufffd")
}

// openCodeV2PartTestSchema is OpenCode's session_part table from migration
// 20261029002625_session_part (OpenCode 2.4).
const openCodeV2PartTestSchema = `CREATE TABLE session_part (
	message_id TEXT NOT NULL, session_id TEXT NOT NULL, ordinal INTEGER NOT NULL,
	type TEXT NOT NULL, call_id TEXT, time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL, data TEXT NOT NULL,
	CONSTRAINT session_part_pk PRIMARY KEY(message_id, ordinal)
);
CREATE INDEX session_part_session_message_idx ON session_part(session_id, message_id, ordinal);`

func TestOpenCodeV2SessionPartRows(t *testing.T) {
	t.Parallel()
	path, seed, writer := opencodefixture.NewDB(t)
	t.Cleanup(func() { writer.Close() })
	seed.AddProject("project-a", "/workspace/project-a")
	seed.AddSession("ses_parts", "project-a", "", "Parts", 1700000000000, 1700000001000)
	_, err := writer.ExecContext(t.Context(), openCodeV2TestSchema+";"+openCodeV2PartTestSchema)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES
	 ('msg_u', 'ses_parts', 'user', 1, 1700000000000, 1700000000000,
	  '{"text":"Inspect README","files":[],"time":{"created":1700000000000}}'),
	 ('msg_a', 'ses_parts', 'assistant', 2, 1700000001000, 1700000001000,
	  '{"agent":"build","model":{"id":"gpt-5.4"},"content":[],"time":{"created":1700000001000}}'),
	 ('msg_err', 'ses_parts', 'assistant', 3, 1700000002000, 1700000002000,
	  '{"agent":"build","model":{"id":"gpt-5.4"},"content":[],"time":{"created":1700000002000}}'),
	 ('msg_mixed', 'ses_parts', 'assistant', 4, 1700000003000, 1700000003000,
	  '{"agent":"build","model":{"id":"gpt-5.4"},"content":[{"type":"text","text":"Inline tail"}],"time":{"created":1700000003000}}')`)
	require.NoError(t, err)
	// Inserted out of ordinal order; OpenCode reads them by ordinal.
	_, err = writer.ExecContext(t.Context(), `INSERT INTO session_part VALUES
	 ('msg_a', 'ses_parts', 2, 'text', NULL, 1700000001200, 1700000001200,
	  '{"type":"text","text":"README says hello"}'),
	 ('msg_a', 'ses_parts', 0, 'reasoning', NULL, 1700000001050, 1700000001050,
	  '{"type":"reasoning","text":"Read the file first"}'),
	 ('msg_a', 'ses_parts', 1, 'tool', 'call_read', 1700000001100, 1700000001150,
	  '{"type":"tool","id":"call_read","name":"read","state":{"status":"completed","input":{"path":"README.md"},"content":[{"type":"text","text":"hello"}]},"time":{"created":1700000001100,"ran":1700000001110,"completed":1700000001150}}'),
	 ('msg_err', 'ses_parts', 0, 'tool', 'call_bash', 1700000002100, 1700000002200,
	  '{"type":"tool","id":"call_bash","name":"bash","state":{"status":"error","input":{"command":"false"},"error":{"type":"unknown","message":"exit status 1"}},"time":{"created":1700000002100}}'),
	 ('msg_mixed', 'ses_parts', 0, 'text', NULL, 1700000003100, 1700000003100,
	  '{"type":"text","text":"Part head"}')`)
	require.NoError(t, err)

	_, msgs, err := parseOpenCodeDBSession(path, "ses_parts", "host-a")
	require.NoError(t, err)
	require.Len(t, msgs, 4)
	assert.Equal(t, "Inspect README", msgs[0].Content)

	assert.Equal(t, "[Thinking]\nRead the file first\n[/Thinking]\nREADME says hello", msgs[1].Content)
	assert.Equal(t, "Read the file first", msgs[1].ThinkingText)
	assert.True(t, msgs[1].HasThinking)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "call_read", msgs[1].ToolCalls[0].ToolUseID)
	assert.Equal(t, "read", msgs[1].ToolCalls[0].ToolName)
	assert.JSONEq(t, `{"path":"README.md"}`, msgs[1].ToolCalls[0].InputJSON)
	require.NotEmpty(t, msgs[1].ToolCalls[0].ResultEvents)
	assert.Equal(t, "hello", msgs[1].ToolCalls[0].ResultEvents[len(msgs[1].ToolCalls[0].ResultEvents)-1].Content)

	require.Len(t, msgs[2].ToolCalls, 1)
	require.NotEmpty(t, msgs[2].ToolCalls[0].ResultEvents)
	failed := msgs[2].ToolCalls[0].ResultEvents[len(msgs[2].ToolCalls[0].ResultEvents)-1]
	assert.Equal(t, "errored", failed.Status)
	assert.Equal(t, "exit status 1", failed.Content)

	// A message an older OpenCode build rewrote after its parts moved keeps
	// both; OpenCode shows the part rows before the inline content.
	assert.Equal(t, "Part head\nInline tail", msgs[3].Content)
}

func TestOpenCodeV2SessionPartFreshness(t *testing.T) {
	t.Parallel()
	path, seed, writer := opencodefixture.NewDB(t)
	t.Cleanup(func() { writer.Close() })
	seed.AddProject("project-a", "/workspace/project-a")
	seed.AddSession("ses_parts", "project-a", "", "Parts", 1700000000000, 1700000001000)
	seed.AddSession("ses_inline", "project-a", "", "Inline", 1700000000000, 1700000001000)
	_, err := writer.ExecContext(t.Context(), openCodeV2TestSchema)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES
	 ('msg_a', 'ses_parts', 'assistant', 1, 1700000001000, 1700000001000,
	  '{"model":{"id":"gpt-5.4"},"content":[],"time":{"created":1700000001000}}'),
	 ('msg_b', 'ses_inline', 'assistant', 1, 1700000001000, 1700000001000,
	  '{"model":{"id":"gpt-5.4"},"content":[{"type":"text","text":"Inline"}],"time":{"created":1700000001000}}')`)
	require.NoError(t, err)

	metaByID := func(id string) OpenCodeSessionMeta {
		t.Helper()
		metas, err := ListOpenCodeSessionMeta(t.Context(), path)
		require.NoError(t, err)
		for _, meta := range metas {
			if meta.SessionID != id {
				continue
			}
			// Discovery and the single-session fingerprint must agree.
			mtime, digest, composite, err := openCodeSessionCompositeMtime(t.Context(), writer, path, id)
			require.NoError(t, err)
			assert.True(t, composite)
			assert.Equal(t, meta.FileMtime, mtime*1_000_000)
			assert.Equal(t, meta.ChildDigest, digest)
			return meta
		}
		require.FailNowf(t, "missing session", "%s", id)
		return OpenCodeSessionMeta{}
	}

	// Upgrading OpenCode adds the table; sessions without parts keep their
	// fingerprint, so an upgrade does not reparse the whole archive.
	inlineBefore := metaByID("ses_inline")
	_, err = writer.ExecContext(t.Context(), openCodeV2PartTestSchema)
	require.NoError(t, err)
	assert.Equal(t, inlineBefore.ChildDigest, metaByID("ses_inline").ChildDigest)

	_, err = writer.ExecContext(t.Context(), `INSERT INTO session_part VALUES
	 ('msg_a', 'ses_parts', 0, 'text', NULL, 1700000002000, 1700000002000, '{"type":"text","text":"Draft"}'),
	 ('msg_a', 'ses_parts', 1, 'text', NULL, 1700000002500, 1700000002500, '{"type":"text","text":"More"}')`)
	require.NoError(t, err)
	streamed := metaByID("ses_parts")
	assert.Equal(t, int64(1700000002500_000_000), streamed.FileMtime)
	sess, _, err := parseOpenCodeDBSession(path, "ses_parts", "host-a")
	require.NoError(t, err)
	assert.Equal(t, int64(1700000002500_000_000), sess.File.Mtime)

	// A rewrite of an earlier part leaves the newest time_updated alone, so
	// only the per-part identity can notice it.
	_, err = writer.ExecContext(t.Context(), `UPDATE session_part SET time_updated = 1700000002200,
	 data = '{"type":"text","text":"Final"}' WHERE message_id = 'msg_a' AND ordinal = 0`)
	require.NoError(t, err)
	rewritten := metaByID("ses_parts")
	assert.Equal(t, streamed.FileMtime, rewritten.FileMtime)
	assert.NotEqual(t, streamed.ChildDigest, rewritten.ChildDigest)
	_, msgs, err := parseOpenCodeDBSession(path, "ses_parts", "host-a")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, "Final\nMore", msgs[0].Content)

	// OpenCode deletes stale trailing parts when a message's content shrinks.
	_, err = writer.ExecContext(t.Context(), `DELETE FROM session_part WHERE message_id = 'msg_a' AND ordinal = 1`)
	require.NoError(t, err)
	assert.NotEqual(t, rewritten.ChildDigest, metaByID("ses_parts").ChildDigest)
}

func TestOpenCodeV2RecordedCost(t *testing.T) {
	const tokens = `"tokens":{"input":1000,"output":200,"reasoning":0,"cache":{"read":0,"write":0}}`
	for _, tc := range []struct {
		name, data string
		want       *int64
	}{
		{
			name: "streamed step keeps its cost",
			data: `{"model":{"id":"gpt-5.4","providerID":"openai"},"content":[{"type":"text","text":"Done"}],` + tokens + `,"cost":0.0123,"time":{"created":1700000000000,"streamed":1700000000500,"completed":1700000001000}}`,
			want: new(int64(12300)),
		},
		{
			// ChatGPT subscription models and reported zero charges.
			name: "streamed step keeps a zero cost",
			data: `{"model":{"id":"gpt-5.4","providerID":"openai"},"content":[{"type":"text","text":"Done"}],` + tokens + `,"cost":0,"time":{"created":1700000000000,"streamed":1700000000500,"completed":1700000001000}}`,
			want: new(int64(0)),
		},
		{
			// Writers before v2.0.27 and Kilo's v2 writer hardcode 0.
			name: "zero cost without streamed time is a placeholder",
			data: `{"model":{"id":"gpt-5.4","providerID":"openai"},"content":[{"type":"text","text":"Done"}],` + tokens + `,"cost":0,"time":{"created":1700000000000,"completed":1700000001000}}`,
		},
		{
			// The v1 migration copies the legacy message cost without streamed time.
			name: "migrated message keeps a positive cost",
			data: `{"model":{"id":"gpt-5.4","providerID":"openai"},"content":[{"type":"text","text":"Done"}],` + tokens + `,"cost":0.5,"time":{"created":1700000000000,"completed":1700000001000}}`,
			want: new(int64(500000)),
		},
		{
			name: "missing cost",
			data: `{"model":{"id":"gpt-5.4","providerID":"openai"},"content":[{"type":"text","text":"Done"}],` + tokens + `,"time":{"created":1700000000000,"streamed":1700000000500,"completed":1700000001000}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, seed, writer := opencodefixture.NewDB(t)
			seed.AddProject("project-a", "/workspace/project-a")
			seed.AddSession("ses_a", "project-a", "", "", 1700000000000, 1700000001000)
			_, err := writer.ExecContext(t.Context(), openCodeV2TestSchema)
			require.NoError(t, err)
			_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES ('msg_a', 'ses_a', 'assistant', 1, 1700000000000, 1700000001000, ?)`, tc.data)
			require.NoError(t, err)
			_, msgs, err := parseOpenCodeDBSession(path, "ses_a", "host-a")
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			assert.Equal(t, 1200, msgs[0].ContextTokens+msgs[0].OutputTokens)
			cost, ok := msgs[0].RecordedCost()
			if tc.want == nil {
				assert.False(t, ok, "recorded cost %v", cost)
				return
			}
			require.True(t, ok)
			assert.Equal(t, *tc.want, cost.Microdollars)
		})
	}
}

func TestOpenCodeV2CompactionUsage(t *testing.T) {
	t.Parallel()
	path, seed, writer := opencodefixture.NewDB(t)
	seed.AddProject("project-a", "/workspace/project-a")
	seed.AddSession("ses_a", "project-a", "", "", 1700000000000, 1700000004000)
	_, err := writer.ExecContext(t.Context(), openCodeV2TestSchema)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES
 ('msg_user', 'ses_a', 'user', 1, 1700000000000, 1700000000000, '{"text":"Summarize the plan","files":[],"time":{"created":1700000000000}}'),
 ('msg_done', 'ses_a', 'compaction', 2, 1700000001000, 1700000002000,
 '{"status":"completed","reason":"auto","summary":"Earlier work summary","model":{"id":"gpt-5.4","providerID":"openai"},"cost":0.042,"tokens":{"input":9000,"output":300,"reasoning":100,"cache":{"read":1000,"write":0}},"time":{"created":1700000001000}}'),
 ('msg_failed', 'ses_a', 'compaction', 3, 1700000003000, 1700000004000,
 '{"status":"failed","reason":"manual","error":{"type":"unknown","message":"overloaded"},"cost":0.01,"tokens":{"input":500,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1700000003000}}')`)
	require.NoError(t, err)
	sess, msgs, err := parseOpenCodeDBSession(path, "ses_a", "host-a")
	require.NoError(t, err)
	require.NotNil(t, sess)
	// The failed compaction has no summary and names no model, so it adds no row.
	require.Len(t, msgs, 3)
	assert.Equal(t, 1, sess.UserMessageCount)

	usage, boundary := msgs[1], msgs[2]
	assert.Equal(t, parser.RoleAssistant, usage.Role)
	assert.True(t, usage.IsSystem)
	assert.Empty(t, usage.Content)
	assert.Equal(t, "gpt-5.4", usage.Model)
	assert.Equal(t, 1, usage.Ordinal)
	assert.JSONEq(t, `{"input_tokens":9000,"output_tokens":400,"reasoning_tokens":100,"cache_read_input_tokens":1000,"cache_creation_input_tokens":0,"recorded_cost_microdollars":42000}`, string(usage.TokenUsage))
	cost, ok := usage.RecordedCost()
	require.True(t, ok)
	assert.Equal(t, int64(42000), cost.Microdollars)

	assert.Equal(t, 2, boundary.Ordinal)
	assert.True(t, boundary.IsCompactBoundary)
	assert.Equal(t, "Earlier work summary", boundary.Content)
	assert.Empty(t, boundary.TokenUsage)
	assert.Empty(t, boundary.Model)

	assert.Equal(t, 9000+1000, sess.PeakContextTokens)
	assert.Equal(t, 400, sess.TotalOutputTokens)
}

func TestOpenCodeV2UpgradeFallsBackToV2CopyAndPreservesInterleavedTurns(t *testing.T) {
	t.Parallel()

	t.Run("unreadable_v1_prompt_keeps_intact_v2_copy", func(t *testing.T) {
		t.Parallel()
		path, seed, writer := opencodefixture.NewDB(t)
		seed.AddProject("project-a", "/workspace/project-a")
		seed.AddSession("ses_fallback", "project-a", "", "Fallback chat", 1000, 4000)

		// v1 prompt row lost its part row, while v1 assistant reply is intact.
		seed.AddMessage("msg_01_user", "ses_fallback", 1000, 1000, `{"role":"user"}`)
		seed.AddMessage("msg_02_asst", "ses_fallback", 2000, 2000, `{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":250,"cache":{"read":0,"write":0}},"cost":0.01}`)
		seed.AddPart("prt_02a", "msg_02_asst", "ses_fallback", 2000, 2000, `{"type":"text","text":"Legacy answer"}`)

		_, err := writer.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_fallback','project-a',NULL,'Fallback chat','/workspace/project-a',1000,4000,4000);
		`)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), `
			INSERT INTO session_message VALUES
				('msg_01_user','ses_fallback','user',1,1000,1000,'{"text":"Intact v2 prompt"}'),
				('msg_02_asst','ses_fallback','assistant',2,2000,2000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Legacy answer"}],"tokens":{"input":100,"output":250,"cache":{"read":0,"write":0}},"cost":0.01}')
		`)
		require.NoError(t, err)

		sess, msgs, err := parseOpenCodeDBSession(path, "ses_fallback", "host-a")
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.Len(t, msgs, 2)
		assert.Equal(t, "msg_01_user", msgs[0].SourceUUID)
		assert.Equal(t, "Intact v2 prompt", msgs[0].Content)
		assert.Equal(t, "msg_02_asst", msgs[1].SourceUUID)
		assert.Equal(t, 250, sess.TotalOutputTokens)
	})

	t.Run("interleaved_tool_only_replies_and_repeated_prompts_survive", func(t *testing.T) {
		t.Parallel()
		path, seed, writer := opencodefixture.NewDB(t)
		seed.AddProject("project-a", "/workspace/project-a")
		seed.AddSession("ses_interleave", "project-a", "", "Interleaved chat", 1000, 6000)

		// v1 has prompt ("continue"), a tool-only assistant reply (empty text),
		// and a later v1 prompt ("continue") at timestamp 5000.
		seed.AddMessage("msg_01_user", "ses_interleave", 1000, 1000, `{"role":"user"}`)
		seed.AddPart("prt_01a", "msg_01_user", "ses_interleave", 1000, 1000, `{"type":"text","text":"continue"}`)
		seed.AddMessage("msg_02_tool", "ses_interleave", 2000, 2000, `{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":120,"cache":{"read":0,"write":0}},"cost":0.01}`)
		seed.AddPart("prt_02a", "msg_02_tool", "ses_interleave", 2000, 2000, `{"type":"tool","callID":"call_v1","tool":"read","state":{"status":"completed","input":{"filePath":"a.go"},"output":"ok"}}`)
		seed.AddMessage("msg_05_user", "ses_interleave", 5000, 5000, `{"role":"user"}`)
		seed.AddPart("prt_05a", "msg_05_user", "ses_interleave", 5000, 5000, `{"type":"text","text":"final"}`)

		_, err := writer.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_interleave','project-a',NULL,'Interleaved chat','/workspace/project-a',1000,6000,6000);
		`)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
		require.NoError(t, err)
		// v2 has distinct-ID messages interleaved BEFORE v1's max timestamp (5000):
		// a repeated user prompt "continue" and a second tool-only assistant reply.
		_, err = writer.ExecContext(t.Context(), `
			INSERT INTO session_message VALUES
				('msg_01_user','ses_interleave','user',1,1000,1000,'{"text":"continue"}'),
				('msg_02_tool','ses_interleave','assistant',2,2000,2000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"tool","id":"call_v1","name":"read","state":{"status":"completed","input":{"filePath":"a.go"},"output":"ok"}}],"tokens":{"input":100,"output":120,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":2000}}'),
				('msg_03_v2_user','ses_interleave','user',3,3000,3000,'{"text":"continue"}'),
				('msg_04_v2_tool','ses_interleave','assistant',4,4000,4000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"tool","id":"call_v2","name":"read","state":{"status":"completed","input":{"filePath":"b.go"},"output":"ok"}}],"tokens":{"input":80,"output":200,"cache":{"read":0,"write":0}},"cost":0.02,"time":{"streamed":4000}}'),
				('msg_05_user','ses_interleave','user',5,5000,5000,'{"text":"final"}')
		`)
		require.NoError(t, err)

		sess, msgs, err := parseOpenCodeDBSession(path, "ses_interleave", "host-a")
		require.NoError(t, err)
		require.NotNil(t, sess)
		var uuids []string
		for _, m := range msgs {
			uuids = append(uuids, m.SourceUUID)
		}
		assert.Equal(t, []string{"msg_01_user", "msg_02_tool", "msg_03_v2_user", "msg_04_v2_tool", "msg_05_user"}, uuids)
		assert.Equal(t, 120+200, sess.TotalOutputTokens)
	})

	t.Run("part_stripped_v1_reply_keeps_intact_v2_answer_and_cost", func(t *testing.T) {
		t.Parallel()
		path, seed, writer := opencodefixture.NewDB(t)
		seed.AddProject("project-a", "/workspace/project-a")
		seed.AddSession("ses_stripped", "project-a", "", "Stripped reply", 1000, 4000)

		seed.AddMessage("msg_01_user", "ses_stripped", 1000, 1000, `{"role":"user"}`)
		seed.AddPart("prt_01a", "msg_01_user", "ses_stripped", 1000, 1000, `{"type":"text","text":"Check repo"}`)
		// Legacy assistant row has tokens in message.data, but its text and step-finish parts were removed.
		seed.AddMessage("msg_02_asst", "ses_stripped", 2000, 2000, `{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}`)

		_, err := writer.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_stripped','project-a',NULL,'Stripped reply','/workspace/project-a',1000,4000,4000);
		`)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), `
			INSERT INTO session_message VALUES
				('msg_01_user','ses_stripped','user',1,1000,1000,'{"text":"Check repo"}'),
				('msg_02_asst','ses_stripped','assistant',2,2000,2000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Intact v2 answer"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}')
		`)
		require.NoError(t, err)

		sess, msgs, err := parseOpenCodeDBSession(path, "ses_stripped", "host-a")
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.Len(t, msgs, 2)
		assert.Equal(t, "Intact v2 answer", msgs[1].Content)
		assert.Equal(t, int64(13500), gjson.GetBytes(msgs[1].TokenUsage, "recorded_cost_microdollars").Int())
		assert.Equal(t, 300, sess.TotalOutputTokens)
	})

	t.Run("partially_missing_v1_prompt_keeps_intact_v2_prompt_without_duplicating_reminder", func(t *testing.T) {
		t.Parallel()
		path, seed, writer := opencodefixture.NewDB(t)
		seed.AddProject("project-a", "/workspace/project-a")
		seed.AddSession("ses_partial_prompt", "project-a", "", "Partial prompt", 1000, 4000)

		// Legacy user prompt lost its main text part and only kept its synthetic reminder.
		seed.AddMessage("msg_01_user", "ses_partial_prompt", 1000, 1000, `{"role":"user"}`)
		seed.AddPart("prt_01b", "msg_01_user", "ses_partial_prompt", 1001, 1001, `{"type":"text","text":"System reminder","synthetic":true}`)
		seed.AddMessage("msg_02_asst", "ses_partial_prompt", 2000, 2000, `{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":200,"cache":{"read":0,"write":0}},"cost":0.01}`)
		seed.AddPart("prt_02a", "msg_02_asst", "ses_partial_prompt", 2000, 2000, `{"type":"text","text":"Answer"}`)

		_, err := writer.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_partial_prompt','project-a',NULL,'Partial prompt','/workspace/project-a',1000,4000,4000);
		`)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), `
			INSERT INTO session_message VALUES
				('msg_01_user','ses_partial_prompt','user',1,1000,1000,'{"text":"Check this repo"}'),
				('msg_01_synth','ses_partial_prompt','synthetic',2,1000,1000,'{"text":"System reminder"}'),
				('msg_02_asst','ses_partial_prompt','assistant',3,2000,2000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Answer"}],"tokens":{"input":100,"output":200,"cache":{"read":0,"write":0}},"cost":0.01}')
		`)
		require.NoError(t, err)

		sess, msgs, err := parseOpenCodeDBSession(path, "ses_partial_prompt", "host-a")
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.Len(t, msgs, 3)
		assert.Equal(t, "Check this repo", msgs[0].Content)
		assert.Equal(t, "System reminder", msgs[1].Content)
		assert.True(t, msgs[1].IsSystem)
		assert.Equal(t, "Answer", msgs[2].Content)
	})

	t.Run("committed_revert_deletes_reverted_v1_turns", func(t *testing.T) {
		t.Parallel()
		path, seed, writer := opencodefixture.NewDB(t)
		seed.AddProject("project-a", "/workspace/project-a")
		seed.AddSession("ses_revert", "project-a", "", "Reverted chat", 1000, 6000)

		// Valid migratable Turn 1 + Turn 2 in legacy tables.
		seed.AddMessage("msg_01_user", "ses_revert", 1000, 1000, `{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1000}}`)
		seed.AddPart("prt_01a", "msg_01_user", "ses_revert", 1000, 1000, `{"type":"text","text":"Turn 1"}`)
		seed.AddMessage("msg_02_asst", "ses_revert", 2000, 2000, `{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":2000}}`)
		seed.AddPart("prt_02a", "msg_02_asst", "ses_revert", 2000, 2000, `{"type":"text","text":"Reply 1"}`)
		seed.AddMessage("msg_03_user", "ses_revert", 3000, 3000, `{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":3000}}`)
		seed.AddPart("prt_03a", "msg_03_user", "ses_revert", 3000, 3000, `{"type":"text","text":"Reverted turn"}`)
		seed.AddMessage("msg_04_asst", "ses_revert", 4000, 4000, `{"role":"assistant","parentID":"msg_03_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.02,"tokens":{"input":100,"output":400,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":4000}}`)
		seed.AddPart("prt_04a", "msg_04_asst", "ses_revert", 4000, 4000, `{"type":"text","text":"Reverted reply"}`)

		_, err := writer.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_revert','project-a',NULL,'Reverted chat','/workspace/project-a',1000,6000,6000);
		`)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
		require.NoError(t, err)
		// Committed revert deleted msg_03_user and msg_04_asst from session_message, then Turn 3 was appended.
		_, err = writer.ExecContext(t.Context(), `
			INSERT INTO session_message VALUES
				('msg_01_user','ses_revert','user',1,1000,1000,'{"text":"Turn 1"}'),
				('msg_02_asst','ses_revert','assistant',2,2000,2000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Reply 1"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}'),
				('msg_05_user','ses_revert','user',3,5000,5000,'{"text":"Replacement turn"}'),
				('msg_06_asst','ses_revert','assistant',4,6000,6000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":6000}}')
		`)
		require.NoError(t, err)

		sess, msgs, err := parseOpenCodeDBSession(path, "ses_revert", "host-a")
		require.NoError(t, err)
		require.NotNil(t, sess)
		var uuids []string
		for _, m := range msgs {
			uuids = append(uuids, m.SourceUUID)
		}
		assert.Equal(t, []string{"msg_01_user", "msg_02_asst", "msg_05_user", "msg_06_asst"}, uuids)
		assert.Equal(t, 450, sess.TotalOutputTokens)
	})

	t.Run("distinct_tool_migration_system_notice_sharing_timestamp_is_preserved", func(t *testing.T) {
		t.Parallel()
		path, seed, writer := opencodefixture.NewDB(t)
		seed.AddProject("project-a", "/workspace/project-a")
		seed.AddSession("ses_sysnotice", "project-a", "", "System notice", 1000, 2000)

		seed.AddMessage("msg_01_user", "ses_sysnotice", 1000, 1000, `{"role":"user"}`)
		seed.AddPart("prt_01a", "msg_01_user", "ses_sysnotice", 1000, 1000, `{"type":"text","text":"Check repo"}`)
		seed.AddPart("prt_01b", "msg_01_user", "ses_sysnotice", 1000, 1000, `{"type":"text","text":"System reminder","synthetic":true}`)

		_, err := writer.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_sysnotice','project-a',NULL,'System notice','/workspace/project-a',1000,2000,2000);
		`)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), `
			INSERT INTO session_message VALUES
				('msg_01_user','ses_sysnotice','user',1,1000,1000,'{"text":"Check repo"}'),
				('msg_01_synth','ses_sysnotice','synthetic',2,1000,1000,'{"text":"System reminder"}'),
				('msg_01_tool_notice','ses_sysnotice','system',3,1000,1000,'{"text":"This session was migrated from an older version of OpenCode. Tool names have changed."}')
		`)
		require.NoError(t, err)

		sess, msgs, err := parseOpenCodeDBSession(path, "ses_sysnotice", "host-a")
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.Len(t, msgs, 3)
		assert.Equal(t, "Check repo", msgs[0].Content)
		assert.Equal(t, "System reminder", msgs[1].Content)
		assert.Equal(t, "This session was migrated from an older version of OpenCode. Tool names have changed.", msgs[2].Content)
		assert.True(t, msgs[2].IsSystem)
	})

	t.Run("zero_cost_answer_missing_legacy_text_and_missing_middle_prompt_part_fall_back_to_v2", func(t *testing.T) {
		t.Parallel()
		path, seed, writer := opencodefixture.NewDB(t)
		seed.AddProject("project-a", "/workspace/project-a")
		seed.AddSession("ses_zero_mid", "project-a", "", "Zero cost and middle part", 1000, 2000)

		// User prompt had three parts; the middle part is missing from legacy part table.
		seed.AddMessage("msg_01_user", "ses_zero_mid", 1000, 1000, `{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1000}}`)
		seed.AddPart("prt_01a", "msg_01_user", "ses_zero_mid", 1000, 1000, `{"type":"text","text":"First line"}`)
		seed.AddPart("prt_01c", "msg_01_user", "ses_zero_mid", 1002, 1002, `{"type":"text","text":"Third line"}`)

		// Assistant reply recorded $0 cost, and its legacy text part disappeared.
		seed.AddMessage("msg_02_asst", "ses_zero_mid", 2000, 2000, `{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0,"tokens":{"input":100,"output":250,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":2000}}`)
		seed.AddPart("prt_02_step", "msg_02_asst", "ses_zero_mid", 2001, 2001, `{"type":"step-finish","cost":0}`)

		_, err := writer.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_zero_mid','project-a',NULL,'Zero cost and middle part','/workspace/project-a',1000,2000,2000);
		`)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
		require.NoError(t, err)
		// Migrated v2 rows omit time.streamed (so $0 recorded cost is not emitted)
		// while preserving the intact middle prompt line and assistant answer text.
		_, err = writer.ExecContext(t.Context(), `
			INSERT INTO session_message VALUES
				('msg_01_user','ses_zero_mid','user',1,1000,1000,'{"text":"First line\nMiddle line\nThird line"}'),
				('msg_02_asst','ses_zero_mid','assistant',2,2000,2000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Intact zero-cost answer"}],"tokens":{"input":100,"output":250,"cache":{"read":0,"write":0}},"cost":0}')
		`)
		require.NoError(t, err)

		sess, msgs, err := parseOpenCodeDBSession(path, "ses_zero_mid", "host-a")
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.Len(t, msgs, 2)
		assert.Equal(t, "First line\nMiddle line\nThird line", msgs[0].Content)
		assert.Equal(t, "Intact zero-cost answer", msgs[1].Content)
		assert.Equal(t, 250, msgs[1].OutputTokens)
	})

	t.Run("older_v1_reasoning_tokens_not_double_counted_by_v2_projection", func(t *testing.T) {
		t.Parallel()
		path, seed, writer := opencodefixture.NewDB(t)
		seed.AddProject("project-a", "/workspace/project-a")
		seed.AddSession("ses_reason", "project-a", "", "Older reasoning", 1000, 2000)

		seed.AddMessage("msg_01_user", "ses_reason", 1000, 1000, `{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1000}}`)
		seed.AddPart("prt_01a", "msg_01_user", "ses_reason", 1000, 1000, `{"type":"text","text":"Think through this"}`)
		// Older OpenCode v1 stored output=300 ALREADY including reasoning=120 (total=100+300=400).
		seed.AddMessage("msg_02_asst", "ses_reason", 2000, 2000, `{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"total":400,"input":100,"output":300,"reasoning":120,"cache":{"read":0,"write":0}},"time":{"created":2000}}`)
		seed.AddPart("prt_02a", "msg_02_asst", "ses_reason", 2000, 2000, `{"type":"text","text":"Reasoned answer"}`)

		_, err := writer.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_reason','project-a',NULL,'Older reasoning','/workspace/project-a',1000,2000,2000);
		`)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
		require.NoError(t, err)
		// Migration copies output=300, reasoning=120 without tokens.total, so v2 decoding sees 420.
		_, err = writer.ExecContext(t.Context(), `
			INSERT INTO session_message VALUES
				('msg_01_user','ses_reason','user',1,1000,1000,'{"text":"Think through this"}'),
				('msg_02_asst','ses_reason','assistant',2,2000,2000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Reasoned answer"}],"tokens":{"input":100,"output":300,"reasoning":120,"cache":{"read":0,"write":0}},"cost":0.01}')
		`)
		require.NoError(t, err)

		sess, msgs, err := parseOpenCodeDBSession(path, "ses_reason", "host-a")
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.Len(t, msgs, 2)
		assert.Equal(t, 300, msgs[1].OutputTokens)
		assert.Equal(t, 300, sess.TotalOutputTokens)
	})

	t.Run("malformed_optional_v1_fields_are_not_treated_as_reverted", func(t *testing.T) {
		t.Parallel()
		path, seed, writer := opencodefixture.NewDB(t)
		seed.AddProject("project-a", "/workspace/project-a")
		seed.AddSession("ses_opt", "project-a", "", "Malformed optional field", 1000, 3000)

		seed.AddMessage("msg_01_user", "ses_opt", 1000, 1000, `{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1000}}`)
		seed.AddPart("prt_01a", "msg_01_user", "ses_opt", 1000, 1000, `{"type":"text","text":"Prompt"}`)
		// Malformed optional tokens.total causes OpenCode's v1 schema check to skip migration.
		seed.AddMessage("msg_02_asst", "ses_opt", 2000, 2000, `{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"total":"bad","input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":2000}}`)
		seed.AddPart("prt_02a", "msg_02_asst", "ses_opt", 2000, 2000, `{"type":"text","text":"Schema-skipped answer"}`)

		_, err := writer.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_opt','project-a',NULL,'Malformed optional field','/workspace/project-a',1000,3000,3000);
		`)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), `
			INSERT INTO session_message VALUES
				('msg_01_user','ses_opt','user',1,1000,1000,'{"text":"Prompt"}'),
				('msg_03_v2','ses_opt','user',2,3000,3000,'{"text":"Follow up"}')
		`)
		require.NoError(t, err)

		sess, msgs, err := parseOpenCodeDBSession(path, "ses_opt", "host-a")
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.Len(t, msgs, 3)
		assert.Equal(t, "Schema-skipped answer", msgs[1].Content)
		assert.Equal(t, 300, msgs[1].OutputTokens)
		assert.Equal(t, 300, sess.TotalOutputTokens)
	})

	t.Run("removed_review_task_part_before_later_v2_message_is_not_treated_as_revert", func(t *testing.T) {
		t.Parallel()
		path, seed, writer := opencodefixture.NewDB(t)
		seed.AddProject("project-a", "/workspace/project-a")
		seed.AddSession("ses_rev_mid", "project-a", "", "Mid review task stripped", 1000, 6000)

		seed.AddMessage("msg_01_user", "ses_rev_mid", 1000, 1000, `{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1000}}`)
		seed.AddPart("prt_01a", "msg_01_user", "ses_rev_mid", 1000, 1000, `{"type":"text","text":"Initial prompt"}`)
		seed.AddMessage("msg_02_asst", "ses_rev_mid", 2000, 2000, `{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":2000}}`)
		seed.AddPart("prt_02a", "msg_02_asst", "ses_rev_mid", 2000, 2000, `{"type":"text","text":"Initial reply"}`)

		// /review subtask turn whose legacy assistant task part was removed, while a
		// later original v1 turn still survives in v2 session_message.
		seed.AddMessage("msg_03_subtask", "ses_rev_mid", 3000, 3000, `{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":3000}}`)
		seed.AddPart("prt_03a", "msg_03_subtask", "ses_rev_mid", 3000, 3000, `{"type":"subtask","prompt":"Review diff","command":"review","agent":"review"}`)
		seed.AddMessage("msg_04_review", "ses_rev_mid", 4000, 4000, `{"role":"assistant","parentID":"msg_03_subtask","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.002,"tokens":{"input":50,"output":20,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":4000}}`)

		seed.AddMessage("msg_05_user", "ses_rev_mid", 5000, 5000, `{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":5000}}`)
		seed.AddPart("prt_05a", "msg_05_user", "ses_rev_mid", 5000, 5000, `{"type":"text","text":"Later prompt"}`)
		seed.AddMessage("msg_06_asst", "ses_rev_mid", 6000, 6000, `{"role":"assistant","parentID":"msg_05_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":80,"output":100,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":6000}}`)
		seed.AddPart("prt_06a", "msg_06_asst", "ses_rev_mid", 6000, 6000, `{"type":"text","text":"Later reply"}`)

		_, err := writer.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_rev_mid','project-a',NULL,'Mid review task stripped','/workspace/project-a',1000,6000,6000);
		`)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), `
			INSERT INTO session_message VALUES
				('msg_01_user','ses_rev_mid','user',1,1000,1000,'{"text":"Initial prompt"}'),
				('msg_02_asst','ses_rev_mid','assistant',2,2000,2000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Initial reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}'),
				('msg_05_user','ses_rev_mid','user',3,5000,5000,'{"text":"Later prompt"}'),
				('msg_06_asst','ses_rev_mid','assistant',4,6000,6000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Later reply"}],"tokens":{"input":80,"output":100,"cache":{"read":0,"write":0}},"cost":0.01}')
		`)
		require.NoError(t, err)

		sess, msgs, err := parseOpenCodeDBSession(path, "ses_rev_mid", "host-a")
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.Len(t, msgs, 6)
		assert.Equal(t, 20, msgs[3].OutputTokens)
		assert.Equal(t, 420, sess.TotalOutputTokens)
	})

	t.Run("removed_legacy_markdown_attachment_and_prefix_line_recover_from_v2", func(t *testing.T) {
		t.Parallel()
		path, seed, writer := opencodefixture.NewDB(t)
		seed.AddProject("project-a", "/workspace/project-a")
		seed.AddSession("ses_att_prefix", "project-a", "", "Attachment and prefix line", 1000, 2000)

		// User 1 lost its Markdown attachment part in legacy table.
		seed.AddMessage("msg_01_user", "ses_att_prefix", 1000, 1000, `{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1000}}`)
		seed.AddPart("prt_01a", "msg_01_user", "ses_att_prefix", 1000, 1000, `{"type":"text","text":"Read spec"}`)

		// User 2 lost middle prompt line "First" while another line contains "First line".
		seed.AddMessage("msg_02_user", "ses_att_prefix", 2000, 2000, `{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":2000}}`)
		seed.AddPart("prt_02a", "msg_02_user", "ses_att_prefix", 2000, 2000, `{"type":"text","text":"First line"}`)
		seed.AddPart("prt_02c", "msg_02_user", "ses_att_prefix", 2002, 2002, `{"type":"text","text":"Third line"}`)

		_, err := writer.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_att_prefix','project-a',NULL,'Attachment and prefix line','/workspace/project-a',1000,2000,2000);
		`)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
		require.NoError(t, err)
		// Base64 of "# Spec\nImportant details" is "IyBTcGVjCkltcG9ydGFudCBkZXRhaWxz"
		_, err = writer.ExecContext(t.Context(), `
			INSERT INTO session_message VALUES
				('msg_01_user','ses_att_prefix','user',1,1000,1000,'{"text":"Read spec","files":[{"name":"spec.md","mime":"text/markdown","data":"IyBTcGVjCkltcG9ydGFudCBkZXRhaWxz"}]}'),
				('msg_02_user','ses_att_prefix','user',2,2000,2000,'{"text":"First line\nFirst\nThird line"}')
		`)
		require.NoError(t, err)

		sess, msgs, err := parseOpenCodeDBSession(path, "ses_att_prefix", "host-a")
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.Len(t, msgs, 3)
		assert.Equal(t, "Read spec", msgs[0].Content)
		assert.Contains(t, msgs[1].Content, "# Spec\nImportant details")
		assert.Equal(t, "First line\nFirst\nThird line", msgs[2].Content)
	})

	t.Run("older_v1_reasoning_text_recovery_does_not_double_count_reasoning", func(t *testing.T) {
		t.Parallel()
		path, seed, writer := opencodefixture.NewDB(t)
		seed.AddProject("project-a", "/workspace/project-a")
		seed.AddSession("ses_reason_rec", "project-a", "", "Reasoning text recovery", 1000, 2000)

		seed.AddMessage("msg_01_user", "ses_reason_rec", 1000, 1000, `{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1000}}`)
		seed.AddPart("prt_01a", "msg_01_user", "ses_reason_rec", 1000, 1000, `{"type":"text","text":"Think through this"}`)
		// Legacy assistant lost its text part while retaining older v1 tokens
		// where output=300 already included reasoning=120 (total=400).
		seed.AddMessage("msg_02_asst", "ses_reason_rec", 2000, 2000, `{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"total":400,"input":100,"output":300,"reasoning":120,"cache":{"read":0,"write":0}},"time":{"created":2000}}`)

		_, err := writer.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_reason_rec','project-a',NULL,'Reasoning text recovery','/workspace/project-a',1000,2000,2000);
		`)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), `
			INSERT INTO session_message VALUES
				('msg_01_user','ses_reason_rec','user',1,1000,1000,'{"text":"Think through this"}'),
				('msg_02_asst','ses_reason_rec','assistant',2,2000,2000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Recovered reasoned answer"}],"tokens":{"input":100,"output":300,"reasoning":120,"cache":{"read":0,"write":0}},"cost":0.01}')
		`)
		require.NoError(t, err)

		sess, msgs, err := parseOpenCodeDBSession(path, "ses_reason_rec", "host-a")
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.Len(t, msgs, 2)
		assert.Equal(t, "Recovered reasoned answer", msgs[1].Content)
		assert.Equal(t, 300, msgs[1].OutputTokens)
		assert.Equal(t, 300, sess.TotalOutputTokens)
	})

	t.Run("removed_legacy_step_finish_recovers_v2_recorded_cost", func(t *testing.T) {
		t.Parallel()
		path, seed, writer := opencodefixture.NewDB(t)
		seed.AddProject("project-a", "/workspace/project-a")
		seed.AddSession("ses_cost_rec", "project-a", "", "Removed step-finish", 1000, 2000)

		seed.AddMessage("msg_01_user", "ses_cost_rec", 1000, 1000, `{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1000}}`)
		seed.AddPart("prt_01a", "msg_01_user", "ses_cost_rec", 1000, 1000, `{"type":"text","text":"Prompt"}`)
		// Legacy assistant retains its text part and tokens, but its step-finish part was removed.
		seed.AddMessage("msg_02_asst", "ses_cost_rec", 2000, 2000, `{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.0135,"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":2000}}`)
		seed.AddPart("prt_02a", "msg_02_asst", "ses_cost_rec", 2000, 2000, `{"type":"text","text":"Intact answer"}`)

		_, err := writer.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_cost_rec','project-a',NULL,'Removed step-finish','/workspace/project-a',1000,2000,2000);
		`)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), strings.ReplaceAll(openCodeV2TestSchema, "REFERENCES session(id)", "REFERENCES session_v2(id)"))
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), `
			INSERT INTO session_message VALUES
				('msg_01_user','ses_cost_rec','user',1,1000,1000,'{"text":"Prompt"}'),
				('msg_02_asst','ses_cost_rec','assistant',2,2000,2000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Intact answer"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}')
		`)
		require.NoError(t, err)

		sess, msgs, err := parseOpenCodeDBSession(path, "ses_cost_rec", "host-a")
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.Len(t, msgs, 2)
		cost, ok := msgs[1].RecordedCost()
		require.True(t, ok, "recorded cost must recover from intact v2 projection")
		assert.Equal(t, int64(13500), cost.Microdollars)
	})
}
