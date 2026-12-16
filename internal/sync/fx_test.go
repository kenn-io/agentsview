package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestFxSyncCompanionChangesAndCompaction(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "sync-session")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "events.jsonl")
	metadataPath := filepath.Join(dir, "session.json")
	require.NoError(t, os.WriteFile(metadataPath, []byte(`{"schema_version":4,"title":"Before","created_at_ms":1735689601000,"updated_at_ms":1735689602000}`), 0o600))
	require.NoError(t, os.WriteFile(path, []byte(`{"schema_version":3,"seq":1,"timestamp_ms":1735689601000,"event":{"user":{"text":"Question"}}}
{"schema_version":3,"seq":2,"timestamp_ms":1735689602000,"event":{"assistant":{"text":"Answer"}}}
{"schema_version":3,"seq":3,"timestamp_ms":1735689602000,"event":{"tool_call":{"call_id":"read-1","tool_name":"read_file","arguments_json":"{}"}}}
{"schema_version":3,"seq":4,"timestamp_ms":1735689602000,"event":{"tool_result":{"call_id":"read-1","status":"success","preview":"File contents","artifact_ref":"result.txt","stored_bytes":21}}}
{"schema_version":3,"seq":5,"timestamp_ms":1735689603000,"event":{"turn_completed":{}}}
`), 0o600))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentFx: {root}},
		Machine:   "local", DisableSignalRecomputation: true,
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAllForceParse(t.Context(), nil)
	assert.GreaterOrEqual(t, stats.Synced, 1)
	session, err := database.GetSessionFull(t.Context(), "fx:sync-session")
	require.NoError(t, err)
	require.NotNil(t, session)
	messages, err := database.GetAllMessages(t.Context(), "fx:sync-session")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, 2, session.MessageCount)
	require.Len(t, messages[1].ToolCalls, 1)
	assert.Equal(t, "read-1", messages[1].ToolCalls[0].ToolUseID)
	assert.Equal(t, "File contents", messages[1].ToolCalls[0].ResultContent)

	artifact := filepath.Join(dir, "tool-results", "result.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(artifact), 0o755))
	require.NoError(t, os.WriteFile(artifact, []byte("File contents in full"), 0o600))
	engine.SyncAll(t.Context(), nil)
	messages, err = database.GetAllMessages(t.Context(), "fx:sync-session")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Len(t, messages[1].ToolCalls, 1)
	assert.Equal(t, "File contents in full", messages[1].ToolCalls[0].ResultContent)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "usage-v2.json"), []byte(`{"snapshot":{"models":[{"model":"gpt-6.1-sol","input_tokens":20,"cache_read_tokens":5,"cache_write_tokens":null,"output_tokens":7,"reasoning_tokens":null,"request_count":null}]}}`), 0o600))
	engine.SyncAll(t.Context(), nil)
	usage, err := database.GetUsageEvents(t.Context(), "fx:sync-session")
	require.NoError(t, err)
	require.Len(t, usage, 1)

	logFile, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = logFile.WriteString(`{"schema_version":3,"seq":6,"timestamp_ms":1735689604000,"event":{"context_checkpoint":{"summary":"Compacted work"}}}` + "\n")
	require.NoError(t, logFile.Close())
	require.NoError(t, err)
	engine.SyncAll(t.Context(), nil)
	messages, err = database.GetAllMessages(t.Context(), "fx:sync-session")
	require.NoError(t, err)
	require.Len(t, messages, 3)
	assert.Equal(t, "Question", messages[0].Content)
	assert.Equal(t, "Answer", messages[1].Content)
	require.Len(t, messages[1].ToolCalls, 1)
	assert.Equal(t, "File contents in full", messages[1].ToolCalls[0].ResultContent)
	assert.Equal(t, "Compacted work", messages[2].Content)
	assert.True(t, messages[2].IsCompactBoundary)
}

func TestFxSyncV1Conversion(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "converted")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "session.json"), []byte(`{"schema_version":4}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(`{"schema_version":3,"event":{"user":{"text":"Before"}}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "usage-v2.json"), []byte(`{"snapshot":{"billing":"complete","models":[{"model":"example-model","input_tokens":10,"output_tokens":7,"total_cost":0.25}]}}`), 0o600))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentFx: {root}}, Machine: "local", DisableSignalRecomputation: true})
	t.Cleanup(engine.Close)
	engine.SyncAllForceParse(t.Context(), nil)
	v2 := filepath.Join(root, "v2", "converted")
	require.NoError(t, os.MkdirAll(v2, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(v2, "log.jsonl"), []byte(`{"v":1,"seq":1,"ts":1735689601000,"kind":"session_created","id":"converted","workspace":"/example/project"}
{"v":1,"seq":2,"ts":1735689602000,"kind":"item","type":"user","data":{"text":"After conversion"}}
`), 0o600))
	require.NoError(t, os.RemoveAll(dir))
	engine.SyncAll(t.Context(), nil)
	session, err := database.GetSessionFull(t.Context(), "fx:converted")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 1, session.MessageCount)
	messages, err := database.GetAllMessages(t.Context(), "fx:converted")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "After conversion", messages[0].Content)
	usage, err := database.GetUsageEvents(t.Context(), "fx:converted")
	require.NoError(t, err)
	require.Len(t, usage, 1)
	assert.Equal(t, 7, usage[0].OutputTokens)
	path := filepath.Join(v2, "log.jsonl")
	for i, output := range []int{3, 5} {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		require.NoError(t, err)
		_, err = fmt.Fprintf(f, `{"v":1,"seq":%d,"ts":%d,"kind":"set","key":"usage","value":{"model":"new-model","output_tokens":%d}}`+"\n", i+3, 1735689603000+i*1000, output)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		engine.SyncAllForceParse(t.Context(), nil)
		events, err := database.GetUsageEvents(t.Context(), "fx:converted")
		require.NoError(t, err)
		require.Len(t, events, 2)
		byModel := make(map[string]int)
		for _, event := range events {
			byModel[event.Model] = event.OutputTokens
		}
		assert.Equal(t, 7, byModel["example-model"])
		assert.Equal(t, output, byModel["new-model"])
		session, err := database.GetSessionFull(t.Context(), "fx:converted")
		require.NoError(t, err)
		assert.Equal(t, 7+output, session.TotalOutputTokens)
	}
}

func TestFxSyncFirstImportRetainsLegacyUsage(t *testing.T) {
	root := t.TempDir()
	legacy := filepath.Join(root, "converted")
	v2 := filepath.Join(root, "v2", "converted")
	require.NoError(t, os.MkdirAll(legacy, 0o755))
	require.NoError(t, os.MkdirAll(v2, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "events.jsonl"), []byte(`{"schema_version":3,"event":{"user":{"text":"Before"}}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "usage-v2.json"), []byte(`{"snapshot":{"billing":"complete","models":[{"model":"example-model","input_tokens":10,"output_tokens":7,"total_cost":0.25}]}}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(v2, "log.jsonl"), []byte(`{"v":1,"seq":1,"ts":1735689601000,"kind":"session_created","id":"converted","workspace":"/example/project"}
{"v":1,"seq":2,"ts":1735689602000,"kind":"item","type":"user","data":{"text":"After conversion"}}
`), 0o600))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentFx: {root}}, Machine: "local", DisableSignalRecomputation: true})
	t.Cleanup(engine.Close)
	for range 2 {
		engine.SyncAllForceParse(t.Context(), nil)
		usage, err := database.GetUsageEvents(t.Context(), "fx:converted")
		require.NoError(t, err)
		require.Len(t, usage, 1)
		assert.Equal(t, 7, usage[0].OutputTokens)
		session, err := database.GetSessionFull(t.Context(), "fx:converted")
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, 7, session.TotalOutputTokens)
	}
}

func TestFxSyncMissingV2BlobRetainsHistoryAndImportsNewMessages(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "v2", "session-a")
	blob := filepath.Join(dir, "blobs", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	require.NoError(t, os.MkdirAll(filepath.Dir(blob), 0o755))
	require.NoError(t, os.WriteFile(blob, []byte(`{"text":"Saved answer"}`), 0o600))
	path := filepath.Join(dir, "log.jsonl")
	log := `{"v":1,"seq":1,"ts":1735689601000,"kind":"session_created","id":"session-a"}
{"v":1,"seq":2,"ts":1735689602000,"kind":"item","type":"user","data":{"text":"Question"}}
{"v":1,"seq":3,"ts":1735689603000,"kind":"item","type":"assistant","data":{"$blob":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}
`
	require.NoError(t, os.WriteFile(path, []byte(log), 0o600))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentFx: {root}}, Machine: "local", DisableSignalRecomputation: true})
	t.Cleanup(engine.Close)
	engine.SyncAllForceParse(t.Context(), nil)
	messages, err := database.GetAllMessages(t.Context(), "fx:session-a")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "Saved answer", messages[1].Content)
	require.NoError(t, os.Remove(blob))
	log += `{"v":1,"seq":4,"ts":1735689604000,"kind":"item","type":"tool_call","data":{"call_id":"new-call","tool_name":"read_file","arguments_json":"{}"}}
{"v":1,"seq":5,"ts":1735689605000,"kind":"item","type":"tool_result","data":{"call_id":"new-call","preview":"New output"}}
{"v":1,"seq":6,"ts":1735689606000,"kind":"item","type":"user","data":{"text":"Next question"}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(log), 0o600))
	engine.SyncAllForceParse(t.Context(), nil)
	messages, err = database.GetAllMessages(t.Context(), "fx:session-a")
	require.NoError(t, err)
	require.Len(t, messages, 3)
	assert.Equal(t, "Saved answer", messages[1].Content)
	require.Len(t, messages[1].ToolCalls, 1)
	assert.Equal(t, "New output", messages[1].ToolCalls[0].ResultContent)
	assert.Equal(t, "Next question", messages[2].Content)
	log += `{"v":1,"seq":7,"ts":1735689607000,"kind":"item","type":"superseded","data":{}}
{"v":1,"seq":8,"ts":1735689608000,"kind":"turn_started","turn":2}
{"v":1,"seq":9,"ts":1735689609000,"kind":"item","type":"user","data":{"text":"Replacement"}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(log), 0o600))
	engine.SyncAllForceParse(t.Context(), nil)
	messages, err = database.GetAllMessages(t.Context(), "fx:session-a")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "Replacement", messages[0].Content)
}

func TestFxSyncV2RefreshesLegacyUsage(t *testing.T) {
	root := t.TempDir()
	legacy := filepath.Join(root, "converted", "usage-v2.json")
	v2 := filepath.Join(root, "v2", "converted", "log.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(legacy), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(v2), 0o755))
	require.NoError(t, os.WriteFile(v2, []byte(`{"v":1,"seq":1,"ts":1735689601000,"kind":"session_created","id":"converted"}`+"\n"), 0o600))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentFx: {root}}, Machine: "local", DisableSignalRecomputation: true})
	t.Cleanup(engine.Close)
	engine.SyncAllForceParse(t.Context(), nil)
	for _, output := range []int{7, 13} {
		body := fmt.Sprintf(`{"snapshot":{"models":[{"model":"example-model","output_tokens":%d}]}}`, output)
		require.NoError(t, os.WriteFile(legacy, []byte(body), 0o600))
		engine.SyncPaths([]string{legacy})
		usage, err := database.GetUsageEvents(t.Context(), "fx:converted")
		require.NoError(t, err)
		require.Len(t, usage, 1)
		assert.Equal(t, output, usage[0].OutputTokens)
	}
}

func TestFxSyncMissingFirstPromptKeepsSessionPreview(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "v2", "session-a")
	blob := filepath.Join(dir, "blobs", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	require.NoError(t, os.MkdirAll(filepath.Dir(blob), 0o755))
	require.NoError(t, os.WriteFile(blob, []byte(`{"text":"First prompt"}`), 0o600))
	path := filepath.Join(dir, "log.jsonl")
	log := `{"v":1,"seq":1,"ts":1735689601000,"kind":"session_created","id":"session-a"}
{"v":1,"seq":2,"ts":1735689602000,"kind":"item","type":"user","data":{"$blob":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}
{"v":1,"seq":3,"ts":1735689603000,"kind":"item","type":"assistant","data":{"text":"Answer"}}
{"v":1,"seq":4,"ts":1735689604000,"kind":"item","type":"user","data":{"text":"Next prompt"}}
`
	require.NoError(t, os.WriteFile(path, []byte(log), 0o600))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentFx: {root}}, Machine: "local", DisableSignalRecomputation: true})
	t.Cleanup(engine.Close)
	engine.SyncAllForceParse(t.Context(), nil)
	require.NoError(t, os.Remove(blob))
	engine.SyncAllForceParse(t.Context(), nil)
	session, err := database.GetSessionFull(t.Context(), "fx:session-a")
	require.NoError(t, err)
	require.NotNil(t, session.FirstMessage)
	assert.Equal(t, "First prompt", *session.FirstMessage)
	require.NotNil(t, session.SessionName)
	assert.Equal(t, "First prompt", *session.SessionName)
}

func TestFxSyncConversionRetainsMissingBlob(t *testing.T) {
	root := t.TempDir()
	legacy := filepath.Join(root, "session-a")
	v2 := filepath.Join(root, "v2", "session-a")
	require.NoError(t, os.MkdirAll(legacy, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "session.json"), []byte(`{"schema_version":4}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "events.jsonl"), []byte(`{"schema_version":3,"timestamp_ms":1735689603000,"event":{"assistant":{"text":"Saved answer"}}}`+"\n"), 0o600))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentFx: {root}}, Machine: "local", DisableSignalRecomputation: true})
	t.Cleanup(engine.Close)
	engine.SyncAllForceParse(t.Context(), nil)
	require.NoError(t, os.MkdirAll(v2, 0o755))
	log := `{"v":1,"seq":1,"ts":1735689601000,"kind":"session_created","id":"session-a"}
{"v":1,"seq":2,"ts":1735689603000,"kind":"item","type":"assistant","data":{"$blob":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}
{"v":1,"seq":3,"ts":1735689604000,"kind":"item","type":"user","data":{"text":"New question"}}
`
	require.NoError(t, os.WriteFile(filepath.Join(v2, "log.jsonl"), []byte(log), 0o600))
	engine.SyncAllForceParse(t.Context(), nil)
	messages, err := database.GetAllMessages(t.Context(), "fx:session-a")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "Saved answer", messages[0].Content)
	assert.Equal(t, "New question", messages[1].Content)
}
