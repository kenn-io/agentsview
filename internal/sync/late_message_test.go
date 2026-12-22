package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestSyncLateMessageUpdates(t *testing.T) {
	t.Parallel()
	const thread = "T-019ca26f-aaaa-bbbb-cccc-dddddddddddd"
	const flow = "session-5de701fc-7454-4858-a249-95cac4fd3b51.jsonl"
	for _, tc := range []struct {
		agent                           parser.AgentType
		path, id, fixture, marker, want string
	}{
		{parser.AgentPi, "encoded-cwd/session-123.jsonl", "pi-test-session-uuid", "pi/session.jsonl", `"role":"toolResult"`, "package auth"},
		{parser.AgentOMP, "encoded-cwd/session-123.jsonl", "pi-test-session-uuid", "pi/session.jsonl", `"role":"toolResult"`, "package auth"},
		{parser.AgentOMO, "encoded-cwd/session-123.jsonl", "pi-test-session-uuid", "pi/session.jsonl", `"role":"toolResult"`, "package auth"},
		{parser.AgentStepCode, "encoded-cwd/session-123.jsonl", "pi-test-session-uuid", "pi/session.jsonl", `"role":"toolResult"`, "package auth"},
		{parser.AgentDirectAPI, "encoded-cwd/session-123.jsonl", "pi-test-session-uuid", "pi/session.jsonl", `"role":"toolResult"`, "package auth"},
		{parser.AgentQwen, "project/chats/session-123.jsonl", "7c1e2d3f-4a5b-4c6d-8e7f-901234567890", "qwen/session.jsonl", `"functionResponse"`, "TestParseDate"},
		{parser.AgentZencoder, "abc-123-def.jsonl", "tc-123", "zencoder/session_tools.jsonl", `"tool-result"`, "def paginate"},
		{parser.AgentKimi, "abc123/uuid-1/wire.jsonl", "abc123:uuid-1", "kimi/wire_session.jsonl", `"ToolResult"`, "main.go"},
		{parser.AgentIflow, "project/" + flow, "5de701fc-7454-4858-a249-95cac4fd3b51", "iflow/" + flow, `"tool_result"`, "Tauri"},
		{parser.AgentAmp, thread + ".json", thread, "amp/thread_tools.json", `"tool_result"`, "package main"},
		{parser.AgentGemini, "tmp/abcdef1234567890/chats/session-001.jsonl", "late", "", "", "updated answer"},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			t.Parallel()
			initial := `{"sessionId":"late","projectHash":"abcdef1234567890","startTime":"2026-01-01T00:00:00Z","kind":"main"}
{"id":"m1","type":"user","content":[{"text":"hello"}]}
{"id":"m2","type":"gemini","thoughts":[{"subject":"thinking","description":"working"}],"content":""}
`
			complete := initial + `{"id":"m2","type":"gemini","content":"updated answer"}
`
			if tc.fixture != "" {
				data, err := os.ReadFile(filepath.Join("../parser/testdata", tc.fixture))
				require.NoError(t, err)
				complete = string(data)
				prefix, _, found := strings.Cut(complete, tc.marker)
				require.True(t, found)
				initial = prefix[:strings.LastIndexByte(prefix, '\n')+1]
				if tc.agent == parser.AgentAmp {
					initial = strings.TrimSuffix(strings.TrimSpace(initial), ",") + "]}"
				}
			}
			root := t.TempDir()
			path := filepath.Join(root, tc.path)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, Machine: "local", DisableSignalRecomputation: true})
			t.Cleanup(engine.Close)
			for i, content := range []string{initial, complete} {
				require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
				stamp := time.Unix(1700000000+int64(i), 0)
				require.NoError(t, os.Chtimes(path, stamp, stamp))
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
				msgs, err := database.GetAllMessages(t.Context(), string(tc.agent)+":"+tc.id)
				require.NoError(t, err)
				require.GreaterOrEqual(t, len(msgs), 2)
				if tc.agent == parser.AgentGemini {
					require.Len(t, msgs, 2)
					if i == 0 {
						require.Contains(t, msgs[1].Content, "working")
					} else {
						require.Contains(t, msgs[1].Content, tc.want)
					}
					continue
				}
				require.NotEmpty(t, msgs[1].ToolCalls)
				result := msgs[1].ToolCalls[0].ResultContent
				if i == 0 {
					require.Empty(t, result)
				} else {
					require.Contains(t, result, tc.want)
				}
			}
		})
	}
}

func TestSyncGeminiRevisions(t *testing.T) {
	t.Parallel()
	const header = `{"sessionId":"late","projectHash":"abcdef1234567890","startTime":"2026-01-01T00:00:00Z","kind":"main"}
{"id":"m1","type":"user","content":[{"text":"hello"}]}
`
	const tool = `{"id":"m2","type":"gemini","toolCalls":[{"id":"call","name":"read_file","args":{"path":"a"}}]}` + "\n"
	const draft = `{"id":"m2","type":"gemini","content":"draft"}` + "\n"
	const answer = `{"id":"m2","type":"gemini","content":"updated answer"}` + "\n"
	const withUsage = `{"id":"m2","type":"gemini","content":"draft","toolCalls":[{"id":"call","name":"read_file","args":{"path":"a"}}],"tokens":{"input":12,"output":7}}` + "\n"
	for _, tc := range []struct {
		name      string
		revisions []string
		wantTool  bool
		upgrade   bool
	}{
		{"tool only", []string{tool, tool + answer}, false, false},
		{"added call and tokens", []string{draft, draft + withUsage}, true, false},
		{"skipped revision", []string{draft, draft + tool + answer}, false, false},
		{"shortened transcript", []string{answer, ""}, false, false},
		{"shortened transcript on upgrade", []string{answer, ""}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := filepath.Join(root, "tmp/abcdef1234567890/chats/session-001.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}, Machine: "local", DisableSignalRecomputation: true})
			t.Cleanup(engine.Close)
			for i, records := range tc.revisions {
				require.NoError(t, os.WriteFile(path, []byte(header+records), 0o600))
				if tc.upgrade && i > 0 {
					require.NoError(t, database.SetSessionDataVersion(t.Context(), "gemini:late", db.CurrentDataVersion()-1))
				}
				engine.SyncAll(t.Context(), nil)
				msgs, err := database.GetAllMessages(t.Context(), "gemini:late")
				require.NoError(t, err)
				require.Len(t, msgs, 2)
				if i == 0 {
					continue
				}
				if tc.wantTool {
					require.Equal(t, 7, msgs[1].OutputTokens)
					require.Len(t, msgs[1].ToolCalls, 1)
					require.Equal(t, "read_file", msgs[1].ToolCalls[0].ToolName)
				} else {
					require.Contains(t, msgs[1].Content, "updated answer")
					require.Empty(t, msgs[1].ToolCalls)
				}
			}
		})
	}
}
