package sync

import (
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
