package sync

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestWorkBuddyLateToolResultReplacesStoredCall(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := filepath.Join(root, "demo")
	require.NoError(t, os.MkdirAll(project, 0o755))
	task := "11111111-2222-4333-8444-555555555555"
	path := filepath.Join(project, task+".jsonl")
	initial := "{\"sessionId\":\"" + task + "\",\"id\":\"1\",\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"read\"}],\"timestamp\":1796083200000}\n" +
		"{\"sessionId\":\"" + task + "\",\"id\":\"2\",\"type\":\"function_call\",\"callId\":\"call-1\",\"name\":\"Read\",\"arguments\":\"{}\",\"timestamp\":1796083200001}\n"
	result := "{\"sessionId\":\"" + task + "\",\"id\":\"3\",\"type\":\"function_call_result\",\"callId\":\"call-1\",\"name\":\"Read\",\"status\":\"completed\",\"output\":{\"type\":\"text\",\"text\":\"late result\"},\"timestamp\":1796083200002}\n"
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
	base := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, base, base))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs:                  map[parser.AgentType][]string{parser.AgentWorkBuddy: {root}},
		Machine:                    "local",
		DisableSignalRecomputation: true,
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	sid := "workbuddy:" + task
	before, err := database.GetAllMessages(t.Context(), sid)
	require.NoError(t, err)
	require.Len(t, before, 2)
	require.Len(t, before[1].ToolCalls, 1)
	require.Empty(t, before[1].ToolCalls[0].ResultContent)

	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = file.WriteString(result)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	require.NoError(t, os.Chtimes(path, base.Add(time.Minute), base.Add(time.Minute)))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	after, err := database.GetAllMessages(t.Context(), sid)
	require.NoError(t, err)
	require.Len(t, after, 2)
	require.Len(t, after[1].ToolCalls, 1)
	require.Equal(t, "late result", after[1].ToolCalls[0].ResultContent)
	require.Equal(t, len("late result"), after[1].ToolCalls[0].ResultContentLength)
}

func TestWorkBuddyVersionUpgrade(t *testing.T) {
	t.Parallel()
	for _, prev := range []int{238, 249} {
		t.Run(strconv.Itoa(prev), func(t *testing.T) {
			t.Parallel()
			testWorkBuddyVersionUpgrade(t, prev)
		})
	}
}

func testWorkBuddyVersionUpgrade(t *testing.T, prev int) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	project := filepath.Join(root, "demo")
	require.NoError(t, os.MkdirAll(project, 0o755))
	id := "11111111-2222-4333-8444-555555555555"
	content := "{\"sessionId\":\"" + id + "\",\"id\":\"1\",\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"read\"}],\"timestamp\":1796083200000}\n" +
		"{\"sessionId\":\"" + id + "\",\"id\":\"2\",\"type\":\"function_call\",\"callId\":\"call-1\",\"name\":\"Read\",\"arguments\":\"{}\",\"timestamp\":1796083200001}\n" +
		"{\"sessionId\":\"" + id + "\",\"id\":\"3\",\"type\":\"function_call_result\",\"callId\":\"call-1\",\"name\":\"Read\",\"status\":\"completed\",\"output\":{\"type\":\"text\",\"text\":\"late result\"},\"timestamp\":1796083200002}\n"
	content += `{"sessionId":"` + id + `","id":"4","type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}],"timestamp":1796083200003,"providerData":{"rawUsage":{"prompt_tokens":100,"cache_read_input_tokens":40,"cache_creation_input_tokens":50}}}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(project, id+".jsonl"), []byte(content), 0o600))
	require.Equal(t, []parser.AgentType{parser.AgentWorkBuddy}, db.ScopedDataVersionProviders(prev, prev+1))
	archive := filepath.Join(t.TempDir(), "archive.db")
	database, err := archivedb.Wrap(db.OpenIsolated(ctx, archive))
	require.NoError(t, err)
	cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentWorkBuddy: {root}}, Machine: "local", DisableSignalRecomputation: true}
	engine := NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	// Keep the file fingerprints so only the data version triggers a reparse.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		if prev == 238 {
			if _, err := tx.ExecContext(ctx, "DELETE FROM tool_result_events; UPDATE tool_calls SET result_content = '', result_content_length = 0"); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf(`
 UPDATE messages SET token_usage = '{"input_tokens":60,"cache_read_input_tokens":40,"cache_creation_input_tokens":50}', context_tokens = 150 WHERE ordinal = 3;
 UPDATE sessions SET data_version = %[1]d;
 PRAGMA user_version = %[1]d`, prev))
		return err
	}))
	stale, err := database.GetAllMessages(ctx, "workbuddy:"+id)
	require.NoError(t, err)
	require.Len(t, stale, 3)
	require.Equal(t, 150, stale[2].ContextTokens)
	require.NoError(t, database.Close())
	reopened, err := archivedb.Wrap(db.OpenIsolated(ctx, archive))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	upgraded := NewEngine(ctx, reopened, cfg)
	t.Cleanup(upgraded.Close)
	stats := upgraded.SyncAll(ctx, nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	sid := "workbuddy:" + id
	messages, err := reopened.GetAllMessages(ctx, sid)
	require.NoError(t, err)
	require.Len(t, messages, 3)
	require.JSONEq(t, `{"input_tokens":10,"cache_read_input_tokens":40,"cache_creation_input_tokens":50}`, string(messages[2].TokenUsage))
	require.Equal(t, 100, messages[2].ContextTokens)
	require.Len(t, messages[1].ToolCalls, 1)
	require.Equal(t, "late result", messages[1].ToolCalls[0].ResultContent)
	require.Equal(t, db.CurrentDataVersion(), reopened.GetSessionDataVersion(ctx, sid))
}
