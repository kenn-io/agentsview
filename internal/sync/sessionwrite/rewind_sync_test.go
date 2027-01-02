package sessionwrite_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestSyncRewind(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		agent            parser.AgentType
		path, id, marker string
		partial          bool
	}{
		{parser.AgentGemini, "tmp/project/chats/session-2026-06-21T12-00-rewind.jsonl", "gemini:rewind", `{"$rewindTo"`, false},
		{parser.AgentQwen, "project/chats/session-rewind.jsonl", "qwen:rewind", `{"type":"system","subtype":"rewind"`, false},
		{parser.AgentCodex, "2026/12/13/rollout-2026-12-13T11-00-00-0198c0de-0000-7000-8000-000000004334.jsonl", "codex:0198c0de-0000-7000-8000-000000004334", `{"type":"event_msg","payload":{"type":"thread_rolled_back"`, false},
		{parser.AgentGemini, "tmp/project/chats/session-2026-06-21T12-00-rewind.jsonl", "gemini:rewind", `{"id":"reply","type":"gemini","content":"partial withdrawn"}`, true},
		{parser.AgentQwen, "project/chats/session-rewind.jsonl", "qwen:rewind", `{"type":"system","subtype":"rewind"`, true},
	} {
		name := string(tc.agent)
		if tc.partial {
			name += "/partial"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			var data []byte
			var err error
			switch {
			case !tc.partial:
				data, err = os.ReadFile(filepath.Join("../../parser/testdata/data-version-corpus", string(tc.agent), tc.path))
			case tc.agent == parser.AgentQwen:
				data, err = os.ReadFile("../../parser/testdata/qwen-rewind-tool.jsonl")
			default:
				data = []byte(`{"sessionId":"rewind","startTime":"2026-06-21T12:00:00Z"}
{"id":"first","type":"user","content":"kept"}
{"id":"second","type":"user","content":"question"}
{"id":"reply","type":"gemini","content":"partial"}
{"id":"reply","type":"gemini","content":"partial withdrawn"}
{"$rewindTo":"second"}
{"id":"third","type":"user","content":"replacement"}
`)
			}
			require.NoError(t, err)
			prefix, _, ok := strings.Cut(string(data), tc.marker)
			require.True(t, ok)
			root := t.TempDir()
			path := filepath.Join(root, tc.path)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(prefix), 0o600))
			d := dbtest.OpenTestDB(t)
			e := sync.NewEngine(ctx, d, sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}})
			t.Cleanup(e.Close)
			require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
			old, err := d.GetAllMessages(ctx, tc.id)
			require.NoError(t, err)
			require.GreaterOrEqual(t, len(old), 2)
			if !tc.partial {
				require.Equal(t, "withdrawn", old[1].Content)
				_, err = d.PinMessage(ctx, tc.id, old[1].ID, new("keep my note"))
				require.NoError(t, err)
				before, err := d.Search(ctx, db.SearchFilter{Query: "withdrawn"})
				require.NoError(t, err)
				require.NotEmpty(t, before.Results)
			}
			exported, err := d.ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = f.Write(data[len(prefix):])
			require.NoError(t, f.Close())
			require.NoError(t, err)
			require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
			after, err := d.Search(ctx, db.SearchFilter{Query: "withdrawn"})
			require.NoError(t, err)
			assert.Empty(t, after.Results)
			rows, err := d.GetAllMessages(ctx, tc.id)
			require.NoError(t, err)
			require.NotEmpty(t, rows)
			assert.Equal(t, "replacement", rows[len(rows)-1].Content)
			if tc.partial {
				if tc.agent == parser.AgentQwen {
					checkRewoundCalls(t, d, tc.id, rows)
				}
				for _, row := range rows {
					if row.IsSystem {
						continue
					}
					assert.NotContains(t, row.Content, "withdrawn")
					for _, call := range row.ToolCalls {
						assert.NotContains(t, call.ResultContent, "withdrawn")
					}
				}
				return
			}
			require.Len(t, rows, 4)
			assert.Equal(t, "withdrawn", rows[1].Content)
			var withdrawn string
			for _, change := range exported.Changes {
				if change.Type == "message" && change.Ordinal == 1 {
					withdrawn = change.MessageID
				}
			}
			require.NotEmpty(t, withdrawn)
			changes, err := d.ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{Checkpoint: exported.Checkpoint})
			require.NoError(t, err)
			assert.True(t, slices.ContainsFunc(changes.Changes, func(c db.ConversationChange) bool {
				return c.MessageID == withdrawn && c.Deleted
			}), "the rewound message is published as deleted")
			full, err := d.ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
			require.NoError(t, err)
			var live []int
			for _, change := range full.Changes {
				if change.Type == "message" && !change.Deleted {
					live = append(live, change.Ordinal)
				}
			}
			slices.Sort(live)
			assert.Equal(t, []int{0, 3}, live, "only the messages still in the conversation are live")
			assert.Equal(t, parser.SourceSubtypeWithdrawn, rows[1].SourceSubtype)
			if tc.agent != parser.AgentCodex {
				assert.Equal(t, old[1].ID, rows[1].ID)
			}
			pins, err := d.ListPinnedMessages(ctx, tc.id, "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, new("keep my note"), pins[0].Note)
			assert.Equal(t, 1, pins[0].Ordinal)
			if tc.agent == parser.AgentCodex {
				require.NoError(t, d.SetSessionDataVersion(ctx, tc.id, db.CurrentDataVersion()-1))
				require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
				pins, err = d.ListPinnedMessages(ctx, tc.id, "")
				require.NoError(t, err)
				require.Len(t, pins, 1)
				assert.Equal(t, 1, pins[0].Ordinal)
				assert.Equal(t, new("keep my note"), pins[0].Note)
			}
		})
	}
}

func checkRewoundCalls(t *testing.T, d *archivedb.DB, id string, rows []db.Message) {
	t.Helper()
	ctx := t.Context()
	timing, err := d.GetSessionTiming(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, timing)
	assert.Zero(t, timing.ToolCallCount)
	require.Len(t, rows[1].ToolCalls, 1)
	assert.Contains(t, rows[1].ToolCalls[0].ResultContent, "withdrawn result")
	tools, err := d.GetAnalyticsTools(ctx, db.AnalyticsFilter{})
	require.NoError(t, err)
	assert.Zero(t, tools.TotalCalls)
	activity, err := d.GetAnalyticsActivity(ctx, db.AnalyticsFilter{}, "day")
	require.NoError(t, err)
	require.NotEmpty(t, activity.Series)
	for _, day := range activity.Series {
		assert.Zero(t, day.ToolCalls)
	}
}

func TestGeminiRewindWithoutAppendRefreshesTools(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "tmp/project/chats/session-2026-06-21T12-00-rewind.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	const chat = `{"sessionId":"rewind","startTime":"2026-06-21T12:00:00Z"}
{"id":"first","type":"user","content":"Review the changes"}
{"id":"second","type":"user","content":"Read the notes"}
{"id":"reply","type":"gemini","toolCalls":[{"id":"read","name":"read_file","args":{"file_path":"notes.md"}}]}
`
	d := dbtest.OpenTestDB(t)
	e := sync.NewEngine(ctx, d, sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}})
	t.Cleanup(e.Close)
	syncTools := func(data string) int {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
		require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
		tools, err := d.GetAnalyticsTools(ctx, db.AnalyticsFilter{})
		require.NoError(t, err)
		return tools.TotalCalls
	}
	require.Equal(t, 1, syncTools(chat))
	require.Zero(t, syncTools(chat+`{"$rewindTo":"second"}`+"\n"))
}

func TestSyncRewoundToolFailures(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "tmp/project/chats/session-2026-06-21T12-00-rewind.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	const id = "gemini:rewind"
	const chat = `{"sessionId":"rewind","startTime":"2026-06-21T12:00:00Z"}
{"id":"first","type":"user","content":"Review the changes"}
{"id":"second","type":"user","content":"Write the notes and open a PR"}
{"id":"reply","type":"gemini","toolCalls":[{"id":"write","name":"write_file","args":{"file_path":"notes.md","content":"Review"}},{"id":"pr","name":"run_shell_command","args":{"command":"gh pr create"},"result":[{"functionResponse":{"response":{"error":"Error: failed to create pull request"}}}]}]}
`
	require.NoError(t, os.WriteFile(path, []byte(chat), 0o600))
	d := dbtest.OpenTestDB(t)
	e := sync.NewEngine(ctx, d, sync.EngineConfig{FrictionEnabled: true, Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}})
	t.Cleanup(e.Close)
	require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
	_, err := e.BackfillFriction(ctx)
	require.NoError(t, err)
	s, err := d.GetSession(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, s)
	require.Equal(t, 1, s.ToolFailureSignalCount)
	findings, err := d.SessionFrictionFindings(ctx, id)
	require.NoError(t, err)
	require.NotEmpty(t, findings)
	assert.Equal(t, "error", findings[0].Kind)
	const rewind = `{"$rewindTo":"second"}
{"id":"third","type":"user","content":"Just summarize"}
`
	require.NoError(t, os.WriteFile(path, []byte(chat+rewind), 0o600))
	require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
	_, err = e.BackfillFriction(ctx)
	require.NoError(t, err)
	s, err = d.GetSession(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Zero(t, s.ToolFailureSignalCount)
	findings, err = d.SessionFrictionFindings(ctx, id)
	require.NoError(t, err)
	assert.Empty(t, findings)
	msgs, err := d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, msgs, 4)
	assert.Len(t, msgs[2].ToolCalls, 2)
}

func TestSyncRewoundEditHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "tmp/project/chats/session-2026-06-21T12-00-rewind.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	const chat = `{"sessionId":"rewind","startTime":"2026-06-21T12:00:00Z"}
{"id":"first","type":"user","content":"Review the changes"}
{"id":"second","type":"user","content":"Write the notes"}
{"id":"reply","type":"gemini","toolCalls":[{"id":"failed","name":"write_file","args":{"file_path":"/work/notes.md","content":"Review"},"result":[{"functionResponse":{"response":{"error":"Error: permission denied"}}}]},{"id":"saved","name":"write_file","args":{"file_path":"/work/notes.md","content":"Review"},"result":[{"functionResponse":{"response":{"output":"File written"}}}]}]}
{"$rewindTo":"second"}
{"id":"third","type":"user","content":"Just summarize"}
`
	require.NoError(t, os.WriteFile(path, []byte(chat), 0o600))
	d := dbtest.OpenTestDB(t)
	e := sync.NewEngine(ctx, d, sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}})
	t.Cleanup(e.Close)
	require.Equal(t, 1, e.SyncAll(ctx, nil).Synced)
	history, err := d.FileHistory(ctx, db.FileHistoryParams{Path: "/work/notes.md", WritesOnly: true, Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 2, history.Total)
	assert.Equal(t, 1, history.EditCount)
	require.Len(t, history.Calls, 1)
	assert.Equal(t, "content", history.Calls[0].Outcome)
}
