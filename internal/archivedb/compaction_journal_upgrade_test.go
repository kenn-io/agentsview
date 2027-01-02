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

// Version 295 adds Kiro latest_summary compact boundaries and Copilot rotated
// journal replay. Both reparse in place while keeping session identities and
// pins intact.
func TestCompactionAndJournalUpgradeReparsesInPlace(t *testing.T) {
	t.Cleanup(coretest.EmptyDataVersionScopesAfterForTest(295))
	for _, tc := range []struct {
		agent parser.AgentType
		files []string
		id    string
		// old turns the stored session into what version 294 stored.
		old string
	}{
		{
			agent: parser.AgentKiro,
			files: []string{"data.sqlite3"},
			id:    "kiro:compacted-session",
			old: `DELETE FROM messages WHERE session_id = 'kiro:compacted-session' AND is_compact_boundary = 1;
			UPDATE messages SET ordinal = ordinal - 1 WHERE session_id = 'kiro:compacted-session';
			UPDATE sessions SET message_count = 2 WHERE id = 'kiro:compacted-session'`,
		},
		{
			agent: parser.AgentCopilot,
			files: []string{
				"session-state/rotated/events.1.jsonl",
				"session-state/rotated/events.jsonl",
			},
			id: "copilot:rotated",
			old: `DELETE FROM messages WHERE session_id = 'copilot:rotated' AND content = 'Before rotation';
			UPDATE messages SET ordinal = ordinal - 1 WHERE session_id = 'copilot:rotated';
			UPDATE sessions SET message_count = 3 WHERE id = 'copilot:rotated'`,
		},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			for _, rel := range tc.files {
				body, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "data-version-corpus", string(tc.agent), rel))
				require.NoError(t, err)
				dbtest.WriteTestFile(t, filepath.Join(root, rel), body)
			}
			cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}}
			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, cfg)
			require.Positive(t, engine.SyncAll(ctx, nil).Synced)
			engine.Close()

			fresh, err := database.GetAllMessages(ctx, tc.id)
			require.NoError(t, err)
			require.NotEmpty(t, fresh)

			require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, tc.old+"; UPDATE sessions SET data_version=294; PRAGMA user_version=294")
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
					assert.Equal(t, fresh[i].IsCompactBoundary, m.IsCompactBoundary)
					contents[m.Ordinal] = m.Content
				}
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
