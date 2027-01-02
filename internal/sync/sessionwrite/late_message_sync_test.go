package sessionwrite_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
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
		{parser.AgentQClaw, "main/sessions/abc-123.jsonl", "main:real-tc", "data-version-corpus/qclaw/main/sessions/abc-123.jsonl", `"role":"toolResult"`, "file2"},
		{parser.AgentHermes, "session.jsonl", "session", "data-version-corpus/hermes/session.jsonl", `{"role":"tool"`, "package main"},
		{parser.AgentDeepSeekTUI, "session_123.json", "session_tools", "data-version-corpus/deepseek-tui/session_123.json", "{\"role\": \"user\", \"content\": [\n      {\"type\": \"tool_result\"", "package main"},
		{parser.AgentGemini, "tmp/abcdef1234567890/chats/session-001.jsonl", "late", "", "", "updated answer"},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			t.Parallel()
			initial := `{"sessionId":"late","projectHash":"abcdef1234567890","startTime":"2026-01-01T00:00:00Z","kind":"main"}
{"id":"m1","type":"user","content":[{"text":"hello"}]}
{"id":"m2","type":"gemini","thoughts":[{"subject":"thinking","description":"working"}],"content":""}
`
			complete := initial + `{"id":"m2","type":"gemini","thoughts":[{"subject":"thinking","description":"working"}],"content":"updated answer"}
`
			if tc.fixture != "" {
				data, err := os.ReadFile(filepath.Join("../../parser/testdata", tc.fixture))
				require.NoError(t, err)
				complete = string(data)
				prefix, _, found := strings.Cut(complete, tc.marker)
				require.True(t, found)
				initial = prefix[:strings.LastIndexByte(prefix, '\n')+1]
				if filepath.Ext(tc.path) == ".json" {
					initial = strings.TrimSuffix(strings.TrimSpace(initial), ",") + "]}"
				}
			}
			root := t.TempDir()
			path := filepath.Join(root, tc.path)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, Machine: "local", DisableSignalRecomputation: true})
			t.Cleanup(engine.Close)
			var initialMsgs, archived []db.Message
			for i, content := range []string{initial, complete, initial} {
				require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
				stamp := time.Unix(1700000000+int64(i), 0)
				require.NoError(t, os.Chtimes(path, stamp, stamp))
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
				msgs, err := database.GetAllMessages(t.Context(), string(tc.agent)+":"+tc.id)
				require.NoError(t, err)
				require.GreaterOrEqual(t, len(msgs), 2)
				switch i {
				case 0:
					initialMsgs = msgs
				case 1:
					archived = msgs
				case 2:
					if tc.agent == parser.AgentDeepSeekTUI {
						// CodeWhale's messages array is authoritative for the
						// current branch, so reverting restores the initial
						// transcript's message count, contents, and cleared tool result.
						require.Len(t, msgs, len(initialMsgs))
						for j := range initialMsgs {
							require.Equal(t, initialMsgs[j].Role, msgs[j].Role)
							require.Equal(t, initialMsgs[j].Content, msgs[j].Content)
						}
						require.Empty(t, msgs[1].ToolCalls[0].ResultContent)
						continue
					}
					require.Equal(t, archived, msgs)
				}
				if tc.agent == parser.AgentGemini {
					require.Len(t, msgs, 2)
					if i == 0 {
						require.Contains(t, msgs[1].Content, "working")
						_, err = database.PinMessage(t.Context(), "gemini:late", msgs[1].ID, new("saved"))
						require.NoError(t, err)
					} else {
						require.Contains(t, msgs[1].Content, tc.want)
						pins, err := database.ListPinnedMessages(t.Context(), "gemini:late", "")
						require.NoError(t, err)
						require.Len(t, pins, 1)
						require.Equal(t, new("saved"), pins[0].Note)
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

// Posit Assistant and OpenHands keep one session in several files.
func TestSyncLateToolResultInMultiFileSession(t *testing.T) {
	t.Parallel()
	const openHandsID = "086c7ecf6cb746b69fbcb900358d1247"
	for _, tc := range []struct {
		agent    parser.AgentType
		id, late string
		want     string
		length   int
		initial  func(complete string) string // "" means the file does not exist yet
	}{
		{
			parser.AgentPositAssistant, "posit-assistant:11111111", "a1b2c3d4/11111111/lm-messages.jsonl",
			"", len("region,amount\nwest,100\n"), // the text of a file read is not stored
			func(complete string) string {
				prefix, _, _ := strings.Cut(complete, `{"id":2,`)
				return prefix
			},
		},
		{
			parser.AgentOpenHands, "openhands:086c7ecf-6cb7-46b6-9fbc-b900358d1247", openHandsID + "/events/event-00002-observation.json",
			"panic: boom", len("panic: boom"),
			func(string) string { return "" },
		},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			require.NoError(t, os.CopyFS(root, os.DirFS(filepath.Join("../../parser/testdata/data-version-corpus", string(tc.agent)))))
			late := filepath.Join(root, filepath.FromSlash(tc.late))
			complete, err := os.ReadFile(late)
			require.NoError(t, err)
			require.NoError(t, os.Remove(late))
			if initial := tc.initial(string(complete)); initial != "" {
				require.NoError(t, os.WriteFile(late, []byte(initial), 0o600))
			}
			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, Machine: "local", DisableSignalRecomputation: true})
			t.Cleanup(engine.Close)

			result := func() db.ToolCall {
				engine.SyncAll(t.Context(), nil)
				msgs, err := database.GetAllMessages(t.Context(), tc.id)
				require.NoError(t, err)
				require.GreaterOrEqual(t, len(msgs), 2)
				require.NotEmpty(t, msgs[1].ToolCalls)
				return msgs[1].ToolCalls[0]
			}
			require.Zero(t, result().ResultContentLength)
			require.NoError(t, os.WriteFile(late, complete, 0o600))
			got := result()
			require.Equal(t, tc.want, got.ResultContent)
			require.Equal(t, tc.length, got.ResultContentLength)
		})
	}
}

func TestLatePiResultEvents(t *testing.T) {
	data, err := os.ReadFile("../../parser/testdata/pi/session.jsonl")
	require.NoError(t, err)
	lines := strings.Split(string(data), "\n")
	initial := strings.Join(lines[:3], "\n") + "\n"
	importEvents := func(files ...string) []db.ToolResultEvent {
		t.Helper()
		root := t.TempDir()
		path := filepath.Join(root, "encoded-cwd/session-123.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}}, Machine: "local", DisableSignalRecomputation: true})
		defer engine.Close()
		for _, file := range files {
			require.NoError(t, os.WriteFile(path, []byte(file), 0o600))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
		}
		msgs, err := database.GetAllMessages(t.Context(), "pi:pi-test-session-uuid")
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(msgs), 2)
		require.NotEmpty(t, msgs[1].ToolCalls)
		return msgs[1].ToolCalls[0].ResultEvents
	}
	for _, status := range []string{"completed", "errored"} {
		t.Run(status, func(t *testing.T) {
			result := lines[3]
			if status == "errored" {
				result = strings.Replace(result, `"isError":false`, `"isError":true`, 1)
				result = strings.Replace(result, `package auth\nfunc Login() {}`, "", 1)
			}
			complete := initial + result + "\n"
			want := importEvents(complete)
			require.Len(t, want, 1)
			require.Equal(t, status, want[0].Status)
			if status == "errored" {
				require.Empty(t, want[0].Content)
			}
			require.Equal(t, want, importEvents(initial, complete))
		})
	}
}
