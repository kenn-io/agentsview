package archivedb_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

// Version 294 counts requests that earlier versions left out. The hidden rows
// for them move later messages, which must keep their identity and pins.
func TestTokenCountUpgradeReparsesInPlace(t *testing.T) {
	t.Cleanup(coretest.EmptyDataVersionScopesAfterForTest(294))
	for _, tc := range []struct {
		agent  parser.AgentType
		source string
		id     string
		// old turns the stored session into what version 293 stored.
		old    string
		output int
		// input counts new and cached input tokens.
		input int
	}{
		{
			parser.AgentPi, "encoded-cwd/session-summaries.jsonl", "pi:summaries",
			`DELETE FROM usage_events;
			DELETE FROM messages WHERE is_system=1 AND is_compact_boundary=0;
			UPDATE messages SET ordinal=3, token_usage='', model='', output_tokens=0, has_output_tokens=0 WHERE is_compact_boundary=1;
			UPDATE sessions SET total_output_tokens=10, message_count=3`,
			40, 92000,
		},
		{
			parser.AgentQwen, "project/chats/session-requests.jsonl", "qwen:session-requests",
			`DELETE FROM usage_events WHERE dedup_key != 'a1'; UPDATE sessions SET total_output_tokens=1100`,
			9530, 257000,
		},
		{
			parser.AgentKimi, "abc123/requests/wire.jsonl", "kimi:abc123:requests",
			`DELETE FROM usage_events; UPDATE sessions SET total_output_tokens=500`,
			4501, 93002,
		},
		{
			parser.AgentGemini, "tmp/project/chats/session-2026-12-01T10-00-requests.json", "gemini:requests",
			`UPDATE messages SET token_usage='{"input_tokens":1,"output_tokens":55,"cache_read_input_tokens":1}', context_tokens=2 WHERE role='assistant'`,
			165, 92000,
		},
		{
			parser.AgentForge, ".forge.db", "forge:conv-compacted",
			`DELETE FROM usage_events`,
			100, 1000,
		},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			body, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "data-version-corpus", string(tc.agent), tc.source))
			require.NoError(t, err)
			dbtest.WriteTestFile(t, filepath.Join(root, tc.source), body)
			cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}}
			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, cfg)
			require.Positive(t, engine.SyncAll(ctx, nil).Synced)
			engine.Close()
			fresh, err := database.GetAllMessages(ctx, tc.id)
			require.NoError(t, err)

			require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, tc.old+"; UPDATE sessions SET data_version=293; PRAGMA user_version=293")
				return err
			}))
			before, err := database.GetAllMessages(ctx, tc.id)
			require.NoError(t, err)
			pinned := before[len(before)-1]
			_, err = database.PinMessage(ctx, tc.id, pinned.ID, new("keep"))
			require.NoError(t, err)

			path := database.Path()
			require.NoError(t, database.Close())
			database, err = archivedb.Wrap(db.OpenIsolated(ctx, path))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			_, fullRebuild, _, err := db.ArchiveResyncState(ctx, path)
			require.NoError(t, err)
			assert.False(t, fullRebuild)
			engine = sync.NewEngine(ctx, database, cfg)
			t.Cleanup(engine.Close)

			check := func() {
				t.Helper()
				after, err := database.GetAllMessages(ctx, tc.id)
				require.NoError(t, err)
				require.Len(t, after, len(fresh))
				contents := map[int]string{}
				for i, m := range after {
					assert.Equal(t, fresh[i].Content, m.Content)
					assert.Equal(t, fresh[i].Ordinal, m.Ordinal)
					contents[m.Ordinal] = m.Content
				}
				session, err := database.GetSession(ctx, tc.id)
				require.NoError(t, err)
				require.NotNil(t, session)
				assert.Equal(t, tc.output, session.TotalOutputTokens)
				var input int
				require.NoError(t, database.Reader().QueryRow(ctx, `
					SELECT (SELECT COALESCE(SUM(token_usage->>'input_tokens' + COALESCE(token_usage->>'cache_read_input_tokens', 0)), 0)
						FROM messages WHERE session_id = ?1 AND token_usage != '' AND model != '') +
					(SELECT COALESCE(SUM(input_tokens + cache_read_input_tokens), 0) FROM usage_events WHERE session_id = ?1)`, tc.id).Scan(&input))
				assert.Equal(t, tc.input, input)
				pins, err := database.ListPinnedMessages(ctx, tc.id, "")
				require.NoError(t, err)
				require.Len(t, pins, 1)
				assert.Equal(t, pinned.Content, contents[pins[0].Ordinal], "a pin stays on its message")
			}
			require.Positive(t, engine.SyncAll(ctx, nil).Synced)
			check()
			require.False(t, engine.ResyncAll(ctx, nil).Aborted)
			check()
		})
	}
}
