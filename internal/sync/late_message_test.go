package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestSyncLateMessageUpdates(t *testing.T) {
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
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, Machine: "local", DisableSignalRecomputation: true})
			t.Cleanup(engine.Close)
			for i, content := range []string{initial, complete} {
				require.NoError(t, os.WriteFile(path, []byte(content), 0600))
				stamp := time.Unix(1700000000+int64(i), 0)
				require.NoError(t, os.Chtimes(path, stamp, stamp))
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
				msgs, err := database.GetAllMessages(t.Context(), string(tc.agent)+":"+tc.id)
				require.NoError(t, err)
				require.GreaterOrEqual(t, len(msgs), 2)
				if tc.agent == parser.AgentGemini {
					require.Len(t, msgs, 2)
					require.Equal(t, "m2", msgs[1].SourceUUID)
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

func TestSyncKeepsStoredMessagesWhenSourceShrinks(t *testing.T) {
	const header = `{"sessionId":"late","projectHash":"abcdef1234567890","startTime":"2026-01-01T00:00:00Z","kind":"main"}` + "\n"
	user := func(id string) string {
		return `{"id":"` + id + `","type":"user","content":[{"text":"hello"}]}` + "\n"
	}
	reply := func(id, content string, output int) string {
		return fmt.Sprintf(`{"id":%q,"type":"gemini","content":%q,"tokens":{"input":10,"output":%d}}`, id, content, output) + "\n"
	}
	long := strings.Repeat("long answer ", 100)
	full := header + user("m1") + reply("m2", long, 5) + user("m3") + reply("m4", "second", 7)
	syncEach := func(t *testing.T, policy config.ArchiveContent, contents ...string) (*db.Session, []db.Message) {
		t.Helper()
		root := t.TempDir()
		path := filepath.Join(root, "tmp/abcdef1234567890/chats/session-001.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		database := openTestDB(t)
		database.SetArchiveContent(policy)
		engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}, Machine: "local", DisableSignalRecomputation: true})
		t.Cleanup(engine.Close)
		for i, content := range contents {
			require.NoError(t, os.WriteFile(path, []byte(content), 0600))
			stamp := time.Unix(1700000000+int64(i), 0)
			require.NoError(t, os.Chtimes(path, stamp, stamp))
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
		}
		session, err := database.GetSessionFull(t.Context(), "gemini:late")
		require.NoError(t, err)
		require.NotNil(t, session)
		msgs, err := database.GetAllMessages(t.Context(), "gemini:late")
		require.NoError(t, err)
		return session, msgs
	}

	t.Run("smaller file with as many messages", func(t *testing.T) {
		cut := header + user("m1") + reply("m2", "cut", 5) + user("m3") + reply("m4", "second", 7)
		// The shortened file is parsed a second time when it is touched.
		_, msgs := syncEach(t, config.ArchiveContentFull, full, cut, cut)
		require.Len(t, msgs, 4)
		require.Contains(t, msgs[1].Content, long)
	})

	t.Run("smaller file with new messages", func(t *testing.T) {
		_, msgs := syncEach(t, config.ArchiveContentFull, full,
			header+user("m1")+reply("m2", "cut", 5)+user("m3")+reply("m4", "second", 7)+user("m5"))
		require.Len(t, msgs, 5)
		require.Contains(t, msgs[1].Content, "cut")
	})

	t.Run("fewer messages still updates session details", func(t *testing.T) {
		session, msgs := syncEach(t, config.ArchiveContentFull, full,
			header+user("m1")+reply("m2", "cut", 5)+`{"$set":{"summary":"renamed"}}`+"\n")
		require.Len(t, msgs, 4)
		require.NotNil(t, session.SessionName)
		require.Equal(t, "renamed", *session.SessionName)
		require.Equal(t, 4, session.MessageCount)
		require.Equal(t, 2, session.UserMessageCount)
		require.Equal(t, 12, session.TotalOutputTokens)
	})

	t.Run("usage-only rows are fewer than the message count", func(t *testing.T) {
		// Two of the four messages are stored, so three parsed messages
		// in a larger file replace them.
		session, msgs := syncEach(t, config.ArchiveContentUsage, full,
			header+user("m1")+reply("m2", long+long, 9)+reply("m4", "second", 7))
		require.Len(t, msgs, 2)
		require.Equal(t, 9, msgs[0].OutputTokens)
		require.Equal(t, 16, session.TotalOutputTokens)
	})

	t.Run("usage-only truncation keeps the message count", func(t *testing.T) {
		session, msgs := syncEach(t, config.ArchiveContentUsage, full,
			header+user("m1")+`{"$set":{"summary":"renamed"}}`+"\n")
		require.Len(t, msgs, 2)
		require.Equal(t, 4, session.MessageCount)
		require.Equal(t, 12, session.TotalOutputTokens)
	})
}
