package sync_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncenv"
)

func TestOpenCodeDispatchTiming(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	oc.AddProject(t, "project-a", "/workspace/project-a")

	const base = int64(1700000000000)
	oc.AddSession(t, "dispatch-timing", "project-a", base, base+32000)
	oc.AddMessage(t, "msg_user_wait", "dispatch-timing", "user", base)
	oc.AddTextPart(t, "part_user_wait", "dispatch-timing", "msg_user_wait", "run the tool", base)
	oc.AddMessage(t, "msg_assistant_wait", "dispatch-timing", "assistant", base+1000)
	oc.MustExec(t, "insert waiting tool",
		`INSERT INTO part (id, session_id, message_id, data, time_created, time_updated)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		"part_wait", "dispatch-timing", "msg_assistant_wait",
		fmt.Sprintf(`{"type":"tool","tool":"read","callID":"call_wait","state":{"status":"completed","input":{"path":"wait.txt"},"time":{"start":%d,"end":%d}}}`, base+5000, base+27000),
		base+1000, base+1000)

	oc.AddMessage(t, "msg_user_missing", "dispatch-timing", "user", base+28000)
	oc.AddTextPart(t, "part_user_missing", "dispatch-timing", "msg_user_missing", "run another tool", base+28000)
	oc.AddMessage(t, "msg_assistant_missing", "dispatch-timing", "assistant", base+29000)
	oc.MustExec(t, "insert missing-start tool",
		`INSERT INTO part (id, session_id, message_id, data, time_created, time_updated)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		"part_missing", "dispatch-timing", "msg_assistant_missing",
		fmt.Sprintf(`{"type":"tool","tool":"read","callID":"call_missing","state":{"status":"completed","input":{"path":"missing.txt"},"time":{"end":%d}}}`, base+30000),
		base+29000, base+29000)

	oc.AddMessage(t, "msg_user_interrupted", "dispatch-timing", "user", base+30001)
	oc.AddTextPart(t, "part_user_interrupted", "dispatch-timing", "msg_user_interrupted", "run the cancelled tool", base+30001)
	oc.AddMessage(t, "msg_assistant_interrupted", "dispatch-timing", "assistant", base+30500)
	oc.MustExec(t, "insert interrupted tool",
		`INSERT INTO part (id, session_id, message_id, data, time_created, time_updated)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		"part_interrupted", "dispatch-timing", "msg_assistant_interrupted",
		fmt.Sprintf(`{"type":"tool","tool":"read","callID":"call_interrupted","state":{"status":"error","input":{"path":"cancelled.txt"},"error":"interrupted","metadata":{"interrupted":true},"time":{"start":%d,"end":%d}}}`, base+31000, base+31000),
		base+30500, base+30500)

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	assert.Equal(t, 1, stats.Synced)

	messages, err := env.DB.GetAllMessages(t.Context(), "opencode:dispatch-timing")
	require.NoError(t, err)
	require.Len(t, messages, 6)
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			switch call.ToolUseID {
			case "call_wait":
				t.Logf("call_wait parser event_count=%d; expected duration_ms=22000", len(call.ResultEvents))
				require.Len(t, call.ResultEvents, 2)
				assert.Equal(t, "tool_execution", call.ResultEvents[0].Source)
				assert.Equal(t, "started", call.ResultEvents[0].Status)
				assert.Equal(t, "tool_execution", call.ResultEvents[1].Source)
			case "call_missing":
				assert.Empty(t, call.ResultEvents)
			case "call_interrupted":
				require.Len(t, call.ResultEvents, 1)
				assert.Equal(t, "errored", call.ResultEvents[0].Status)
				assert.Equal(t, "interrupted", call.ResultEvents[0].Content)
				assert.Empty(t, call.ResultEvents[0].Timestamp)
			}
		}
	}

	timing, err := env.DB.GetSessionTiming(t.Context(), "opencode:dispatch-timing")
	require.NoError(t, err)
	require.NotNil(t, timing)
	require.Len(t, timing.Turns, 3)
	var foundWait, foundMissing, foundInterrupted bool
	var waitDuration, missingDuration, interruptedDuration *int64
	for _, turn := range timing.Turns {
		require.Len(t, turn.Calls, 1)
		call := turn.Calls[0]
		switch call.ToolUseID {
		case "call_wait":
			foundWait = true
			require.NotNil(t, call.DurationMs)
			waitDuration = call.DurationMs
			assert.Equal(t, int64(22000), *call.DurationMs)
		case "call_missing":
			foundMissing = true
			missingDuration = call.DurationMs
			assert.Nil(t, call.DurationMs)
		case "call_interrupted":
			foundInterrupted = true
			interruptedDuration = call.DurationMs
			assert.Nil(t, call.DurationMs)
		}
	}
	t.Logf("call_wait duration_ms=%d; call_missing duration_ms=%v; call_interrupted duration_ms=%v", *waitDuration, missingDuration, interruptedDuration)
	assert.True(t, foundWait)
	assert.True(t, foundMissing)
	assert.True(t, foundInterrupted)

	// Simulate an archive written before timing pairs while the native source stays unchanged.
	sourceBefore, err := os.ReadFile(oc.Path)
	require.NoError(t, err)
	require.NoError(t, env.DB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM tool_result_events WHERE session_id = ?`, "opencode:dispatch-timing")
		return err
	}))
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), "opencode:dispatch-timing", db.CurrentDataVersion()-1))
	stats = env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	assert.Equal(t, 1, stats.Synced)
	sourceAfter, err := os.ReadFile(oc.Path)
	require.NoError(t, err)
	assert.Equal(t, sourceBefore, sourceAfter)
	assert.Equal(t, db.CurrentDataVersion(), env.DB.GetSessionDataVersion(t.Context(), "opencode:dispatch-timing"))
	messages, err = env.DB.GetAllMessages(t.Context(), "opencode:dispatch-timing")
	require.NoError(t, err)
	var eventCount int
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			eventCount += len(call.ResultEvents)
		}
	}
	assert.Equal(t, 3, eventCount)
	revision, err := env.DB.TranscriptRevision(t.Context(), "opencode:dispatch-timing")
	require.NoError(t, err)
	stats = env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	assert.Zero(t, stats.Synced)
	again, err := env.DB.TranscriptRevision(t.Context(), "opencode:dispatch-timing")
	require.NoError(t, err)
	assert.Equal(t, revision, again)

	orphanPath := filepath.Join(t.TempDir(), "removed-opencode.db")
	require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
		ID: "opencode:orphan", Project: "project-a", Machine: "local", Agent: "opencode",
		FilePath: &orphanPath, MessageCount: 1,
	}))
	require.NoError(t, env.DB.InsertMessages(t.Context(), []db.Message{{
		SessionID: "opencode:orphan", Ordinal: 0, Role: "user", Content: "archived prompt",
	}}))
	rebuild := env.Engine.ResyncAll(t.Context(), nil)
	require.False(t, rebuild.Aborted)
	orphan, err := env.DB.GetSession(t.Context(), "opencode:orphan")
	require.NoError(t, err)
	require.NotNil(t, orphan)
	orphanMessages, err := env.DB.GetAllMessages(t.Context(), "opencode:orphan")
	require.NoError(t, err)
	require.Len(t, orphanMessages, 1)
	assert.Equal(t, "archived prompt", orphanMessages[0].Content)
}
