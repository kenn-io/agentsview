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

func TestSyncCodeBuddySameSizeSameMtimeRewrite(t *testing.T) {
	t.Parallel()
	for _, warmCache := range []bool{false, true} {
		for _, target := range []string{"message", "workspace", "usage"} {
			t.Run(fmt.Sprintf("%s/warm=%t", target, warmCache), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				workspace := filepath.Join(root, "history", "ws_test")
				dir := filepath.Join(workspace, "conv_test")
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "messages"), 0o755))
				files := map[string]string{
					filepath.Join(dir, "index.json"):          `{"messages":[{"id":"u1"},{"id":"a1"}]}`,
					filepath.Join(workspace, "index.json"):    `{"conversations":[{"id":"conv_test","name":"before"}]}`,
					filepath.Join(dir, "messages", "u1.json"): `{"role":"user","message":{"content":[{"type":"text","text":"hello"}]}}`,
					filepath.Join(dir, "messages", "a1.json"): `{"role":"assistant","message":{"content":[{"type":"text","text":"reply"}]},"extra":{"lastStepOutputTokens":10}}`,
				}
				for path, content := range files {
					require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
				}
				database := openTestDB(t)
				engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodeBuddy: {root}}, Machine: "test"})
				t.Cleanup(engine.Close)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
				if warmCache {
					engine.SyncAll(t.Context(), nil)
				}
				path := filepath.Join(dir, "messages", "u1.json")
				replacement := `{"role":"user","message":{"content":[{"type":"text","text":"howdy"}]}}`
				switch target {
				case "workspace":
					path = filepath.Join(workspace, "index.json")
					replacement = `{"conversations":[{"id":"conv_test","name":"after!"}]}`
				case "usage":
					path = filepath.Join(dir, "messages", "a1.json")
					replacement = `{"role":"assistant","message":{"content":[{"type":"text","text":"reply"}]},"extra":{"lastStepOutputTokens":20}}`
				}
				before, err := os.Stat(path)
				require.NoError(t, err)
				require.Len(t, replacement, int(before.Size()))
				require.NoError(t, os.WriteFile(path, []byte(replacement), 0o600))
				require.NoError(t, os.Chtimes(path, before.ModTime(), before.ModTime()))
				after, err := os.Stat(path)
				require.NoError(t, err)
				require.Equal(t, before.ModTime(), after.ModTime())
				engine.SyncAll(t.Context(), nil)
				sess, err := database.GetSessionFull(t.Context(), "codebuddy:conv_test")
				require.NoError(t, err)
				require.NotNil(t, sess)
				msgs, err := database.GetMessages(t.Context(), "codebuddy:conv_test", 0, 100, true)
				require.NoError(t, err)
				require.Len(t, msgs, 2)
				switch target {
				case "message":
					assert.Equal(t, "howdy", msgs[0].Content)
				case "workspace":
					require.NotNil(t, sess.SessionName)
					assert.Equal(t, "after!", *sess.SessionName)
				case "usage":
					assert.Equal(t, 20, msgs[1].OutputTokens)
				}
			})
		}
	}
}

func TestSyncCodeBuddyEmptyReplacement(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, manifest, message string
		remove, preserve        bool
	}{
		{name: "empty manifest", manifest: `{"messages":[]}`},
		{name: "deleted message", remove: true},
		{name: "invalid message", message: `{`},
		{name: "broken manifest", manifest: `{`, preserve: true},
		{name: "missing messages", manifest: `{}`, preserve: true},
		{name: "null messages", manifest: `{"messages":null}`, preserve: true},
		{name: "object messages", manifest: `{"messages":{}}`, preserve: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			dir := filepath.Join(root, "history", "ws_test", "conv_test")
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "messages"), 0o755))
			index := filepath.Join(dir, "index.json")
			message := filepath.Join(dir, "messages", "u1.json")
			require.NoError(t, os.WriteFile(index, []byte(`{"messages":[{"id":"u1"}]}`), 0o600))
			require.NoError(t, os.WriteFile(message, []byte(`{"role":"user","message":{"content":[{"type":"text","text":"keep until cleared"}]}}`), 0o600))
			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodeBuddy: {root}}, Machine: "test"})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			engine.SyncAll(t.Context(), nil)
			if tc.manifest != "" {
				require.NoError(t, os.WriteFile(index, []byte(tc.manifest), 0o600))
			}
			if tc.remove {
				require.NoError(t, os.Remove(message))
			} else if tc.message != "" {
				require.NoError(t, os.WriteFile(message, []byte(tc.message), 0o600))
			}
			engine.SyncAll(t.Context(), nil)
			msgs, err := database.GetMessages(t.Context(), "codebuddy:conv_test", 0, 100, true)
			require.NoError(t, err)
			sess, err := database.GetSessionFull(t.Context(), "codebuddy:conv_test")
			require.NoError(t, err)
			require.NotNil(t, sess)
			if tc.preserve {
				require.Len(t, msgs, 1)
				assert.Equal(t, "keep until cleared", msgs[0].Content)
				assert.Equal(t, 1, sess.MessageCount)
			} else {
				assert.Empty(t, msgs)
				assert.Zero(t, sess.MessageCount)
				assert.Zero(t, sess.UserMessageCount)
			}
		})
	}
}

func TestSyncCodeBuddyCBCSubagentsAndSidecarRefresh(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projects := filepath.Join(root, "projects")
	mainPath := filepath.Join(projects, "-workspace-demo", "run-1.jsonl")
	subPath := filepath.Join(projects, "-workspace-demo", "run-1", "subagents", "agent-review.jsonl")
	sidecar := filepath.Join(projects, "-workspace-demo", "run-1", "tool-results", "call-1.txt")

	require.NoError(t, os.MkdirAll(filepath.Dir(subPath), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(sidecar), 0o755))
	require.NoError(t, os.WriteFile(sidecar, []byte("initial tool output"), 0o600))

	mainLines := `{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"sessionId":"run-1","cwd":"/workspace/demo","content":"Check build"}` + "\n" +
		`{"id":"c1","parentId":"u1","type":"function_call","name":"Bash","callId":"call-1","arguments":"{\"command\":\"make\"}","timestamp":1793000000002,"providerData":{"agent":"cli","conversationRequestId":"req-1","messageId":"m1","stepSeq":1,"model":"glm-5.1","rawUsage":{"prompt_tokens":100,"completion_tokens":20}}}` + "\n" +
		`{"id":"r1","parentId":"c1","type":"function_call_result","name":"Bash","callId":"call-1","output":"<persisted-output>\nFull output saved to: ` + filepath.ToSlash(sidecar) + `\n</persisted-output>","timestamp":1793000000003,"providerData":{"toolResult":{"subAgent":{"sessionId":"agent-review"}}}}` + "\n"
	subLines := `{"id":"su1","type":"message","role":"user","timestamp":1793000000004,"cwd":"/workspace/demo","content":"Review logs"}` + "\n" +
		`{"id":"sa1","parentId":"su1","type":"message","role":"assistant","timestamp":1793000000005,"content":"Clean."}` + "\n"

	require.NoError(t, os.WriteFile(mainPath, []byte(mainLines), 0o600))
	require.NoError(t, os.WriteFile(subPath, []byte(subLines), 0o600))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodeBuddy: {root}},
		Machine:   "test",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)

	mainSess, err := database.GetSessionFull(t.Context(), "codebuddy:run-1")
	require.NoError(t, err)
	require.NotNil(t, mainSess)
	assert.Equal(t, "demo", mainSess.Project)

	subSess, err := database.GetSessionFull(t.Context(), "codebuddy:run-1:subagent:agent-review")
	require.NoError(t, err)
	require.NotNil(t, subSess)
	require.NotNil(t, subSess.ParentSessionID)
	assert.Equal(t, "codebuddy:run-1", *subSess.ParentSessionID)
	assert.Equal(t, "subagent", subSess.RelationshipType)

	msgs, err := database.GetMessages(t.Context(), "codebuddy:run-1", 0, 100, true)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "codebuddy:run-1:subagent:agent-review", msgs[1].ToolCalls[0].SubagentSessionID)
	require.Len(t, msgs[1].ToolCalls[0].ResultEvents, 1)
	assert.Equal(t, "initial tool output", msgs[1].ToolCalls[0].ResultEvents[0].Content)

	// Updating only the persisted tool-results sidecar refreshes the session.
	require.NoError(t, os.WriteFile(sidecar, []byte("updated tool output"), 0o600))
	engine.SyncAll(t.Context(), nil)

	msgs, err = database.GetMessages(t.Context(), "codebuddy:run-1", 0, 100, true)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	require.Len(t, msgs[1].ToolCalls[0].ResultEvents, 1)
	assert.Equal(t, "updated tool output", msgs[1].ToolCalls[0].ResultEvents[0].Content)

	// Deleting the persisted tool-output file keeps the archived text on resync.
	require.NoError(t, os.Remove(sidecar))
	engine.SyncAll(t.Context(), nil)

	msgs, err = database.GetMessages(t.Context(), "codebuddy:run-1", 0, 100, true)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	require.Len(t, msgs[1].ToolCalls[0].ResultEvents, 1)
	assert.Equal(t, "updated tool output", msgs[1].ToolCalls[0].ResultEvents[0].Content)

	// A later transcript update after the sidecar disappears still imports and
	// retains the archived tool output.
	mainLines += `{"id":"a2","parentId":"r1","type":"message","role":"assistant","timestamp":1793000000006,"content":[{"type":"output_text","text":"Build complete."}]}` + "\n"
	require.NoError(t, os.WriteFile(mainPath, []byte(mainLines), 0o600))
	engine.SyncAll(t.Context(), nil)

	msgs, err = database.GetMessages(t.Context(), "codebuddy:run-1", 0, 100, true)
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	require.Len(t, msgs[1].ToolCalls, 1)
	require.Len(t, msgs[1].ToolCalls[0].ResultEvents, 1)
	assert.Equal(t, "updated tool output", msgs[1].ToolCalls[0].ResultEvents[0].Content)
	assert.Equal(t, "Build complete.", msgs[2].Content)
}

func TestSyncCodeBuddyCBCTruncatedFirstLineAndEmptyRewind(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	transcript := filepath.Join(root, "projects", "-workspace-demo", "run-2.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(transcript), 0o755))

	initial := `{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"sessionId":"run-2","cwd":"/workspace/demo","content":"Initial prompt"}` + "\n" +
		`{"id":"a1","parentId":"u1","type":"message","role":"assistant","timestamp":1793000000002,"content":"Initial reply"}` + "\n"
	require.NoError(t, os.WriteFile(transcript, []byte(initial), 0o600))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodeBuddy: {root}},
		Machine:   "test",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	// An unfinished first line does not wipe the archived conversation and
	// retries once the transcript is complete.
	require.NoError(t, os.WriteFile(transcript, []byte(`{"id":"u1","type":"message"`), 0o600))
	engine.SyncAll(t.Context(), nil)

	msgs, err := database.GetMessages(t.Context(), "codebuddy:run-2", 0, 100, true)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, "Initial prompt", msgs[0].Content)

	// Rewinding before the first prompt replaces the archived conversation with
	// an empty transcript rather than leaving stale messages behind.
	rewound := initial + `{"id":"n1","type":"resend-fork-notice","timestamp":1793000000003}` + "\n"
	require.NoError(t, os.WriteFile(transcript, []byte(rewound), 0o600))
	engine.SyncAll(t.Context(), nil)

	msgs, err = database.GetMessages(t.Context(), "codebuddy:run-2", 0, 100, true)
	require.NoError(t, err)
	assert.Empty(t, msgs)
	sess, err := database.GetSessionFull(t.Context(), "codebuddy:run-2")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Zero(t, sess.MessageCount)

	// Sending a new prompt after the empty rewind imports the fresh branch.
	resumed := rewound + `{"id":"u2","type":"message","role":"user","timestamp":1793000000004,"content":"Fresh prompt"}` + "\n"
	require.NoError(t, os.WriteFile(transcript, []byte(resumed), 0o600))
	engine.SyncAll(t.Context(), nil)

	msgs, err = database.GetMessages(t.Context(), "codebuddy:run-2", 0, 100, true)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, "Fresh prompt", msgs[0].Content)
}

func TestSyncCodeBuddyCBC5xWinsOver4xAfterDelete(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cbcPath := filepath.Join(home, "projects", "-workspace-demo", "conv_shared.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(cbcPath), 0o755))
	cbcBody := `{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"sessionId":"conv_shared","cwd":"/workspace/demo","content":"4x turn"}` + "\n" +
		`{"id":"u2","parentId":"u1","type":"message","role":"user","timestamp":1793000000002,"content":"5x extended turn"}` + "\n"
	require.NoError(t, os.WriteFile(cbcPath, []byte(cbcBody), 0o600))

	for _, tc := range []struct {
		id, text string
	}{
		{id: "conv_shared", text: "stale 4x turn"},
		{id: "conv_legacy_only", text: "legacy only turn"},
	} {
		dir := filepath.Join(home, "history", "ws_1", tc.id)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "messages"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "index.json"), []byte(`{"messages":[{"id":"m1"}]}`), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "messages", "m1.json"), []byte(`{"role":"user","message":{"content":[{"type":"text","text":"`+tc.text+`"}]}}`), 0o600))
	}

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodeBuddy: {home}},
		Machine:   "test",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)

	// Delete the 5.x transcript while the older same-ID 4.x manifest stays on disk.
	require.NoError(t, os.Remove(cbcPath))
	engine.SyncAll(t.Context(), nil)

	// Archived 5.x session is preserved and never downgraded by the stale 4.x copy.
	sharedSess, err := database.GetSessionFull(t.Context(), "codebuddy:conv_shared")
	require.NoError(t, err)
	require.NotNil(t, sharedSess)
	require.NotNil(t, sharedSess.FilePath)
	assert.Equal(t, ".jsonl", filepath.Ext(*sharedSess.FilePath))
	sharedMsgs, err := database.GetMessages(t.Context(), "codebuddy:conv_shared", 0, 100, true)
	require.NoError(t, err)
	require.Len(t, sharedMsgs, 2)
	assert.Equal(t, "5x extended turn", sharedMsgs[1].Content)

	// Unconverted 4.x-only sessions still import and update normally.
	legacyMsgPath := filepath.Join(home, "history", "ws_1", "conv_legacy_only", "messages", "m1.json")
	require.NoError(t, os.WriteFile(legacyMsgPath, []byte(`{"role":"user","message":{"content":[{"type":"text","text":"updated legacy turn"}]}}`), 0o600))
	engine.SyncAll(t.Context(), nil)
	legacyMsgs, err := database.GetMessages(t.Context(), "codebuddy:conv_legacy_only", 0, 100, true)
	require.NoError(t, err)
	require.Len(t, legacyMsgs, 1)
	assert.Equal(t, "updated legacy turn", legacyMsgs[0].Content)
}
