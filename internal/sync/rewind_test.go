package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestSyncRewind(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		agent            parser.AgentType
		path, id, marker string
	}{
		{parser.AgentGemini, "tmp/project/chats/session-2026-06-21T12-00-rewind.jsonl", "gemini:rewind", `{"$rewindTo"`},
		{parser.AgentQwen, "project/chats/session-rewind.jsonl", "qwen:rewind", `{"type":"system","subtype":"rewind"`},
		{parser.AgentCodex, "2026/12/13/rollout-2026-12-13T11-00-00-0198c0de-0000-7000-8000-000000004334.jsonl", "codex:0198c0de-0000-7000-8000-000000004334", `{"type":"event_msg","payload":{"type":"thread_rolled_back"`},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			data, err := os.ReadFile(filepath.Join("../parser/testdata/data-version-corpus", string(tc.agent), tc.path))
			require.NoError(t, err)
			prefix, _, ok := strings.Cut(string(data), tc.marker)
			require.True(t, ok)
			root := t.TempDir()
			path := filepath.Join(root, tc.path)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(prefix), 0o600))
			d := dbtest.OpenTestDB(t)
			e := NewEngine(ctx, d, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}})
			t.Cleanup(e.Close)
			require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
			old, err := d.GetAllMessages(ctx, tc.id)
			require.NoError(t, err)
			require.GreaterOrEqual(t, len(old), 2)
			require.Equal(t, "withdrawn", old[1].Content)
			_, err = d.PinMessage(ctx, tc.id, old[1].ID, new("keep my note"))
			require.NoError(t, err)
			before, err := d.Search(ctx, db.SearchFilter{Query: "withdrawn"})
			require.NoError(t, err)
			require.NotEmpty(t, before.Results)
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = f.Write(data[len(prefix):])
			require.NoError(t, f.Close())
			require.NoError(t, err)
			require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
			active, err := d.GetSession(ctx, tc.id)
			require.NoError(t, err)
			require.NotNil(t, active)
			assert.Equal(t, 2, active.UserMessageCount)
			assert.Equal(t, 12, active.TotalOutputTokens)
			after, err := d.Search(ctx, db.SearchFilter{Query: "withdrawn"})
			require.NoError(t, err)
			assert.Empty(t, after.Results)
			rows, err := d.GetAllMessages(ctx, tc.id)
			require.NoError(t, err)
			require.Len(t, rows, 4)
			assert.True(t, rows[1].IsSystem)
			assert.Equal(t, "withdrawn", rows[1].Content)
			assert.Equal(t, parser.SourceSubtypeWithdrawn, rows[1].SourceSubtype)
			if tc.agent != parser.AgentCodex {
				assert.Equal(t, old[1].ID, rows[1].ID)
			}
			pins, err := d.ListPinnedMessages(ctx, tc.id, "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, new("keep my note"), pins[0].Note)
			if tc.agent != parser.AgentCodex {
				shortened, _, _ := strings.Cut(string(data), "replacement")
				shortened = shortened[:strings.LastIndexByte(shortened, '\n')+1]
				require.NoError(t, os.WriteFile(path, []byte(shortened), 0o600))
				e.SyncAll(ctx, nil)
				archived, err := d.GetAllMessages(ctx, tc.id)
				require.NoError(t, err)
				require.NotEmpty(t, archived)
				assert.Equal(t, "replacement", archived[len(archived)-1].Content)
			}
		})
	}
}

// A rewind can arrive in the same sync as the end of the reply it withdraws.
func TestSyncRewindAfterPartialTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                    string
		agent                   parser.AgentType
		path, id, before, after string
	}{
		{
			"Gemini reply completed with its rewind", parser.AgentGemini,
			"tmp/project/chats/session-2026-06-21T12-00-rewind.jsonl", "gemini:rewind",
			`{"sessionId":"rewind","startTime":"2026-06-21T12:00:00Z"}
{"id":"first","type":"user","content":"kept"}
{"id":"second","type":"user","content":"question"}
{"id":"reply","type":"gemini","content":"partial"}
`,
			`{"id":"reply","type":"gemini","content":"partial withdrawn"}
{"$rewindTo":"second"}
{"id":"third","type":"user","content":"replacement"}
`,
		},
		{
			"Qwen rewind inside a tool turn", parser.AgentQwen,
			"project/chats/session-rewind.jsonl", "qwen:rewind",
			`{"sessionId":"rewind","uuid":"first","type":"user","message":{"role":"user","parts":[{"text":"kept"}]}}
{"uuid":"call","type":"assistant","message":{"role":"model","parts":[{"functionCall":{"id":"call","name":"read_file","args":{}}}]}}
{"uuid":"result","type":"tool_result","message":{"role":"user","parts":[{"functionResponse":{"id":"call","name":"read_file","response":{"output":"withdrawn result"}}}]}}
{"uuid":"reply","type":"assistant","message":{"role":"model","parts":[{"text":"withdrawn reply"}]}}
`,
			`{"type":"system","subtype":"rewind","parentUuid":"call"}
{"uuid":"third","type":"user","message":{"role":"user","parts":[{"text":"replacement"}]}}
`,
		},
	} {
		for _, synced := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/synced before rewind %t", tc.name, synced), func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				root := t.TempDir()
				path := filepath.Join(root, tc.path)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				d := dbtest.OpenTestDB(t)
				e := NewEngine(ctx, d, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}})
				t.Cleanup(e.Close)
				if synced {
					require.NoError(t, os.WriteFile(path, []byte(tc.before), 0o600))
					require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
				}
				require.NoError(t, os.WriteFile(path, []byte(tc.before+tc.after), 0o600))
				require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)

				found, err := d.Search(ctx, db.SearchFilter{Query: "withdrawn"})
				require.NoError(t, err)
				assert.Empty(t, found.Results)
				rows, err := d.GetAllMessages(ctx, tc.id)
				require.NoError(t, err)
				for _, row := range rows {
					if row.IsSystem {
						continue
					}
					assert.NotContains(t, row.Content, "withdrawn")
					for _, call := range row.ToolCalls {
						assert.NotContains(t, call.ResultContent, "withdrawn")
					}
				}
				require.NotEmpty(t, rows)
				assert.Equal(t, "replacement", rows[len(rows)-1].Content)
			})
		}
	}
}

func TestCodexRewindStagedCall(t *testing.T) {
	const uuid = "0198c0de-0000-7000-8000-000000004334"
	const ts = "2024-01-01T10:00:00Z"
	const image = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	call := testjsonl.CodexFunctionCallJSON("exec_command", "", ts)
	content := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(uuid, "/project", "codex_cli_rs", ts),
		testjsonl.CodexMsgJSON("user", "withdrawn", ts), `{"type":"event_msg","payload":{"type":"user_message"}}`, call, testjsonl.CodexFunctionCallOutputJSON("call_test", image, ts),
		`{"type":"event_msg","payload":{"type":"thread_rolled_back","num_turns":1}}`,
		testjsonl.CodexMsgJSON("user", "replacement", ts), `{"type":"event_msg","payload":{"type":"user_message"}}`, call, testjsonl.CodexFunctionCallOutputJSON("call_test", "kept", ts))
	assertCodexStagedParity(t, uuid, content)
}
