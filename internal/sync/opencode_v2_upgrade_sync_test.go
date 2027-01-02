package sync_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	syncengine "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/usagefacts"
)

func seedOpenCodeV1ForUpgradeSync(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `
		INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
		INSERT INTO session (id, project_id, title, time_created, time_updated)
			VALUES ('ses_up', 'project-a', 'Upgrade E2E', 1779012001000, 1779012006000);
		INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
			('msg_01_user', 'ses_up', '{"role":"user"}', 1779012001000, 1779012001000),
			('msg_02_asst', 'ses_up', '{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}', 1779012002000, 1779012002000),
			('msg_03_subtask', 'ses_up', '{"role":"user"}', 1779012003000, 1779012003000),
			('msg_04_review', 'ses_up', '{"role":"assistant","parentID":"msg_03_subtask","modelID":"claude-sonnet-4-5","tokens":{"input":200,"output":1000,"cache":{"read":0,"write":0}},"cost":0.065}', 1779012004000, 1779012004000),
			('msg_05_compact', 'ses_up', '{"role":"user"}', 1779012005000, 1779012005000),
			('msg_06_summary', 'ses_up', '{"role":"assistant","parentID":"msg_05_compact","summary":true,"finish":"stop","modelID":"claude-sonnet-4-5","tokens":{"input":500,"output":6000,"cache":{"read":0,"write":0}},"cost":0.40}', 1779012006000, 1779012006000);
		INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
			('prt_01a', 'ses_up', 'msg_01_user', '{"type":"text","text":"Check repo"}', 1779012001000, 1779012001000),
			('prt_01b', 'ses_up', 'msg_01_user', '{"type":"text","text":"Reminder A","synthetic":true}', 1779012001001, 1779012001001),
			('prt_01c', 'ses_up', 'msg_01_user', '{"type":"text","text":"Reminder B","synthetic":true}', 1779012001002, 1779012001002),
			('prt_02a', 'ses_up', 'msg_02_asst', '{"type":"text","text":"Initial answer"}', 1779012002000, 1779012002000),
			('prt_02b', 'ses_up', 'msg_02_asst', '{"type":"step-finish","cost":0.0135}', 1779012002001, 1779012002001),
			('prt_03a', 'ses_up', 'msg_03_subtask', '{"type":"subtask","prompt":"Review the diff","command":"review","agent":"review"}', 1779012003000, 1779012003000),
			('prt_04a', 'ses_up', 'msg_04_review', '{"type":"tool","callID":"call_rev","tool":"task","state":{"status":"completed","input":{"description":"review"},"output":"Looks good"}}', 1779012004000, 1779012004000),
			('prt_04b', 'ses_up', 'msg_04_review', '{"type":"step-finish","cost":0.065}', 1779012004001, 1779012004001),
			('prt_05a', 'ses_up', 'msg_05_compact', '{"type":"compaction","auto":true}', 1779012005000, 1779012005000),
			('prt_06a', 'ses_up', 'msg_06_summary', '{"type":"text","text":"Compacted summary"}', 1779012006000, 1779012006000),
			('prt_06b', 'ses_up', 'msg_06_summary', '{"type":"step-finish","cost":0.40}', 1779012006001, 1779012006001);
	`)
	require.NoError(t, err)
	return conn
}

func upgradeOpenCodeDBToV2(t *testing.T, conn *sql.DB, dropV1 bool) {
	t.Helper()
	ddl := `
		CREATE TABLE session_v2 (
			id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
			directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
			time_idle INTEGER
		);
		INSERT INTO session_v2 VALUES ('ses_up','project-a',NULL,'Upgrade E2E','/workspace/project-a',1779012001000,1779012010000,1779012010000);
		CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
		CREATE TABLE session_message (
			id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
			type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL, data TEXT NOT NULL
		);
		CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
		CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
		CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
		CREATE INDEX session_message_time_created_idx ON session_message(time_created);
		INSERT INTO session_message VALUES
			('msg_01_user','ses_up','user',1,1779012001000,1779012001000,'{"text":"Check repo"}'),
			('msg_01_user_synth','ses_up','synthetic',2,1779012001000,1779012001000,'{"text":"Reminder A\n\nReminder B"}'),
			('msg_02_asst','ses_up','assistant',3,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Initial answer"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}'),
			('msg_05_compact','ses_up','compaction',4,1779012005000,1779012006000,'{"status":"completed","summary":"Compacted summary"}');
	`
	if dropV1 {
		ddl += "DROP TABLE part; DROP TABLE message; DROP TABLE session;"
	}
	_, err := conn.ExecContext(t.Context(), ddl)
	require.NoError(t, err)
}

func TestOpenCodeSyncPreservesV1HistoryAcrossV2Upgrade(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		agent    parser.AgentType
		dbName   string
		idPrefix string
		policy   config.ArchiveContent
	}{
		{name: "opencode_full", agent: parser.AgentOpenCode, dbName: "opencode.db", idPrefix: "opencode:", policy: config.ArchiveContentFull},
		{name: "opencode_usage_only", agent: parser.AgentOpenCode, dbName: "opencode.db", idPrefix: "opencode:", policy: config.ArchiveContentUsage},
		{name: "kilo_full", agent: parser.AgentKilo, dbName: "kilo.db", idPrefix: "kilo:", policy: config.ArchiveContentFull},
		{name: "mimocode_full", agent: parser.AgentMiMoCode, dbName: "mimocode.db", idPrefix: "mimocode:", policy: config.ArchiveContentFull},
		{name: "icodemate_full", agent: parser.AgentIcodemate, dbName: "icodemate.db", idPrefix: "icodemate:", policy: config.ArchiveContentFull},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, tc.dbName)
			srcDB := seedOpenCodeV1ForUpgradeSync(t, dbPath)

			archive := dbtest.OpenTestDB(t)
			if tc.policy != config.ArchiveContentFull {
				archive.SetArchiveContent(tc.policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{tc.agent: {dir}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			// Step 1: Sync v1 archive.
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			sessionID := tc.idPrefix + "ses_up"
			before, err := archive.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			require.NotNil(t, before)
			assert.Equal(t, 7300, before.TotalOutputTokens)
			assert.Equal(t, 6, before.MessageCount)

			// Step 2: Real OpenCode 2 upgrade (v1 tables retained as backups).
			upgradeOpenCodeDBToV2(t, srcDB, false)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			afterUpgrade, err := archive.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			require.NotNil(t, afterUpgrade)
			assert.Equal(t, 7300, afterUpgrade.TotalOutputTokens, "v1 tokens must survive v2 upgrade")
			assert.Equal(t, 6, afterUpgrade.MessageCount)

			// Step 3: Append a new post-upgrade v2 turn, then complete its streaming reply.
			_, err = srcDB.ExecContext(t.Context(), `
				INSERT INTO session_message VALUES
					('msg_07_user','ses_up','user',5,1779012011000,1779012011000,'{"text":"Post-upgrade prompt"}'),
					('msg_08_asst','ses_up','assistant',6,1779012012000,1779012012000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Draft..."}]}');
				UPDATE session_v2 SET time_updated = 1779012012000, time_idle = 1779012012000 WHERE id = 'ses_up';
			`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			_, err = srcDB.ExecContext(t.Context(), `
				UPDATE session_message
				SET time_updated = 1779012013000,
				    data = '{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Completed answer"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012013000}}'
				WHERE id = 'msg_08_asst';
				UPDATE session_v2 SET time_updated = 1779012013000, time_idle = 1779012013000 WHERE id = 'ses_up';
			`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			afterComplete, err := archive.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			assert.Equal(t, 7450, afterComplete.TotalOutputTokens)
			assert.Equal(t, 8, afterComplete.MessageCount)
			if tc.policy == config.ArchiveContentFull {
				msgs, err := archive.GetAllMessages(t.Context(), sessionID)
				require.NoError(t, err)
				require.Len(t, msgs, 8)
				assert.Equal(t, "Completed answer", msgs[7].Content)
			}
		})
	}
}

func TestOpenCodeSyncKeepsArchiveIfLegacyTablesAreDropped(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			srcDB := seedOpenCodeV1ForUpgradeSync(t, dbPath)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			upgradeOpenCodeDBToV2(t, srcDB, true)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			kept, err := archive.GetSessionFull(t.Context(), "opencode:ses_up")
			require.NoError(t, err)
			require.NotNil(t, kept)
			assert.Equal(t, 7300, kept.TotalOutputTokens, "plain archive retention must keep v1 tokens if legacy tables are removed")
			assert.Equal(t, 6, kept.MessageCount)
		})
	}
}

func TestOpenCodeSyncPreservesPre295V1ArchiveWhenLegacyTablesDropped(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			srcDB := seedOpenCodeV1ForUpgradeSync(t, dbPath)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			// Simulate an archive created before DataVersion 295, where
			// source_version was empty while the opencode-child:v1 digest
			// recorded the legacy v1 part count.
			require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(),
					`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_up'`,
				)
				return err
			}))

			upgradeOpenCodeDBToV2(t, srcDB, true)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			kept, err := archive.GetSessionFull(t.Context(), "opencode:ses_up")
			require.NoError(t, err)
			require.NotNil(t, kept)
			assert.Equal(t, 7300, kept.TotalOutputTokens)
			assert.Equal(t, 6, kept.MessageCount)
		})
	}
}

func TestOpenCodeUsageOnlyPreservesUnansweredReviewPromptCounts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "opencode.db")
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `
		INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
		INSERT INTO session (id, project_id, title, time_created, time_updated)
			VALUES ('ses_rev', 'project-a', 'Review count', 1779012001000, 1779012003000);
		INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
			('msg_01_user', 'ses_rev', '{"role":"user"}', 1779012001000, 1779012001000),
			('msg_02_asst', 'ses_rev', '{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}', 1779012002000, 1779012002000),
			('msg_03_subtask', 'ses_rev', '{"role":"user"}', 1779012003000, 1779012003000);
		INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
			('prt_01a', 'ses_rev', 'msg_01_user', '{"type":"text","text":"Check repo"}', 1779012001000, 1779012001000),
			('prt_02a', 'ses_rev', 'msg_02_asst', '{"type":"text","text":"Initial answer"}', 1779012002000, 1779012002000),
			('prt_02b', 'ses_rev', 'msg_02_asst', '{"type":"step-finish","cost":0.0135}', 1779012002001, 1779012002001),
			('prt_03a', 'ses_rev', 'msg_03_subtask', '{"type":"subtask","prompt":"Review the diff","command":"review","agent":"review"}', 1779012003000, 1779012003000);
	`)
	require.NoError(t, err)

	archive := dbtest.OpenTestDB(t)
	archive.SetArchiveContent(config.ArchiveContentUsage)
	engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	before, err := archive.GetSessionFull(t.Context(), "opencode:ses_rev")
	require.NoError(t, err)
	require.NotNil(t, before)
	assert.Equal(t, 3, before.MessageCount)
	assert.Equal(t, 2, before.UserMessageCount)

	// Upgrade to pure v2 (v1 tables dropped); OpenCode v1-migration omits the
	// unanswered /review subtask turn while keeping msg_01_user and msg_02_asst.
	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE session_v2 (
			id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
			directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
			time_idle INTEGER
		);
		INSERT INTO session_v2 VALUES ('ses_rev','project-a',NULL,'Review count','/workspace/project-a',1779012001000,1779012005000,1779012005000);
		CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
		CREATE TABLE session_message (
			id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
			type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL, data TEXT NOT NULL
		);
		CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
		CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
		CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
		CREATE INDEX session_message_time_created_idx ON session_message(time_created);
		INSERT INTO session_message VALUES
			('msg_01_user','ses_rev','user',1,1779012001000,1779012001000,'{"text":"Check repo"}'),
			('msg_02_asst','ses_rev','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Initial answer"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}');
		DROP TABLE part; DROP TABLE message; DROP TABLE session;
	`)
	require.NoError(t, err)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	after, err := archive.GetSessionFull(t.Context(), "opencode:ses_rev")
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, 3, after.MessageCount, "usage-only archive must keep unanswered /review in message_count")
	assert.Equal(t, 2, after.UserMessageCount, "usage-only archive must keep unanswered /review in user_message_count")
	assert.Equal(t, 300, after.TotalOutputTokens)

	// Also verify a usage-only session with zero assistant rows (prompt +
	// unanswered /review) where prior.Messages is empty in the archive.
	t.Run("zero_assistant_rows", func(t *testing.T) {
		t.Parallel()
		dir2 := t.TempDir()
		dbPath2 := filepath.Join(dir2, "opencode.db")
		conn2, err := sql.Open("sqlite3", dbPath2)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn2.Close() })
		_, err = conn2.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
		require.NoError(t, err)
		_, err = conn2.ExecContext(t.Context(), `
			INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
			INSERT INTO session (id, project_id, title, time_created, time_updated)
				VALUES ('ses_rev_only', 'project-a', 'Review only', 1779012001000, 1779012002000);
			INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
				('msg_01_user', 'ses_rev_only', '{"role":"user"}', 1779012001000, 1779012001000),
				('msg_02_subtask', 'ses_rev_only', '{"role":"user"}', 1779012002000, 1779012002000);
			INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
				('prt_01a', 'ses_rev_only', 'msg_01_user', '{"type":"text","text":"Check repo"}', 1779012001000, 1779012001000),
				('prt_02a', 'ses_rev_only', 'msg_02_subtask', '{"type":"subtask","prompt":"Review the diff","command":"review","agent":"review"}', 1779012002000, 1779012002000);
		`)
		require.NoError(t, err)

		archive2 := dbtest.OpenTestDB(t)
		archive2.SetArchiveContent(config.ArchiveContentUsage)
		engine2 := syncengine.NewEngine(t.Context(), archive2, syncengine.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir2}},
			Machine:   "local",
		})
		t.Cleanup(engine2.Close)

		require.Equal(t, 1, engine2.SyncAll(t.Context(), nil).Synced)
		_, err = conn2.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_rev_only','project-a',NULL,'Review only','/workspace/project-a',1779012001000,1779012005000,1779012005000);
			CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
			INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
			CREATE TABLE session_message (
				id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
				type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
				time_updated INTEGER NOT NULL, data TEXT NOT NULL
			);
			CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
			CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
			CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
			CREATE INDEX session_message_time_created_idx ON session_message(time_created);
			INSERT INTO session_message VALUES
				('msg_01_user','ses_rev_only','user',1,1779012001000,1779012001000,'{"text":"Check repo"}');
			DROP TABLE part; DROP TABLE message; DROP TABLE session;
		`)
		require.NoError(t, err)
		require.Zero(t, engine2.SyncAll(t.Context(), nil).Failed)

		kept, err := archive2.GetSessionFull(t.Context(), "opencode:ses_rev_only")
		require.NoError(t, err)
		require.NotNil(t, kept)
		assert.Equal(t, 2, kept.MessageCount)
		assert.Equal(t, 2, kept.UserMessageCount)
	})
}

func TestOpenCodeFullArchiveAcceptsAppendsAfterDroppingLegacyTables(t *testing.T) {
	t.Parallel()

	t.Run("completed_v2_compaction_usage_and_boundary_share_id", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "opencode.db")
		conn, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
		require.NoError(t, err)
		_, err = conn.ExecContext(t.Context(), `
			INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
			INSERT INTO session (id, project_id, title, time_created, time_updated)
				VALUES ('ses_cmp', 'project-a', 'Compaction append', 1779012001000, 1779012002000);
			INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
				('msg_01_user', 'ses_cmp', '{"role":"user"}', 1779012001000, 1779012001000),
				('msg_02_asst', 'ses_cmp', '{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}', 1779012002000, 1779012002000);
			INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
				('prt_01a', 'ses_cmp', 'msg_01_user', '{"type":"text","text":"Check repo"}', 1779012001000, 1779012001000),
				('prt_02a', 'ses_cmp', 'msg_02_asst', '{"type":"text","text":"Initial answer"}', 1779012002000, 1779012002000),
				('prt_02b', 'ses_cmp', 'msg_02_asst', '{"type":"step-finish","cost":0.0135}', 1779012002001, 1779012002001);
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_cmp','project-a',NULL,'Compaction append','/workspace/project-a',1779012001000,1779012005000,1779012005000);
			CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
			INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
			CREATE TABLE session_message (
				id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
				type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
				time_updated INTEGER NOT NULL, data TEXT NOT NULL
			);
			CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
			CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
			CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
			CREATE INDEX session_message_time_created_idx ON session_message(time_created);
			INSERT INTO session_message VALUES
				('msg_01_user','ses_cmp','user',1,1779012001000,1779012001000,'{"text":"Check repo"}'),
				('msg_02_asst','ses_cmp','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Initial answer"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135,"time":{"streamed":1779012002000}}'),
				('msg_03_compact','ses_cmp','compaction',3,1779012004000,1779012005000,'{"status":"completed","summary":"Compacted summary","model":{"id":"claude-sonnet-4-5"},"tokens":{"input":200,"output":400,"cache":{"read":0,"write":0}},"cost":0.02}');
		`)
		require.NoError(t, err)

		archive := dbtest.OpenTestDB(t)
		engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
		before, err := archive.GetSessionFull(t.Context(), "opencode:ses_cmp")
		require.NoError(t, err)
		require.NotNil(t, before)
		assert.Equal(t, 4, before.MessageCount)
		assert.Equal(t, 700, before.TotalOutputTokens)

		// Drop legacy tables and append a new v2 turn.
		_, err = conn.ExecContext(t.Context(), `
			DROP TABLE part; DROP TABLE message; DROP TABLE session;
			INSERT INTO session_message VALUES
				('msg_04_user','ses_cmp','user',4,1779012006000,1779012006000,'{"text":"Follow-up prompt"}'),
				('msg_05_asst','ses_cmp','assistant',5,1779012007000,1779012007000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Follow-up answer"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012007000}}');
			UPDATE session_v2 SET time_updated = 1779012007000, time_idle = 1779012007000 WHERE id = 'ses_cmp';
		`)
		require.NoError(t, err)
		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

		after, err := archive.GetSessionFull(t.Context(), "opencode:ses_cmp")
		require.NoError(t, err)
		require.NotNil(t, after)
		assert.Equal(t, 6, after.MessageCount)
		assert.Equal(t, 850, after.TotalOutputTokens)
		msgs, err := archive.GetAllMessages(t.Context(), "opencode:ses_cmp")
		require.NoError(t, err)
		require.Len(t, msgs, 6)
		assert.Equal(t, "Follow-up answer", msgs[5].Content)
	})

	t.Run("migrated_synthetic_reminder_new_id", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "opencode.db")
		conn, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
		require.NoError(t, err)
		_, err = conn.ExecContext(t.Context(), `
			INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
			INSERT INTO session (id, project_id, title, time_created, time_updated)
				VALUES ('ses_syn', 'project-a', 'Synthetic append', 1779012001000, 1779012002000);
			INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
				('msg_01_user', 'ses_syn', '{"role":"user"}', 1779012001000, 1779012001000),
				('msg_02_asst', 'ses_syn', '{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}', 1779012002000, 1779012002000);
			INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
				('prt_01a', 'ses_syn', 'msg_01_user', '{"type":"text","text":"Check repo"}', 1779012001000, 1779012001000),
				('prt_01b', 'ses_syn', 'msg_01_user', '{"type":"text","text":"System reminder","synthetic":true}', 1779012001001, 1779012001001),
				('prt_02a', 'ses_syn', 'msg_02_asst', '{"type":"text","text":"Initial answer"}', 1779012002000, 1779012002000),
				('prt_02b', 'ses_syn', 'msg_02_asst', '{"type":"step-finish","cost":0.0135}', 1779012002001, 1779012002001);
		`)
		require.NoError(t, err)

		archive := dbtest.OpenTestDB(t)
		engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
		before, err := archive.GetSessionFull(t.Context(), "opencode:ses_syn")
		require.NoError(t, err)
		require.NotNil(t, before)
		assert.Equal(t, 3, before.MessageCount)
		assert.Equal(t, 300, before.TotalOutputTokens)

		// Upgrade to pure v2 (drop legacy tables), where the migrated synthetic
		// reminder has a new source ID, and append a new v2 turn.
		_, err = conn.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_syn','project-a',NULL,'Synthetic append','/workspace/project-a',1779012001000,1779012007000,1779012007000);
			CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
			INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
			CREATE TABLE session_message (
				id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
				type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
				time_updated INTEGER NOT NULL, data TEXT NOT NULL
			);
			CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
			CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
			CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
			CREATE INDEX session_message_time_created_idx ON session_message(time_created);
			INSERT INTO session_message VALUES
				('msg_01_user','ses_syn','user',1,1779012001000,1779012001000,'{"text":"Check repo"}'),
				('msg_01_synth_new','ses_syn','synthetic',2,1779012001000,1779012001000,'{"text":"System reminder"}'),
				('msg_02_asst','ses_syn','assistant',3,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Initial answer"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135,"time":{"streamed":1779012002000}}'),
				('msg_03_user','ses_syn','user',4,1779012006000,1779012006000,'{"text":"Follow-up prompt"}'),
				('msg_04_asst','ses_syn','assistant',5,1779012007000,1779012007000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"After migration"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012007000}}');
			DROP TABLE part; DROP TABLE message; DROP TABLE session;
		`)
		require.NoError(t, err)
		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

		after, err := archive.GetSessionFull(t.Context(), "opencode:ses_syn")
		require.NoError(t, err)
		require.NotNil(t, after)
		assert.Equal(t, 5, after.MessageCount)
		assert.Equal(t, 450, after.TotalOutputTokens)
		msgs, err := archive.GetAllMessages(t.Context(), "opencode:ses_syn")
		require.NoError(t, err)
		require.Len(t, msgs, 5)
		assert.Equal(t, "After migration", msgs[4].Content)
	})

	t.Run("lossless_attachment_relocation_and_zero_cost_reply_allow_subsequent_appends", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "opencode.db")
		conn, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
		require.NoError(t, err)
		_, err = conn.ExecContext(t.Context(), `
			INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
			INSERT INTO session (id, project_id, title, time_created, time_updated)
				VALUES ('ses_att', 'project-a', 'Attachment append', 1779012001000, 1779012002000);
			INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
				('msg_01_user', 'ses_att', '{"role":"user"}', 1779012001000, 1779012001000),
				('msg_02_asst', 'ses_att', '{"role":"assistant","parentID":"msg_01_user","modelID":"gpt-5.3-codex","tokens":{"input":100,"output":200,"cache":{"read":0,"write":0}},"cost":0}', 1779012002000, 1779012002000);
			INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
				('prt_01a', 'ses_att', 'msg_01_user', '{"type":"text","text":"Check notes"}', 1779012001000, 1779012001000),
				('prt_01b', 'ses_att', 'msg_01_user', '{"type":"file","filename":"notes.txt","mime":"text/plain","url":"data:text/plain;base64,SGVsbG8gd29ybGQ="}', 1779012001001, 1779012001001),
				('prt_01c', 'ses_att', 'msg_01_user', '{"type":"text","text":"Hello world","synthetic":true}', 1779012001002, 1779012001002),
				('prt_02a', 'ses_att', 'msg_02_asst', '{"type":"text","text":"Reviewed notes"}', 1779012002000, 1779012002000),
				('prt_02b', 'ses_att', 'msg_02_asst', '{"type":"step-finish","cost":0}', 1779012002001, 1779012002001);
		`)
		require.NoError(t, err)

		archive := dbtest.OpenTestDB(t)
		engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

		// Upgrade to pure v2 (drop legacy tables): attachment label relocates into :attached,
		// synthetic part splits to a new ID, and migrated $0 reply lacks time.streamed.
		_, err = conn.ExecContext(t.Context(), `
			CREATE TABLE session_v2 (
				id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
				directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
				time_idle INTEGER
			);
			INSERT INTO session_v2 VALUES ('ses_att','project-a',NULL,'Attachment append','/workspace/project-a',1779012001000,1779012005000,1779012005000);
			CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
			INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
			CREATE TABLE session_message (
				id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
				type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
				time_updated INTEGER NOT NULL, data TEXT NOT NULL
			);
			CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
			CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
			CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
			CREATE INDEX session_message_time_created_idx ON session_message(time_created);
			INSERT INTO session_message VALUES
				('msg_01_user','ses_att','user',1,1779012001000,1779012001000,'{"text":"Check notes","files":[{"name":"notes.txt","mime":"text/plain","data":"SGVsbG8gd29ybGQ="}]}'),
				('msg_01_synth','ses_att','synthetic',2,1779012001000,1779012001000,'{"text":"Hello world"}'),
				('msg_02_asst','ses_att','assistant',3,1779012002000,1779012002000,'{"model":{"id":"gpt-5.3-codex"},"content":[{"type":"text","text":"Reviewed notes"}],"tokens":{"input":100,"output":200,"cache":{"read":0,"write":0}},"cost":0}'),
				('msg_03_user','ses_att','user',4,1779012004000,1779012004000,'{"text":"First append"}'),
				('msg_04_asst','ses_att','assistant',5,1779012005000,1779012005000,'{"model":{"id":"gpt-5.3-codex"},"content":[{"type":"text","text":"First reply"}],"tokens":{"input":40,"output":80,"cache":{"read":0,"write":0}},"cost":0,"time":{"streamed":1779012005000}}');
			DROP TABLE part; DROP TABLE message; DROP TABLE session;
		`)
		require.NoError(t, err)
		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

		afterFirst, err := archive.GetSessionFull(t.Context(), "opencode:ses_att")
		require.NoError(t, err)
		assert.Equal(t, 280, afterFirst.TotalOutputTokens)

		// Second successive append must also sync cleanly.
		_, err = conn.ExecContext(t.Context(), `
			INSERT INTO session_message VALUES
				('msg_05_user','ses_att','user',6,1779012006000,1779012006000,'{"text":"Second append"}'),
				('msg_06_asst','ses_att','assistant',7,1779012007000,1779012007000,'{"model":{"id":"gpt-5.3-codex"},"content":[{"type":"text","text":"Second reply"}],"tokens":{"input":50,"output":90,"cache":{"read":0,"write":0}},"cost":0,"time":{"streamed":1779012007000}}');
			UPDATE session_v2 SET time_updated = 1779012007000, time_idle = 1779012007000 WHERE id = 'ses_att';
		`)
		require.NoError(t, err)
		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

		afterSecond, err := archive.GetSessionFull(t.Context(), "opencode:ses_att")
		require.NoError(t, err)
		assert.Equal(t, 370, afterSecond.TotalOutputTokens)
		msgs, err := archive.GetAllMessages(t.Context(), "opencode:ses_att")
		require.NoError(t, err)
		assert.Equal(t, "Second reply", msgs[len(msgs)-1].Content)
	})
}

func TestOpenCodeFullArchivePreservesUnansweredReviewAcrossLaterAppend(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "opencode.db")
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `
		INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
		INSERT INTO session (id, project_id, title, time_created, time_updated)
			VALUES ('ses_rev_keep', 'project-a', 'Keep review', 1779012001000, 1779012003000);
		INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
			('msg_01_user', 'ses_rev_keep', '{"role":"user"}', 1779012001000, 1779012001000),
			('msg_02_asst', 'ses_rev_keep', '{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}', 1779012002000, 1779012002000),
			('msg_03_subtask', 'ses_rev_keep', '{"role":"user"}', 1779012003000, 1779012003000);
		INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
			('prt_01a', 'ses_rev_keep', 'msg_01_user', '{"type":"text","text":"Check repo"}', 1779012001000, 1779012001000),
			('prt_02a', 'ses_rev_keep', 'msg_02_asst', '{"type":"text","text":"Initial answer"}', 1779012002000, 1779012002000),
			('prt_02b', 'ses_rev_keep', 'msg_02_asst', '{"type":"step-finish","cost":0.0135}', 1779012002001, 1779012002001),
			('prt_03a', 'ses_rev_keep', 'msg_03_subtask', '{"type":"subtask","prompt":"Review the diff","command":"review","agent":"review"}', 1779012003000, 1779012003000);
	`)
	require.NoError(t, err)

	archive := dbtest.OpenTestDB(t)
	engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	// Upgrade to pure v2 without /review, then append a longer unrelated prompt at ordinal 2.
	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE session_v2 (
			id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
			directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
			time_idle INTEGER
		);
		INSERT INTO session_v2 VALUES ('ses_rev_keep','project-a',NULL,'Keep review','/workspace/project-a',1779012001000,1779012007000,1779012007000);
		CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
		CREATE TABLE session_message (
			id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
			type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL, data TEXT NOT NULL
		);
		CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
		CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
		CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
		CREATE INDEX session_message_time_created_idx ON session_message(time_created);
		INSERT INTO session_message VALUES
			('msg_01_user','ses_rev_keep','user',1,1779012001000,1779012001000,'{"text":"Check repo"}'),
			('msg_02_asst','ses_rev_keep','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Initial answer"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}'),
			('msg_04_user','ses_rev_keep','user',3,1779012006000,1779012006000,'{"text":"A much longer unrelated follow-up prompt that must not overwrite the archived review turn"}'),
			('msg_05_asst','ses_rev_keep','assistant',4,1779012007000,1779012007000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Later reply"}],"tokens":{"input":50,"output":120,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012007000}}');
		DROP TABLE part; DROP TABLE message; DROP TABLE session;
	`)
	require.NoError(t, err)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	msgs, err := archive.GetAllMessages(t.Context(), "opencode:ses_rev_keep")
	require.NoError(t, err)
	require.Len(t, msgs, 5)
	assert.Equal(t, "/review\nReview the diff", msgs[2].Content)
	assert.Equal(t, "Later reply", msgs[4].Content)
	kept, err := archive.GetSessionFull(t.Context(), "opencode:ses_rev_keep")
	require.NoError(t, err)
	require.NotNil(t, kept)
	assert.Equal(t, 420, kept.TotalOutputTokens)
}

func TestOpenCodeMixedCLIAndAPIMigrationPreservesAPIExchange(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			// 1.18.25 database: session table + CLI exchange in message/part (300 tokens)
			// + /api/session exchange written directly to session_message (150 tokens).
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_mix', 'project-a', 'Mixed CLI API', 1779012001000, 1779012004000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_cli_u', 'ses_mix', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
					('msg_02_cli_a', 'ses_mix', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012002000}}', 1779012002000, 1779012002000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_mix', 'msg_01_cli_u', '{"type":"text","text":"CLI prompt"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_mix', 'msg_02_cli_a', '{"type":"text","text":"CLI reply"}', 1779012002000, 1779012002000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
				INSERT INTO session_message VALUES
					('msg_03_api_u','ses_mix','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
					('msg_04_api_a','ses_mix','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			before, err := archive.GetSessionFull(t.Context(), "opencode:ses_mix")
			require.NoError(t, err)
			require.NotNil(t, before)
			assert.Equal(t, 450, before.TotalOutputTokens)

			// Simulate OpenCode's loose_psylocke + v1-migration:
			// session_message is recreated for session_v2, dropping /api/session rows
			// because message rows exist for ses_mix, while retaining message/part tables.
			_, err = conn.ExecContext(t.Context(), `
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				INSERT INTO session_v2 VALUES ('ses_mix','project-a',NULL,'Mixed CLI API','/workspace/project-a',1779012001000,1779012005000,1779012005000);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				DROP TABLE session_message;
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
				INSERT INTO session_message VALUES
					('msg_01_cli_u','ses_mix','user',1,1779012001000,1779012001000,'{"text":"CLI prompt"}'),
					('msg_02_cli_a','ses_mix','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}');
			`)
			require.NoError(t, err)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_mix")
			require.NoError(t, err)
			require.NotNil(t, after)
			assert.Equal(t, 450, after.TotalOutputTokens)
			assert.Equal(t, 4, after.MessageCount)

			// Appending a 50-token exchange after migration must merge into the
			// archive rather than freezing at 4 messages / 450 tokens.
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO session_message VALUES
					('msg_05_user','ses_mix','user',3,1779012006000,1779012006000,'{"text":"Post-migration prompt"}'),
					('msg_06_asst','ses_mix','assistant',4,1779012007000,1779012007000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Post-migration reply"}],"tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}},"cost":0.003,"time":{"streamed":1779012007000}}');
				UPDATE session_v2 SET time_updated = 1779012007000, time_idle = 1779012007000 WHERE id = 'ses_mix';
			`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			afterAppend1, err := archive.GetSessionFull(t.Context(), "opencode:ses_mix")
			require.NoError(t, err)
			require.NotNil(t, afterAppend1)
			assert.Equal(t, 500, afterAppend1.TotalOutputTokens)
			assert.Equal(t, 6, afterAppend1.MessageCount)
			assert.Equal(t, 3, afterAppend1.UserMessageCount)

			// A second successive append must keep the rescued API exchange and
			// include the new turn too.
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO session_message VALUES
					('msg_07_user','ses_mix','user',5,1779012008000,1779012008000,'{"text":"Second prompt"}'),
					('msg_08_asst','ses_mix','assistant',6,1779012009000,1779012009000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Second reply"}],"tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}},"cost":0.001,"time":{"streamed":1779012009000}}');
				UPDATE session_v2 SET time_updated = 1779012009000, time_idle = 1779012009000 WHERE id = 'ses_mix';
			`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			afterAppend2, err := archive.GetSessionFull(t.Context(), "opencode:ses_mix")
			require.NoError(t, err)
			require.NotNil(t, afterAppend2)
			assert.Equal(t, 525, afterAppend2.TotalOutputTokens)
			assert.Equal(t, 8, afterAppend2.MessageCount)
			assert.Equal(t, 4, afterAppend2.UserMessageCount)
			if policy == config.ArchiveContentFull {
				msgs, err := archive.GetAllMessages(t.Context(), "opencode:ses_mix")
				require.NoError(t, err)
				require.Len(t, msgs, 8)
				assert.Equal(t, "API reply", msgs[3].Content)
				assert.Equal(t, "Post-migration reply", msgs[5].Content)
				assert.Equal(t, "Second reply", msgs[7].Content)
			}
		})
	}
}

func TestOpenCodeMixedMigrationBeforeSessionV2CopyPreservesPre295Archive(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_mid_mig', 'project-a', 'Mid migration', 1779012001000, 1779012004000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_cli_u', 'ses_mid_mig', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
					('msg_02_cli_a', 'ses_mid_mig', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012002000}}', 1779012002000, 1779012002000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_mid_mig', 'msg_01_cli_u', '{"type":"text","text":"CLI prompt"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_mid_mig', 'msg_02_cli_a', '{"type":"text","text":"CLI reply"}', 1779012002000, 1779012002000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
				INSERT INTO session_message VALUES
					('msg_03_api_u','ses_mid_mig','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
					('msg_04_api_a','ses_mid_mig','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			// Simulate a pre-295 archive (empty source_version, opencode-v2: file_hash).
			require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(),
					`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_mid_mig'`,
				)
				return err
			}))

			// Mid loose_psylocke: session_v2 table created and /api/session rows
			// deleted from session_message BEFORE the session row is copied from
			// session into session_v2. OpenCode's migration never updates the
			// legacy session row's time_updated.
			_, err = conn.ExecContext(t.Context(), `
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				DELETE FROM session_message WHERE session_id = 'ses_mid_mig';
			`)
			require.NoError(t, err)
			t1 := time.Now().Add(time.Second)
			require.NoError(t, os.Chtimes(dbPath, t1, t1))
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_mid_mig")
			require.NoError(t, err)
			require.NotNil(t, after)
			assert.Equal(t, 450, after.TotalOutputTokens)
			assert.Equal(t, 4, after.MessageCount)
		})
	}
}

func TestOpenCodeSyncPreservesArchiveWhenLegacyMessageJSONCorrupted(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			srcDB := seedOpenCodeV1ForUpgradeSync(t, dbPath)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			upgradeOpenCodeDBToV2(t, srcDB, false)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			// Corrupt retained legacy message JSON so legacy decoding drops the
			// review and compaction rows; archive protection must retain 7,300 tokens.
			_, err := srcDB.ExecContext(t.Context(), `
				UPDATE message SET data = '{corrupt' WHERE id IN ('msg_04_review', 'msg_06_summary');
				UPDATE session_v2 SET time_updated = 1779012015000, time_idle = 1779012015000 WHERE id = 'ses_up';
			`)
			require.NoError(t, err)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			kept, err := archive.GetSessionFull(t.Context(), "opencode:ses_up")
			require.NoError(t, err)
			require.NotNil(t, kept)
			assert.Equal(t, 7300, kept.TotalOutputTokens)
			assert.Equal(t, 6, kept.MessageCount)
		})
	}
}

func TestOpenCodeFullRevertOnSessionV2AcceptsReplacementAndAppend(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "opencode.db")
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `
		INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
		INSERT INTO session (id, project_id, title, time_created, time_updated)
			VALUES ('ses_full_rev', 'project-a', 'Full revert', 1779012001000, 1779012002000);
		INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
			('msg_01_user', 'ses_full_rev', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
			('msg_02_asst', 'ses_full_rev', '{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012002000}}', 1779012002000, 1779012002000);
		INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
			('prt_01a', 'ses_full_rev', 'msg_01_user', '{"type":"text","text":"Original prompt"}', 1779012001000, 1779012001000),
			('prt_02a', 'ses_full_rev', 'msg_02_asst', '{"type":"text","text":"Original answer"}', 1779012002000, 1779012002000);
		CREATE TABLE session_v2 (
			id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
			directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
			time_idle INTEGER
		);
		INSERT INTO session_v2 VALUES ('ses_full_rev','project-a',NULL,'Full revert','/workspace/project-a',1779012001000,1779012002000,1779012002000);
		CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
		CREATE TABLE session_message (
			id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
			type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL, data TEXT NOT NULL
		);
		CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
		CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
		CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
		CREATE INDEX session_message_time_created_idx ON session_message(time_created);
		INSERT INTO session_message VALUES
			('msg_01_user','ses_full_rev','user',1,1779012001000,1779012001000,'{"text":"Original prompt"}'),
			('msg_02_asst','ses_full_rev','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Original answer"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}');
	`)
	require.NoError(t, err)

	archive := dbtest.OpenTestDB(t)
	engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	// Full revert: delete ALL migrated v1 rows from session_message and start a replacement conversation.
	_, err = conn.ExecContext(t.Context(), `
		DELETE FROM session_message WHERE session_id = 'ses_full_rev';
		INSERT INTO session_message VALUES
			('msg_03_user','ses_full_rev','user',1,1779012005000,1779012005000,'{"text":"Replacement prompt"}'),
			('msg_04_asst','ses_full_rev','assistant',2,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement answer"}],"tokens":{"input":50,"output":120,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012006000}}');
		UPDATE session_v2 SET time_updated = 1779012006000, time_idle = 1779012006000 WHERE id = 'ses_full_rev';
	`)
	require.NoError(t, err)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	msgs, err := archive.GetAllMessages(t.Context(), "opencode:ses_full_rev")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, "Replacement prompt", msgs[0].Content)
	assert.Equal(t, "Replacement answer", msgs[1].Content)

	// Subsequent append after the full revert must also sync cleanly.
	_, err = conn.ExecContext(t.Context(), `
		INSERT INTO session_message VALUES
			('msg_05_user','ses_full_rev','user',3,1779012007000,1779012007000,'{"text":"Follow-up prompt"}'),
			('msg_06_asst','ses_full_rev','assistant',4,1779012008000,1779012008000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Follow-up answer"}],"tokens":{"input":40,"output":80,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012008000}}');
		UPDATE session_v2 SET time_updated = 1779012008000, time_idle = 1779012008000 WHERE id = 'ses_full_rev';
	`)
	require.NoError(t, err)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	msgs, err = archive.GetAllMessages(t.Context(), "opencode:ses_full_rev")
	require.NoError(t, err)
	require.Len(t, msgs, 4)
	assert.Equal(t, "Follow-up answer", msgs[3].Content)
}

func TestOpenCodeMixedArchiveStreamingCompletionSeparatelySyncedPromptAndRevert(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_mix_stream', 'project-a', 'Mixed stream', 1779012001000, 1779012004000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_cli_u', 'ses_mix_stream', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
					('msg_02_cli_a', 'ses_mix_stream', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012002000}}', 1779012002000, 1779012002000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_mix_stream', 'msg_01_cli_u', '{"type":"text","text":"CLI prompt"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_mix_stream', 'msg_02_cli_a', '{"type":"text","text":"CLI reply"}', 1779012002000, 1779012002000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
				INSERT INTO session_message VALUES
					('msg_03_api_u','ses_mix_stream','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
					('msg_04_api_a','ses_mix_stream','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			// Run loose_psylocke into session_v2, dropping /api/session rows.
			_, err = conn.ExecContext(t.Context(), `
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				INSERT INTO session_v2 VALUES ('ses_mix_stream','project-a',NULL,'Mixed stream','/workspace/project-a',1779012001000,1779012005000,1779012005000);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				DROP TABLE session_message;
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
				INSERT INTO session_message VALUES
					('msg_01_cli_u','ses_mix_stream','user',1,1779012001000,1779012001000,'{"text":"CLI prompt"}'),
					('msg_02_cli_a','ses_mix_stream','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}');
			`)
			require.NoError(t, err)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			// Step 1: Sync prompt alone first, then streaming draft, then completion under existing ID.
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO session_message VALUES
					('msg_05_user','ses_mix_stream','user',3,1779012006000,1779012006000,'{"text":"Streamed prompt"}');
				UPDATE session_v2 SET time_updated = 1779012006000, time_idle = 1779012006000 WHERE id = 'ses_mix_stream';
			`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO session_message VALUES
					('msg_06_asst','ses_mix_stream','assistant',4,1779012007000,1779012007000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Draft..."}]}');
				UPDATE session_v2 SET time_updated = 1779012007000, time_idle = 1779012007000 WHERE id = 'ses_mix_stream';
			`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			_, err = conn.ExecContext(t.Context(), `
				UPDATE session_message
				SET time_updated = 1779012008000,
				    data = '{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Final streamed reply"}],"tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}},"cost":0.003,"time":{"streamed":1779012008000}}'
				WHERE id = 'msg_06_asst';
				UPDATE session_v2 SET time_updated = 1779012008000, time_idle = 1779012008000 WHERE id = 'ses_mix_stream';
			`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			afterComplete, err := archive.GetSessionFull(t.Context(), "opencode:ses_mix_stream")
			require.NoError(t, err)
			assert.Equal(t, 500, afterComplete.TotalOutputTokens)
			assert.Equal(t, 6, afterComplete.MessageCount)
			assert.Equal(t, 3, afterComplete.UserMessageCount)
			if policy == config.ArchiveContentFull {
				msgs, err := archive.GetAllMessages(t.Context(), "opencode:ses_mix_stream")
				require.NoError(t, err)
				require.Len(t, msgs, 6)
				assert.Equal(t, "Final streamed reply", msgs[5].Content)
			}

			// Step 2: Append a 25-token turn (525 total), then commit a revert dropping the 50-token turn -> 475.
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO session_message VALUES
					('msg_07_user','ses_mix_stream','user',5,1779012009000,1779012009000,'{"text":"Extra prompt"}'),
					('msg_08_asst','ses_mix_stream','assistant',6,1779012010000,1779012010000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Extra reply"}],"tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}},"cost":0.001,"time":{"streamed":1779012010000}}');
				UPDATE session_v2 SET time_updated = 1779012010000, time_idle = 1779012010000 WHERE id = 'ses_mix_stream';
			`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			_, err = conn.ExecContext(t.Context(), `
				DELETE FROM session_message WHERE id IN ('msg_05_user','msg_06_asst','msg_07_user','msg_08_asst');
				INSERT INTO session_message VALUES
					('msg_09_user','ses_mix_stream','user',3,1779012011000,1779012011000,'{"text":"Replacement prompt"}'),
					('msg_10_asst','ses_mix_stream','assistant',4,1779012012000,1779012012000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}},"cost":0.001,"time":{"streamed":1779012012000}}');
				UPDATE session_v2 SET time_updated = 1779012012000, time_idle = 1779012012000 WHERE id = 'ses_mix_stream';
			`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			afterRevert, err := archive.GetSessionFull(t.Context(), "opencode:ses_mix_stream")
			require.NoError(t, err)
			assert.Equal(t, 475, afterRevert.TotalOutputTokens)
			assert.Equal(t, 6, afterRevert.MessageCount)
			assert.Equal(t, 3, afterRevert.UserMessageCount)
		})
	}
}

func TestOpenCodeCorruptFinalReviewPartAndRecoverablePartProvenance(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run("corrupt_final_review_task_part/"+string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			// Final /review turn sits AFTER the last v2 row (msg_05_compact) and carries
			// valid SessionV1 assistant fields so corrupting its task part would falsely
			// look like a committed revert unless corruption accounting runs first.
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_up', 'project-a', 'Trailing review corrupt', 1779012001000, 1779012008000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_user', 'ses_up', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
					('msg_02_asst', 'ses_up', '{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0.0135,"time":{"created":1779012002000}}', 1779012002000, 1779012002000),
					('msg_05_compact', 'ses_up', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012003000}}', 1779012003000, 1779012003000),
					('msg_06_summary', 'ses_up', '{"role":"assistant","parentID":"msg_05_compact","summary":true,"finish":"stop","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":500,"output":6000,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0.40,"time":{"created":1779012004000,"completed":1779012004000}}', 1779012004000, 1779012004000),
					('msg_03_subtask', 'ses_up', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012007000}}', 1779012007000, 1779012007000),
					('msg_04_review', 'ses_up', '{"role":"assistant","parentID":"msg_03_subtask","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":200,"output":1000,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0.065,"time":{"created":1779012008000}}', 1779012008000, 1779012008000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_up', 'msg_01_user', '{"type":"text","text":"Check repo"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_up', 'msg_02_asst', '{"type":"text","text":"Initial answer"}', 1779012002000, 1779012002000),
					('prt_02b', 'ses_up', 'msg_02_asst', '{"type":"step-finish","cost":0.0135}', 1779012002001, 1779012002001),
					('prt_05a', 'ses_up', 'msg_05_compact', '{"type":"compaction","auto":true}', 1779012003000, 1779012003000),
					('prt_06a', 'ses_up', 'msg_06_summary', '{"type":"text","text":"Compacted summary"}', 1779012004000, 1779012004000),
					('prt_06b', 'ses_up', 'msg_06_summary', '{"type":"step-finish","cost":0.40}', 1779012004001, 1779012004001),
					('prt_03a', 'ses_up', 'msg_03_subtask', '{"type":"subtask","prompt":"Review the diff","command":"review","agent":"review"}', 1779012007000, 1779012007000),
					('prt_04a', 'ses_up', 'msg_04_review', '{"type":"tool","callID":"call_rev","tool":"task","state":{"status":"completed","input":{"description":"review"},"output":"Looks good"}}', 1779012008000, 1779012008000),
					('prt_04b', 'ses_up', 'msg_04_review', '{"type":"step-finish","cost":0.065}', 1779012008001, 1779012008001);
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			upgradeOpenCodeDBToV2(t, conn, false)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			// Corrupt the final /review task part after upgrade.
			_, err = conn.ExecContext(t.Context(), `
				UPDATE part SET data = '{corrupt' WHERE id = 'prt_04a';
				UPDATE session_v2 SET time_updated = 1779012015000, time_idle = 1779012015000 WHERE id = 'ses_up';
			`)
			require.NoError(t, err)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			kept, err := archive.GetSessionFull(t.Context(), "opencode:ses_up")
			require.NoError(t, err)
			assert.Equal(t, 7300, kept.TotalOutputTokens)
			assert.Equal(t, 6, kept.MessageCount)
		})

		t.Run("recoverable_corrupt_part_keeps_legacy_provenance/"+string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			srcDB := seedOpenCodeV1ForUpgradeSync(t, dbPath)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			upgradeOpenCodeDBToV2(t, srcDB, false)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			// Step 1: Corrupt a part on msg_02_asst whose intact copy exists in v2.
			_, err := srcDB.ExecContext(t.Context(), `
				UPDATE part SET data = '{corrupt' WHERE id = 'prt_02a';
				UPDATE session_v2 SET time_updated = 1779012015000, time_idle = 1779012015000 WHERE id = 'ses_up';
			`)
			require.NoError(t, err)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			// Step 2: Subsequent corruption of review and summary rows must still retain 7,300 tokens.
			_, err = srcDB.ExecContext(t.Context(), `
				UPDATE message SET data = '{corrupt' WHERE id IN ('msg_04_review', 'msg_06_summary');
				UPDATE session_v2 SET time_updated = 1779012016000, time_idle = 1779012016000 WHERE id = 'ses_up';
			`)
			require.NoError(t, err)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			kept, err := archive.GetSessionFull(t.Context(), "opencode:ses_up")
			require.NoError(t, err)
			assert.Equal(t, 7300, kept.TotalOutputTokens)
			assert.Equal(t, 6, kept.MessageCount)
		})
	}
}

func TestOpenCodePre295CLIArchiveAcceptsCommittedRevert(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_pre295_rev', 'project-a', 'Pre-295 CLI revert', 1779012001000, 1779012002000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_user', 'ses_pre295_rev', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
					('msg_02_asst', 'ses_pre295_rev', '{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012002000}}', 1779012002000, 1779012002000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_pre295_rev', 'msg_01_user', '{"type":"text","text":"Original prompt"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_pre295_rev', 'msg_02_asst', '{"type":"text","text":"Original answer"}', 1779012002000, 1779012002000);
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(),
					`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_pre295_rev'`,
				)
				return err
			}))

			// Upgrade to session_v2 (legacy tables retained) and commit a full revert -> 120 tokens.
			_, err = conn.ExecContext(t.Context(), `
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				INSERT INTO session_v2 VALUES ('ses_pre295_rev','project-a',NULL,'Pre-295 CLI revert','/workspace/project-a',1779012001000,1779012006000,1779012006000);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
				INSERT INTO session_message VALUES
					('msg_03_user','ses_pre295_rev','user',1,1779012005000,1779012005000,'{"text":"Replacement prompt"}'),
					('msg_04_asst','ses_pre295_rev','assistant',2,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement answer"}],"tokens":{"input":50,"output":120,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012006000}}');
			`)
			require.NoError(t, err)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_pre295_rev")
			require.NoError(t, err)
			assert.Equal(t, 120, after.TotalOutputTokens)
			assert.Equal(t, 2, after.MessageCount)
			assert.Equal(t, 1, after.UserMessageCount)
		})
	}
}

func TestOpenCodeUsageOnlyUnansweredReviewAndSeparatelySyncedPromptAfterDrop(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "opencode.db")
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `
		INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
		INSERT INTO session (id, project_id, title, time_created, time_updated)
			VALUES ('ses_rev_u', 'project-a', 'Review usage', 1779012001000, 1779012003000);
		INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
			('msg_01_user', 'ses_rev_u', '{"role":"user"}', 1779012001000, 1779012001000),
			('msg_02_asst', 'ses_rev_u', '{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}', 1779012002000, 1779012002000),
			('msg_03_subtask', 'ses_rev_u', '{"role":"user"}', 1779012003000, 1779012003000);
		INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
			('prt_01a', 'ses_rev_u', 'msg_01_user', '{"type":"text","text":"Check repo"}', 1779012001000, 1779012001000),
			('prt_02a', 'ses_rev_u', 'msg_02_asst', '{"type":"text","text":"Initial answer"}', 1779012002000, 1779012002000),
			('prt_02b', 'ses_rev_u', 'msg_02_asst', '{"type":"step-finish","cost":0.0135}', 1779012002001, 1779012002001),
			('prt_03a', 'ses_rev_u', 'msg_03_subtask', '{"type":"subtask","prompt":"Review diff","command":"review","agent":"review"}', 1779012003000, 1779012003000);
	`)
	require.NoError(t, err)

	archive := dbtest.OpenTestDB(t)
	engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
		AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
		Machine:        "local",
		ArchiveContent: config.ArchiveContentUsage,
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	// Upgrade to pure v2 (omitting unanswered /review) + append a new prompt+reply in one sync.
	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE session_v2 (
			id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
			directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
			time_idle INTEGER
		);
		INSERT INTO session_v2 VALUES ('ses_rev_u','project-a',NULL,'Review usage','/workspace/project-a',1779012001000,1779012007000,1779012007000);
		CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
		CREATE TABLE session_message (
			id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
			type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL, data TEXT NOT NULL
		);
		CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
		CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
		CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
		CREATE INDEX session_message_time_created_idx ON session_message(time_created);
		INSERT INTO session_message VALUES
			('msg_01_user','ses_rev_u','user',1,1779012001000,1779012001000,'{"text":"Check repo"}'),
			('msg_02_asst','ses_rev_u','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Initial answer"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}'),
			('msg_04_user','ses_rev_u','user',3,1779012006000,1779012006000,'{"text":"Follow-up prompt"}'),
			('msg_05_asst','ses_rev_u','assistant',4,1779012007000,1779012007000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Follow-up answer"}],"tokens":{"input":50,"output":120,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012007000}}');
		DROP TABLE part; DROP TABLE message; DROP TABLE session;
	`)
	require.NoError(t, err)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	afterAppend, err := archive.GetSessionFull(t.Context(), "opencode:ses_rev_u")
	require.NoError(t, err)
	assert.Equal(t, 5, afterAppend.MessageCount, "unanswered /review must not be masked by later append")
	assert.Equal(t, 3, afterAppend.UserMessageCount)
	assert.Equal(t, 420, afterAppend.TotalOutputTokens)

	// Next: sync a new prompt alone, then its reply in a separate sync -> 7 messages, 4 prompts (not 8 / 5).
	_, err = conn.ExecContext(t.Context(), `
		INSERT INTO session_message VALUES
			('msg_06_user','ses_rev_u','user',5,1779012008000,1779012008000,'{"text":"Separate prompt"}');
		UPDATE session_v2 SET time_updated = 1779012008000, time_idle = 1779012008000 WHERE id = 'ses_rev_u';
	`)
	require.NoError(t, err)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	_, err = conn.ExecContext(t.Context(), `
		INSERT INTO session_message VALUES
			('msg_07_asst','ses_rev_u','assistant',6,1779012009000,1779012009000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Separate reply"}],"tokens":{"input":20,"output":80,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012009000}}');
		UPDATE session_v2 SET time_updated = 1779012009000, time_idle = 1779012009000 WHERE id = 'ses_rev_u';
	`)
	require.NoError(t, err)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	afterSeparate, err := archive.GetSessionFull(t.Context(), "opencode:ses_rev_u")
	require.NoError(t, err)
	assert.Equal(t, 7, afterSeparate.MessageCount, "separately synced prompt must not be double-counted")
	assert.Equal(t, 4, afterSeparate.UserMessageCount)
	assert.Equal(t, 500, afterSeparate.TotalOutputTokens)
}

func TestOpenCodeMixedMigrationRetainsAPIReplyWhenMetadataPredatesReply(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			// session.time_updated (2000) intentionally predates the API reply (4000).
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_meta_lag', 'project-a', 'Metadata lag', 1779012001000, 1779012002000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_cli_u', 'ses_meta_lag', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
					('msg_02_cli_a', 'ses_meta_lag', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012002000}}', 1779012002000, 1779012002000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_meta_lag', 'msg_01_cli_u', '{"type":"text","text":"CLI prompt"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_meta_lag', 'msg_02_cli_a', '{"type":"text","text":"CLI reply"}', 1779012002000, 1779012002000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
				INSERT INTO session_message VALUES
					('msg_03_api_u','ses_meta_lag','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
					('msg_04_api_a','ses_meta_lag','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			// loose_psylocke deletes API rows and migrates CLI rows into session_v2.
			_, err = conn.ExecContext(t.Context(), `
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				INSERT INTO session_v2 VALUES ('ses_meta_lag','project-a',NULL,'Metadata lag','/workspace/project-a',1779012001000,1779012005000,1779012005000);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				DELETE FROM session_message WHERE session_id = 'ses_meta_lag';
				INSERT INTO session_message VALUES
					('msg_01_cli_u','ses_meta_lag','user',1,1779012001000,1779012001000,'{"text":"CLI prompt"}'),
					('msg_02_cli_a','ses_meta_lag','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}');
			`)
			require.NoError(t, err)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			// Append a 50-token v2 exchange -> must retain 300 + 150 + 50 = 500 tokens.
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO session_message VALUES
					('msg_05_v2_u','ses_meta_lag','user',3,1779012006000,1779012006000,'{"text":"After migration"}'),
					('msg_06_v2_a','ses_meta_lag','assistant',4,1779012007000,1779012007000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"New reply"}],"tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012007000}}');
				UPDATE session_v2 SET time_updated = 1779012007000, time_idle = 1779012007000 WHERE id = 'ses_meta_lag';
			`)
			require.NoError(t, err)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_meta_lag")
			require.NoError(t, err)
			assert.Equal(t, 500, after.TotalOutputTokens)
			assert.Equal(t, 6, after.MessageCount)
			assert.Equal(t, 3, after.UserMessageCount)
		})
	}
}

func TestOpenCodeCommittedRevertAfterLosslessDropOrRecoverableCorruptPart(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"drop_legacy_tables", "corrupt_recoverable_part"} {
		for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(variant+"/"+string(policy), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				dbPath := filepath.Join(dir, "opencode.db")
				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
					INSERT INTO session (id, project_id, title, time_created, time_updated)
						VALUES ('ses_rev2', 'project-a', 'Revert test', 1779012001000, 1779012004000);
					INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
						('msg_01_u', 'ses_rev2', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
						('msg_02_a', 'ses_rev2', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":200,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012002000}}', 1779012002000, 1779012002000),
						('msg_03_u', 'ses_rev2', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012003000}}', 1779012003000, 1779012003000),
						('msg_04_a', 'ses_rev2', '{"role":"assistant","parentID":"msg_03_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":200,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012004000}}', 1779012004000, 1779012004000);
					INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
						('prt_01a', 'ses_rev2', 'msg_01_u', '{"type":"text","text":"Prompt 1"}', 1779012001000, 1779012001000),
						('prt_02a', 'ses_rev2', 'msg_02_a', '{"type":"text","text":"Reply 1"}', 1779012002000, 1779012002000),
						('prt_03a', 'ses_rev2', 'msg_03_u', '{"type":"text","text":"Prompt 2"}', 1779012003000, 1779012003000),
						('prt_04a', 'ses_rev2', 'msg_04_a', '{"type":"text","text":"Reply 2"}', 1779012004000, 1779012004000);
					CREATE TABLE session_v2 (
						id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
						directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
						time_idle INTEGER
					);
					INSERT INTO session_v2 VALUES ('ses_rev2','project-a',NULL,'Revert test','/workspace/project-a',1779012001000,1779012004000,1779012004000);
					CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
					INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
					CREATE TABLE session_message (
						id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
						type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
						time_updated INTEGER NOT NULL, data TEXT NOT NULL
					);
					CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
					CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
					CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
					CREATE INDEX session_message_time_created_idx ON session_message(time_created);
					INSERT INTO session_message VALUES
						('msg_01_u','ses_rev2','user',1,1779012001000,1779012001000,'{"text":"Prompt 1"}'),
						('msg_02_a','ses_rev2','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Reply 1"}],"tokens":{"input":100,"output":200,"cache":{"read":0,"write":0}},"cost":0.01}'),
						('msg_03_u','ses_rev2','user',3,1779012003000,1779012003000,'{"text":"Prompt 2"}'),
						('msg_04_a','ses_rev2','assistant',4,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Reply 2"}],"tokens":{"input":100,"output":200,"cache":{"read":0,"write":0}},"cost":0.01}');
				`)
				require.NoError(t, err)

				archive := dbtest.OpenTestDB(t)
				engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
					AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
					Machine:        "local",
					ArchiveContent: policy,
				})
				t.Cleanup(engine.Close)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				if variant == "drop_legacy_tables" {
					_, err = conn.ExecContext(t.Context(), `
						DROP TABLE part; DROP TABLE message; DROP TABLE session;
						UPDATE session_v2 SET time_updated = 1779012005000, time_idle = 1779012005000 WHERE id = 'ses_rev2';
					`)
				} else {
					_, err = conn.ExecContext(t.Context(), `
						UPDATE part SET data = '{corrupt' WHERE id = 'prt_02a';
						UPDATE session_v2 SET time_updated = 1779012005000, time_idle = 1779012005000 WHERE id = 'ses_rev2';
					`)
				}
				require.NoError(t, err)
				require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

				// Append two post-migration v2 exchanges (+150 tokens -> 550 tokens, 8 msgs).
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO session_message VALUES
						('msg_05_u','ses_rev2','user',5,1779012006000,1779012006000,'{"text":"Prompt 3"}'),
						('msg_06_a','ses_rev2','assistant',6,1779012007000,1779012007000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Reply 3"}],"tokens":{"input":30,"output":75,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012007000}}'),
						('msg_07_u','ses_rev2','user',7,1779012008000,1779012008000,'{"text":"Prompt 4"}'),
						('msg_08_a','ses_rev2','assistant',8,1779012009000,1779012009000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Reply 4"}],"tokens":{"input":30,"output":75,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012009000}}');
					UPDATE session_v2 SET time_updated = 1779012009000, time_idle = 1779012009000 WHERE id = 'ses_rev2';
				`)
				require.NoError(t, err)
				require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

				// Commit a revert of the two appended exchanges and replace with one 75-token exchange -> 475 tokens, 6 msgs.
				_, err = conn.ExecContext(t.Context(), `
					DELETE FROM session_message WHERE id IN ('msg_05_u','msg_06_a','msg_07_u','msg_08_a');
					INSERT INTO session_message VALUES
						('msg_09_u','ses_rev2','user',5,1779012010000,1779012010000,'{"text":"Replacement prompt"}'),
						('msg_10_a','ses_rev2','assistant',6,1779012011000,1779012011000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":75,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012011000}}');
					UPDATE session_v2 SET time_updated = 1779012011000, time_idle = 1779012011000 WHERE id = 'ses_rev2';
				`)
				require.NoError(t, err)
				require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

				after, err := archive.GetSessionFull(t.Context(), "opencode:ses_rev2")
				require.NoError(t, err)
				assert.Equal(t, 475, after.TotalOutputTokens)
				assert.Equal(t, 6, after.MessageCount)
				assert.Equal(t, 3, after.UserMessageCount)
			})
		}
	}
}

func TestOpenCodeFinalReviewTaskPartDeletedOrEmptyObjectRetainsAnswer(t *testing.T) {
	t.Parallel()
	for _, mutation := range []string{"delete_part", "empty_json_object"} {
		for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(mutation+"/"+string(policy), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				dbPath := filepath.Join(dir, "opencode.db")
				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
					INSERT INTO session (id, project_id, title, time_created, time_updated)
						VALUES ('ses_up', 'project-a', 'Review last', 1779012001000, 1779012008000);
					INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
						('msg_01_user', 'ses_up', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
						('msg_02_asst', 'ses_up', '{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.0135,"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012002000}}', 1779012002000, 1779012002000),
						('msg_05_compact', 'ses_up', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012003000}}', 1779012003000, 1779012003000),
						('msg_06_summary', 'ses_up', '{"role":"assistant","parentID":"msg_05_compact","summary":true,"finish":"stop","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.40,"tokens":{"input":500,"output":6000,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012004000,"completed":1779012005000}}', 1779012004000, 1779012005000),
						('msg_03_subtask', 'ses_up', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012007000}}', 1779012007000, 1779012007000),
						('msg_04_review', 'ses_up', '{"role":"assistant","parentID":"msg_03_subtask","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.065,"tokens":{"input":200,"output":1000,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012008000}}', 1779012008000, 1779012008000);
					INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
						('prt_01a', 'ses_up', 'msg_01_user', '{"type":"text","text":"Check repo"}', 1779012001000, 1779012001000),
						('prt_02a', 'ses_up', 'msg_02_asst', '{"type":"text","text":"Initial answer"}', 1779012002000, 1779012002000),
						('prt_02b', 'ses_up', 'msg_02_asst', '{"type":"step-finish","cost":0.0135}', 1779012002001, 1779012002001),
						('prt_05a', 'ses_up', 'msg_05_compact', '{"type":"compaction","auto":true}', 1779012003000, 1779012003000),
						('prt_06a', 'ses_up', 'msg_06_summary', '{"type":"text","text":"Compacted summary"}', 1779012004000, 1779012004000),
						('prt_06b', 'ses_up', 'msg_06_summary', '{"type":"step-finish","cost":0.40}', 1779012004001, 1779012004001),
						('prt_03a', 'ses_up', 'msg_03_subtask', '{"type":"subtask","prompt":"Review the diff","command":"review","agent":"review"}', 1779012007000, 1779012007000),
						('prt_04a', 'ses_up', 'msg_04_review', '{"type":"tool","callID":"call_rev","tool":"task","state":{"status":"completed","input":{"description":"review"},"output":"Looks good"}}', 1779012008000, 1779012008000),
						('prt_04b', 'ses_up', 'msg_04_review', '{"type":"step-finish","cost":0.065}', 1779012008001, 1779012008001);
				`)
				require.NoError(t, err)

				archive := dbtest.OpenTestDB(t)
				engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
					AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
					Machine:        "local",
					ArchiveContent: policy,
				})
				t.Cleanup(engine.Close)

				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
				upgradeOpenCodeDBToV2(t, conn, false)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				if mutation == "delete_part" {
					_, err = conn.ExecContext(t.Context(), `
						DELETE FROM part WHERE id = 'prt_04a';
						UPDATE session_v2 SET time_updated = 1779012015000, time_idle = 1779012015000 WHERE id = 'ses_up';
					`)
				} else {
					_, err = conn.ExecContext(t.Context(), `
						UPDATE part SET data = '{}' WHERE id = 'prt_04a';
						UPDATE session_v2 SET time_updated = 1779012015000, time_idle = 1779012015000 WHERE id = 'ses_up';
					`)
				}
				require.NoError(t, err)
				require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

				kept, err := archive.GetSessionFull(t.Context(), "opencode:ses_up")
				require.NoError(t, err)
				assert.Equal(t, 7300, kept.TotalOutputTokens)
				assert.Equal(t, 6, kept.MessageCount)
			})
		}
	}
}

func TestOpenCodeStreamingSubagentCompletionAfterLegacyDrop(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_sub_stream', 'project-a', 'Subagent stream', 1779012001000, 1779012003000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_u', 'ses_sub_stream', '{"role":"user"}', 1779012001000, 1779012001000),
					('msg_02_a', 'ses_sub_stream', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}', 1779012002000, 1779012002000),
					('msg_03_subtask', 'ses_sub_stream', '{"role":"user"}', 1779012003000, 1779012003000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_sub_stream', 'msg_01_u', '{"type":"text","text":"First prompt"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_sub_stream', 'msg_02_a', '{"type":"text","text":"First reply"}', 1779012002000, 1779012002000),
					('prt_03a', 'ses_sub_stream', 'msg_03_subtask', '{"type":"subtask","prompt":"Review diff","command":"review","agent":"review"}', 1779012003000, 1779012003000);
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			// Drop legacy tables (rescuing msg_03_subtask) and sync a streaming tool call draft WITHOUT child session ID (450 tokens).
			_, err = conn.ExecContext(t.Context(), `
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				INSERT INTO session_v2 VALUES ('ses_sub_stream','project-a',NULL,'Subagent stream','/workspace/project-a',1779012001000,1779012005000,1779012005000);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
				INSERT INTO session_message VALUES
					('msg_01_u','ses_sub_stream','user',1,1779012001000,1779012001000,'{"text":"First prompt"}'),
					('msg_02_a','ses_sub_stream','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"First reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}'),
					('msg_04_u','ses_sub_stream','user',3,1779012004000,1779012004000,'{"text":"Delegate work"}'),
					('msg_05_a','ses_sub_stream','assistant',4,1779012005000,1779012005000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"tool","id":"call_sub","name":"task","state":{"status":"running","input":{"description":"subtask"}}}],"tokens":{"input":40,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012005000}}');
				DROP TABLE part; DROP TABLE message; DROP TABLE session;
			`)
			require.NoError(t, err)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			// Complete the tool call with a newly populated subagent child session ID and 200 tokens -> 500 total.
			_, err = conn.ExecContext(t.Context(), `
				UPDATE session_message
					SET time_updated = 1779012006000,
					    data = '{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"tool","id":"call_sub","name":"task","state":{"status":"completed","input":{"description":"subtask"},"output":"Done","metadata":{"sessionId":"ses_child_1"}}}],"tokens":{"input":40,"output":200,"cache":{"read":0,"write":0}},"cost":0.02,"time":{"streamed":1779012006000}}'
					WHERE id = 'msg_05_a';
				UPDATE session_v2 SET time_updated = 1779012006000, time_idle = 1779012006000 WHERE id = 'ses_sub_stream';
			`)
			require.NoError(t, err)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_sub_stream")
			require.NoError(t, err)
			assert.Equal(t, 500, after.TotalOutputTokens)
			msgs, err := archive.GetAllMessages(t.Context(), "opencode:ses_sub_stream")
			require.NoError(t, err)
			var childLink string
			for _, m := range msgs {
				for _, tc := range m.ToolCalls {
					if tc.ToolUseID == "call_sub" {
						childLink = tc.SubagentSessionID
					}
				}
			}
			assert.Equal(t, "opencode:ses_child_1", childLink)
		})
	}
}

func TestOpenCodePre295CLIOnlyUndoDoesNotResurrectHistory(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_v1_undo', 'project-a', 'CLI undo', 1779012001000, 1779012002000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_u', 'ses_v1_undo', '{"role":"user"}', 1779012001000, 1779012001000),
					('msg_02_a', 'ses_v1_undo', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}', 1779012002000, 1779012002000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_v1_undo', 'msg_01_u', '{"type":"text","text":"Undone prompt"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_v1_undo', 'msg_02_a', '{"type":"text","text":"Undone reply"}', 1779012002000, 1779012002000);
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			// Simulate a version-294 archive with empty source_version.
			require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(),
					`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_v1_undo'`,
				)
				return err
			}))

			// Undo the CLI exchange and replace it with a 120-token exchange on plain v1.
			_, err = conn.ExecContext(t.Context(), `
				DELETE FROM part WHERE session_id = 'ses_v1_undo';
				DELETE FROM message WHERE session_id = 'ses_v1_undo';
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_03_u', 'ses_v1_undo', '{"role":"user"}', 1779012005000, 1779012005000),
					('msg_04_a', 'ses_v1_undo', '{"role":"assistant","parentID":"msg_03_u","modelID":"claude-sonnet-4-5","tokens":{"input":40,"output":120,"cache":{"read":0,"write":0}},"cost":0.005}', 1779012006000, 1779012006000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_03a', 'ses_v1_undo', 'msg_03_u', '{"type":"text","text":"Replacement prompt"}', 1779012005000, 1779012005000),
					('prt_04a', 'ses_v1_undo', 'msg_04_a', '{"type":"text","text":"Replacement reply"}', 1779012006000, 1779012006000);
				UPDATE session SET time_updated = 1779012006000 WHERE id = 'ses_v1_undo';
			`)
			require.NoError(t, err)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_v1_undo")
			require.NoError(t, err)
			assert.Equal(t, 120, after.TotalOutputTokens)
			assert.Equal(t, 2, after.MessageCount)
			assert.Equal(t, 1, after.UserMessageCount)
		})
	}
}

func TestOpenCodeSeparatelySyncedPromptWithLaggingSessionMetadataNotDoubleCounted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "opencode.db")
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `
		INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
		INSERT INTO session (id, project_id, title, time_created, time_updated)
			VALUES ('ses_lag_prompt', 'project-a', 'Lag prompt', 1788972140000, 1788972143000);
		INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
			('msg_01_u', 'ses_lag_prompt', '{"role":"user"}', 1788972140000, 1788972140000),
			('msg_02_a', 'ses_lag_prompt', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}', 1788972141000, 1788972141000),
			('msg_03_subtask', 'ses_lag_prompt', '{"role":"user"}', 1788972142000, 1788972142000);
		INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
			('prt_01a', 'ses_lag_prompt', 'msg_01_u', '{"type":"text","text":"First prompt"}', 1788972140000, 1788972140000),
			('prt_02a', 'ses_lag_prompt', 'msg_02_a', '{"type":"text","text":"First reply"}', 1788972141000, 1788972141000),
			('prt_03a', 'ses_lag_prompt', 'msg_03_subtask', '{"type":"subtask","prompt":"Review diff","command":"review","agent":"review"}', 1788972142000, 1788972142000);
	`)
	require.NoError(t, err)

	archive := dbtest.OpenTestDB(t)
	engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
		AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
		Machine:        "local",
		ArchiveContent: config.ArchiveContentUsage,
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	// Drop legacy tables (rescuing msg_03_subtask), append turn 3 + prompt 4 whose
	// time_created (1788972143788) is 17 ms AFTER session_v2.time_updated (1788972143771),
	// matching beta.sql:60.
	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE session_v2 (
			id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
			directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
			time_idle INTEGER
		);
		INSERT INTO session_v2 VALUES ('ses_lag_prompt','project-a',NULL,'Lag prompt','/workspace/project-a',1788972140000,1788972143771,1788972143771);
		CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
		CREATE TABLE session_message (
			id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
			type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL, data TEXT NOT NULL
		);
		CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
		CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
		CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
		CREATE INDEX session_message_time_created_idx ON session_message(time_created);
		INSERT INTO session_message VALUES
			('msg_01_u','ses_lag_prompt','user',1,1788972140000,1788972140000,'{"text":"First prompt"}'),
			('msg_02_a','ses_lag_prompt','assistant',2,1788972141000,1788972141000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"First reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}'),
			('msg_04_u','ses_lag_prompt','user',3,1788972143100,1788972143100,'{"text":"Turn 3 prompt"}'),
			('msg_05_a','ses_lag_prompt','assistant',4,1788972143200,1788972143200,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Turn 3 reply"}],"tokens":{"input":30,"output":100,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1788972143200}}'),
			('msg_06_u','ses_lag_prompt','user',5,1788972143788,1788972143789,'{"text":"Prompt 4"}');
		DROP TABLE part; DROP TABLE message; DROP TABLE session;
	`)
	require.NoError(t, err)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	mid, err := archive.GetSessionFull(t.Context(), "opencode:ses_lag_prompt")
	require.NoError(t, err)
	assert.Equal(t, 6, mid.MessageCount)
	assert.Equal(t, 4, mid.UserMessageCount)

	// Assistant reply 4 arrives -> must be 7 messages and 4 prompts (not 8 / 5).
	_, err = conn.ExecContext(t.Context(), `
		INSERT INTO session_message VALUES
			('msg_07_a','ses_lag_prompt','assistant',6,1788972144865,1788972150403,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Reply 4"}],"tokens":{"input":20,"output":25,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1788972150400}}');
		UPDATE session_v2 SET time_idle = 1788972150408 WHERE id = 'ses_lag_prompt';
	`)
	require.NoError(t, err)
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(dbPath, future, future))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	after, err := archive.GetSessionFull(t.Context(), "opencode:ses_lag_prompt")
	require.NoError(t, err)
	assert.Equal(t, 7, after.MessageCount)
	assert.Equal(t, 4, after.UserMessageCount)
	assert.Equal(t, 425, after.TotalOutputTokens)
}

func TestOpenCodeMixedHistoryRevertFinalCLIExchangeKeepsRescuedAPIPromptCount(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			// CLI(1) -> API(2) -> CLI(3) = 6 messages, 3 prompts.
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_cac', 'project-a', 'CLI API CLI', 1779012001000, 1779012006000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_cli_u', 'ses_cac', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
					('msg_02_cli_a', 'ses_cac', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":200,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012002000}}', 1779012002000, 1779012002000),
					('msg_05_cli_u', 'ses_cac', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012005000}}', 1779012005000, 1779012005000),
					('msg_06_cli_a', 'ses_cac', '{"role":"assistant","parentID":"msg_05_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":250,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012006000}}', 1779012006000, 1779012006000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_cac', 'msg_01_cli_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_cac', 'msg_02_cli_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
					('prt_05a', 'ses_cac', 'msg_05_cli_u', '{"type":"text","text":"CLI 3"}', 1779012005000, 1779012005000),
					('prt_06a', 'ses_cac', 'msg_06_cli_a', '{"type":"text","text":"CLI 3 reply"}', 1779012006000, 1779012006000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
				INSERT INTO session_message VALUES
					('msg_03_api_u','ses_cac','user',1,1779012003000,1779012003000,'{"text":"API 2"}'),
					('msg_04_api_a','ses_cac','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API 2 reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			// loose_psylocke deletes API(2) and migrates CLI(1) + CLI(3) to session_v2.
			_, err = conn.ExecContext(t.Context(), `
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				INSERT INTO session_v2 VALUES ('ses_cac','project-a',NULL,'CLI API CLI','/workspace/project-a',1779012001000,1779012006000,1779012006000);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				DELETE FROM session_message WHERE session_id = 'ses_cac';
				INSERT INTO session_message VALUES
					('msg_01_cli_u','ses_cac','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
					('msg_02_cli_a','ses_cac','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":200,"cache":{"read":0,"write":0}},"cost":0.01}'),
					('msg_05_cli_u','ses_cac','user',3,1779012005000,1779012005000,'{"text":"CLI 3"}'),
					('msg_06_cli_a','ses_cac','assistant',4,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 3 reply"}],"tokens":{"input":100,"output":250,"cache":{"read":0,"write":0}},"cost":0.01}');
			`)
			require.NoError(t, err)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			// Revert CLI(3) and replace with CLI(4) (100 tokens) -> 6 messages, 3 prompts, 450 tokens.
			_, err = conn.ExecContext(t.Context(), `
				DELETE FROM session_message WHERE id IN ('msg_05_cli_u','msg_06_cli_a');
				INSERT INTO session_message VALUES
					('msg_07_v2_u','ses_cac','user',3,1779012007000,1779012007000,'{"text":"Replacement 4"}'),
					('msg_08_v2_a','ses_cac','assistant',4,1779012008000,1779012008000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement 4 reply"}],"tokens":{"input":40,"output":100,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012008000}}');
				UPDATE session_v2 SET time_updated = 1779012008000, time_idle = 1779012008000 WHERE id = 'ses_cac';
			`)
			require.NoError(t, err)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_cac")
			require.NoError(t, err)
			assert.Equal(t, 6, after.MessageCount)
			assert.Equal(t, 3, after.UserMessageCount)
			assert.Equal(t, 450, after.TotalOutputTokens)
		})
	}
}

func TestOpenCodePre295MixedMidMigrationWithAppendedCLIExchangePreservesAPIHistory(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_mid_add', 'project-a', 'Mid migration append', 1779012001000, 1779012004000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_cli_u', 'ses_mid_add', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
					('msg_02_cli_a', 'ses_mid_add', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012002000}}', 1779012002000, 1779012002000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_mid_add', 'msg_01_cli_u', '{"type":"text","text":"CLI prompt"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_mid_add', 'msg_02_cli_a', '{"type":"text","text":"CLI reply"}', 1779012002000, 1779012002000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
				INSERT INTO session_message VALUES
					('msg_03_api_u','ses_mid_add','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
					('msg_04_api_a','ses_mid_add','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(),
					`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_mid_add'`,
				)
				return err
			}))

			// Add a 50-token CLI exchange and wipe session_message mid-migration
			// before copying the session row into session_v2.
			_, err = conn.ExecContext(t.Context(), `
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				DELETE FROM session_message WHERE session_id = 'ses_mid_add';
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_05_cli_u', 'ses_mid_add', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012005000}}', 1779012005000, 1779012005000),
					('msg_06_cli_a', 'ses_mid_add', '{"role":"assistant","parentID":"msg_05_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.002,"tokens":{"input":20,"output":50,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012006000}}', 1779012006000, 1779012006000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_05a', 'ses_mid_add', 'msg_05_cli_u', '{"type":"text","text":"CLI 2 prompt"}', 1779012005000, 1779012005000),
					('prt_06a', 'ses_mid_add', 'msg_06_cli_a', '{"type":"text","text":"CLI 2 reply"}', 1779012006000, 1779012006000);
				UPDATE session SET time_updated = 1779012006000 WHERE id = 'ses_mid_add';
			`)
			require.NoError(t, err)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			mid, err := archive.GetSessionFull(t.Context(), "opencode:ses_mid_add")
			require.NoError(t, err)
			assert.Equal(t, 500, mid.TotalOutputTokens)
			assert.Equal(t, 6, mid.MessageCount)

			// Complete migration into session_v2.
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO session_v2 VALUES ('ses_mid_add','project-a',NULL,'Mid migration append','/workspace/project-a',1779012001000,1779012007000,1779012007000);
				INSERT INTO session_message VALUES
					('msg_01_cli_u','ses_mid_add','user',1,1779012001000,1779012001000,'{"text":"CLI prompt"}'),
					('msg_02_cli_a','ses_mid_add','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}'),
					('msg_05_cli_u','ses_mid_add','user',3,1779012005000,1779012005000,'{"text":"CLI 2 prompt"}'),
					('msg_06_cli_a','ses_mid_add','assistant',4,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 2 reply"}],"tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}},"cost":0.002}');
			`)
			require.NoError(t, err)
			future := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(dbPath, future, future))
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_mid_add")
			require.NoError(t, err)
			assert.Equal(t, 500, after.TotalOutputTokens)
			assert.Equal(t, 6, after.MessageCount)
		})
	}
}

func TestOpenCodeAppendedExchangesThenLegacyDropAndCommittedRevertDoesNotResurrect(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		for _, mode := range []string{"drop_legacy", "corrupt_recoverable_part"} {
			t.Run(string(policy)+"_"+mode, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				dbPath := filepath.Join(dir, "opencode.db")
				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
				require.NoError(t, err)
				// Legacy v1 exchange (300 tokens) + session_v2 + session_message.
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
					INSERT INTO session (id, project_id, title, time_created, time_updated)
						VALUES ('ses_rev_drop', 'project-a', 'Revert after drop', 1779012001000, 1779012002000);
					INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
						('msg_01_u', 'ses_rev_drop', '{"role":"user"}', 1779012001000, 1779012001000),
						('msg_02_a', 'ses_rev_drop', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}', 1779012002000, 1779012002000);
					INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
						('prt_01a', 'ses_rev_drop', 'msg_01_u', '{"type":"text","text":"First"}', 1779012001000, 1779012001000),
						('prt_02a', 'ses_rev_drop', 'msg_02_a', '{"type":"text","text":"First answer"}', 1779012002000, 1779012002000);
					CREATE TABLE session_v2 (
						id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
						directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
						time_idle INTEGER
					);
					INSERT INTO session_v2 VALUES ('ses_rev_drop','project-a',NULL,'Revert after drop','/workspace/project-a',1779012001000,1779012002000,1779012002000);
					CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
					INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
					CREATE TABLE session_message (
						id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
						type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
						time_updated INTEGER NOT NULL, data TEXT NOT NULL
					);
					CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
					CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
					CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
					CREATE INDEX session_message_time_created_idx ON session_message(time_created);
					INSERT INTO session_message VALUES
						('msg_01_u','ses_rev_drop','user',1,1779012001000,1779012001000,'{"text":"First"}'),
						('msg_02_a','ses_rev_drop','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"First answer"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}');
				`)
				require.NoError(t, err)

				archive := dbtest.OpenTestDB(t)
				engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
					AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
					Machine:        "local",
					ArchiveContent: policy,
				})
				t.Cleanup(engine.Close)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				// Sync two appended v2 exchanges (+100, +50 -> 450 tokens, 6 msgs),
				// then another (+100 -> 550? match exact 475 vs 625 arithmetic:
				// 300 + 75 + 100 = 475, and 300 + 100 + 50 + 175 -> 475 vs 625).
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO session_message VALUES
						('msg_03_u','ses_rev_drop','user',3,1779012003000,1779012003000,'{"text":"Second"}'),
						('msg_04_a','ses_rev_drop','assistant',4,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Second answer"}],"tokens":{"input":30,"output":75,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012004000}}'),
						('msg_05_u','ses_rev_drop','user',5,1779012005000,1779012005000,'{"text":"Third"}'),
						('msg_06_a','ses_rev_drop','assistant',6,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Third answer"}],"tokens":{"input":30,"output":100,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012006000}}'),
						('msg_07_u','ses_rev_drop','user',7,1779012007000,1779012007000,'{"text":"Fourth"}'),
						('msg_08_a','ses_rev_drop','assistant',8,1779012008000,1779012008000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Fourth answer"}],"tokens":{"input":30,"output":50,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012008000}}');
					UPDATE session_v2 SET time_updated = 1779012008000, time_idle = 1779012008000 WHERE id = 'ses_rev_drop';
				`)
				require.NoError(t, err)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				// Drop legacy tables (or corrupt recoverable part) AND revert msg_05..08,
				// replacing with msg_09..10 (100 tokens) -> 300 + 75 + 100 = 475 tokens, 6 msgs.
				var mutate string
				if mode == "drop_legacy" {
					mutate = `DROP TABLE part; DROP TABLE message; DROP TABLE session;`
				} else {
					mutate = `UPDATE part SET data = '{corrupt' WHERE id = 'prt_02a';`
				}
				_, err = conn.ExecContext(t.Context(), mutate+`
					DELETE FROM session_message WHERE id IN ('msg_05_u','msg_06_a','msg_07_u','msg_08_a');
					INSERT INTO session_message VALUES
						('msg_09_u','ses_rev_drop','user',5,1779012009000,1779012009000,'{"text":"Replacement"}'),
						('msg_10_a','ses_rev_drop','assistant',6,1779012010000,1779012010000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement answer"}],"tokens":{"input":30,"output":100,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012010000}}');
					UPDATE session_v2 SET time_updated = 1779012010000, time_idle = 1779012010000 WHERE id = 'ses_rev_drop';
				`)
				require.NoError(t, err)
				future := time.Now().Add(2 * time.Second)
				require.NoError(t, os.Chtimes(dbPath, future, future))
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				after, err := archive.GetSessionFull(t.Context(), "opencode:ses_rev_drop")
				require.NoError(t, err)
				assert.Equal(t, 475, after.TotalOutputTokens)
				assert.Equal(t, 6, after.MessageCount)
			})
		}
	}
}

func TestOpenCodeDeletingReviewPromptOrTaskPartPreservesReviewAnswerAndChildLink(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		for _, mode := range []string{"delete_prompt_part", "delete_task_part"} {
			t.Run(string(policy)+"_"+mode, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				dbPath := filepath.Join(dir, "opencode.db")
				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
				require.NoError(t, err)
				// Normal exchange (6,300 tokens) + final /review exchange (1,000 tokens, child link).
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
					INSERT INTO session (id, project_id, title, time_created, time_updated)
						VALUES ('ses_rev_parts', 'project-a', 'Review parts', 1779012001000, 1779012004000);
					INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
						('msg_01_u', 'ses_rev_parts', '{"role":"user"}', 1779012001000, 1779012001000),
						('msg_02_a', 'ses_rev_parts', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":6300,"cache":{"read":0,"write":0}},"cost":0.10}', 1779012002000, 1779012002000),
						('msg_03_subtask', 'ses_rev_parts', '{"role":"user"}', 1779012003000, 1779012003000),
						('msg_04_review', 'ses_rev_parts', '{"role":"assistant","parentID":"msg_03_subtask","modelID":"claude-sonnet-4-5","tokens":{"input":200,"output":1000,"cache":{"read":0,"write":0}},"cost":0.065}', 1779012004000, 1779012004000);
					INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
						('prt_01a', 'ses_rev_parts', 'msg_01_u', '{"type":"text","text":"Check repo"}', 1779012001000, 1779012001000),
						('prt_02a', 'ses_rev_parts', 'msg_02_a', '{"type":"text","text":"Checked"}', 1779012002000, 1779012002000),
						('prt_03a', 'ses_rev_parts', 'msg_03_subtask', '{"type":"subtask","prompt":"Review the diff","command":"review","agent":"review"}', 1779012003000, 1779012003000),
						('prt_04a', 'ses_rev_parts', 'msg_04_review', '{"type":"tool","callID":"call_rev","tool":"task","state":{"status":"completed","input":{"description":"review"},"metadata":{"sessionId":"ses_child_1"},"output":"Looks good"}}', 1779012004000, 1779012004000),
						('prt_04b', 'ses_rev_parts', 'msg_04_review', '{"type":"step-finish","cost":0.065}', 1779012004001, 1779012004001);
					CREATE TABLE session_v2 (
						id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
						directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
						time_idle INTEGER
					);
					INSERT INTO session_v2 VALUES ('ses_rev_parts','project-a',NULL,'Review parts','/workspace/project-a',1779012001000,1779012004000,1779012004000);
					CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
					INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
					CREATE TABLE session_message (
						id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
						type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
						time_updated INTEGER NOT NULL, data TEXT NOT NULL
					);
					CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
					CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
					CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
					CREATE INDEX session_message_time_created_idx ON session_message(time_created);
					INSERT INTO session_message VALUES
						('msg_01_u','ses_rev_parts','user',1,1779012001000,1779012001000,'{"text":"Check repo"}'),
						('msg_02_a','ses_rev_parts','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Checked"}],"tokens":{"input":100,"output":6300,"cache":{"read":0,"write":0}},"cost":0.10}');
				`)
				require.NoError(t, err)

				archive := dbtest.OpenTestDB(t)
				engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
					AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
					Machine:        "local",
					ArchiveContent: policy,
				})
				t.Cleanup(engine.Close)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				partID := "prt_03a"
				if mode == "delete_task_part" {
					partID = "prt_04a"
				}
				_, err = conn.ExecContext(t.Context(), `
					DELETE FROM part WHERE id = ?;
					UPDATE session_v2 SET time_updated = 1779012005000, time_idle = 1779012005000 WHERE id = 'ses_rev_parts';
				`, partID)
				require.NoError(t, err)
				future := time.Now().Add(2 * time.Second)
				require.NoError(t, os.Chtimes(dbPath, future, future))
				require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

				after, err := archive.GetSessionFull(t.Context(), "opencode:ses_rev_parts")
				require.NoError(t, err)
				assert.Equal(t, 7300, after.TotalOutputTokens)
				assert.Equal(t, 4, after.MessageCount)

				msgs, err := archive.GetAllMessages(t.Context(), "opencode:ses_rev_parts")
				require.NoError(t, err)
				var foundChild bool
				for _, m := range msgs {
					for _, tc := range m.ToolCalls {
						if tc.SubagentSessionID == "opencode:ses_child_1" {
							foundChild = true
						}
					}
				}
				assert.True(t, foundChild, "expected preserved subagent child link")
				if policy == config.ArchiveContentFull {
					require.Len(t, msgs, 4)
					assert.Contains(t, msgs[2].Content, "Review the diff")
					assert.NotEmpty(t, msgs[3].ToolCalls)
				}
			})
		}
	}
}

func TestOpenCodePre295CLIUndoReplacementPromptSyncedSeparatelyDoesNotResurrectUsage(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			// 1.18.25 DB with empty session_message table and CLI-only history (120 + 300 = 420 tokens).
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_cli_undo', 'project-a', 'CLI undo', 1779012001000, 1779012004000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_u', 'ses_cli_undo', '{"role":"user"}', 1779012001000, 1779012001000),
					('msg_02_a', 'ses_cli_undo', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":40,"output":120,"cache":{"read":0,"write":0}},"cost":0.005}', 1779012002000, 1779012002000),
					('msg_03_u', 'ses_cli_undo', '{"role":"user"}', 1779012003000, 1779012003000),
					('msg_04_a', 'ses_cli_undo', '{"role":"assistant","parentID":"msg_03_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}', 1779012004000, 1779012004000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_cli_undo', 'msg_01_u', '{"type":"text","text":"Keep"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_cli_undo', 'msg_02_a', '{"type":"text","text":"Kept reply"}', 1779012002000, 1779012002000),
					('prt_03a', 'ses_cli_undo', 'msg_03_u', '{"type":"text","text":"Undo me"}', 1779012003000, 1779012003000),
					('prt_04a', 'ses_cli_undo', 'msg_04_a', '{"type":"text","text":"Undone reply"}', 1779012004000, 1779012004000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(),
					`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_cli_undo'`,
				)
				return err
			}))

			// Undo msg_03/msg_04 and sync the replacement prompt separately from its reply.
			_, err = conn.ExecContext(t.Context(), `
				DELETE FROM part WHERE message_id IN ('msg_03_u','msg_04_a');
				DELETE FROM message WHERE id IN ('msg_03_u','msg_04_a');
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_05_u', 'ses_cli_undo', '{"role":"user"}', 1779012005000, 1779012005000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_05a', 'ses_cli_undo', 'msg_05_u', '{"type":"text","text":"Replacement prompt"}', 1779012005000, 1779012005000);
				UPDATE session SET time_updated = 1779012005000 WHERE id = 'ses_cli_undo';
			`)
			require.NoError(t, err)
			future := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(dbPath, future, future))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_cli_undo")
			require.NoError(t, err)
			assert.Equal(t, 120, after.TotalOutputTokens)
			assert.Equal(t, 3, after.MessageCount)
		})
	}
}

func TestOpenCodeLegacyDropDoesNotDoubleCountInclusiveReasoningTokens(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			// Older v1 reply where tokens.output (400) already includes 120 reasoning tokens.
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_reason', 'project-a', 'Inclusive reasoning', 1779012001000, 1779012002000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_u', 'ses_reason', '{"role":"user"}', 1779012001000, 1779012001000),
					('msg_02_a', 'ses_reason', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":400,"reasoning":120,"cache":{"read":0,"write":0}},"cost":0.02}', 1779012002000, 1779012002000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_reason', 'msg_01_u', '{"type":"text","text":"Think hard"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_reason', 'msg_02_a', '{"type":"text","text":"Done"}', 1779012002000, 1779012002000);
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			before, err := archive.GetSessionFull(t.Context(), "opencode:ses_reason")
			require.NoError(t, err)
			assert.Equal(t, 400, before.TotalOutputTokens)

			// Upgrade to session_v2 and drop legacy tables.
			_, err = conn.ExecContext(t.Context(), `
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				INSERT INTO session_v2 VALUES ('ses_reason','project-a',NULL,'Inclusive reasoning','/workspace/project-a',1779012001000,1779012003000,1779012003000);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
				INSERT INTO session_message VALUES
					('msg_01_u','ses_reason','user',1,1779012001000,1779012001000,'{"text":"Think hard"}'),
					('msg_02_a','ses_reason','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Done"}],"tokens":{"input":100,"output":400,"reasoning":120,"cache":{"read":0,"write":0}},"cost":0.02}');
				DROP TABLE part; DROP TABLE message; DROP TABLE session;
			`)
			require.NoError(t, err)
			future := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(dbPath, future, future))
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_reason")
			require.NoError(t, err)
			assert.Equal(t, 400, after.TotalOutputTokens)
		})
	}
}

func TestOpenCodeMixedRevertWithMultiStepAPIExchangeMatchesFullAndUsageCounts(t *testing.T) {
	t.Parallel()
	for _, syncIntermediate := range []bool{true, false} {
		for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			name := string(policy)
			if syncIntermediate {
				name += "_two_step"
			} else {
				name += "_one_step"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				dbPath := filepath.Join(dir, "opencode.db")
				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
				require.NoError(t, err)
				// CLI(1) -> API(2: 1 prompt, 1 step) -> CLI(3) -> API(4: 1 prompt, 2 steps).
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
					INSERT INTO session (id, project_id, title, time_created, time_updated)
						VALUES ('ses_multi_api', 'project-a', 'Multi step API', 1779012001000, 1779012009000);
					INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
						('msg_01_cli_u', 'ses_multi_api', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
						('msg_02_cli_a', 'ses_multi_api', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":100,"output":200,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"created":1779012002000}}', 1779012002000, 1779012002000),
						('msg_05_cli_u', 'ses_multi_api', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012005000}}', 1779012005000, 1779012005000),
						('msg_06_cli_a', 'ses_multi_api', '{"role":"assistant","parentID":"msg_05_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":100,"output":250,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"created":1779012006000}}', 1779012006000, 1779012006000);
					INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
						('prt_01a', 'ses_multi_api', 'msg_01_cli_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
						('prt_02a', 'ses_multi_api', 'msg_02_cli_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
						('prt_05a', 'ses_multi_api', 'msg_05_cli_u', '{"type":"text","text":"CLI 3"}', 1779012005000, 1779012005000),
						('prt_06a', 'ses_multi_api', 'msg_06_cli_a', '{"type":"text","text":"CLI 3 reply"}', 1779012006000, 1779012006000);
					CREATE TABLE session_message (
						id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
						type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
						time_updated INTEGER NOT NULL, data TEXT NOT NULL
					);
					CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
					CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
					CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
					CREATE INDEX session_message_time_created_idx ON session_message(time_created);
					INSERT INTO session_message VALUES
						('msg_03_api_u','ses_multi_api','user',1,1779012003000,1779012003000,'{"text":"API 2"}'),
						('msg_04_api_a','ses_multi_api','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API 2 reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}'),
						('msg_07_api_u','ses_multi_api','user',3,1779012007000,1779012007000,'{"text":"API 4"}'),
						('msg_08_api_a1','ses_multi_api','assistant',4,1779012008000,1779012008000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API 4 step 1"}],"tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012008000}}'),
						('msg_09_api_a2','ses_multi_api','assistant',5,1779012009000,1779012009000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API 4 step 2"}],"tokens":{"input":20,"output":60,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012009000}}');
				`)
				require.NoError(t, err)

				archive := dbtest.OpenTestDB(t)
				if policy != config.ArchiveContentFull {
					archive.SetArchiveContent(policy)
				}
				engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
					AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
					Machine:        "local",
					ArchiveContent: policy,
				})
				t.Cleanup(engine.Close)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				// Migrate to session_v2 (dropping API(2) and API(4), keeping CLI(1) and CLI(3)).
				_, err = conn.ExecContext(t.Context(), `
					CREATE TABLE session_v2 (
						id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
						directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
						time_idle INTEGER
					);
					INSERT INTO session_v2 VALUES ('ses_multi_api','project-a',NULL,'Multi step API','/workspace/project-a',1779012001000,1779012009500,1779012009500);
					CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
					INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
					DELETE FROM session_message WHERE session_id = 'ses_multi_api';
					INSERT INTO session_message VALUES
						('msg_01_cli_u','ses_multi_api','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
						('msg_02_cli_a','ses_multi_api','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":200,"cache":{"read":0,"write":0}},"cost":0.01}'),
						('msg_05_cli_u','ses_multi_api','user',3,1779012005000,1779012005000,'{"text":"CLI 3"}'),
						('msg_06_cli_a','ses_multi_api','assistant',4,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 3 reply"}],"tokens":{"input":100,"output":250,"cache":{"read":0,"write":0}},"cost":0.01}');
				`)
				require.NoError(t, err)
				if syncIntermediate {
					future1 := time.Now().Add(time.Second)
					require.NoError(t, os.Chtimes(dbPath, future1, future1))
					require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
				}

				// Revert CLI(3) (which also reverts trailing API(4)) and replace with CLI(5).
				_, err = conn.ExecContext(t.Context(), `
					DELETE FROM session_message WHERE id IN ('msg_05_cli_u','msg_06_cli_a');
					INSERT INTO session_message VALUES
						('msg_10_v2_u','ses_multi_api','user',3,1779012010000,1779012010000,'{"text":"Replacement"}'),
						('msg_11_v2_a','ses_multi_api','assistant',4,1779012011000,1779012011000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":40,"output":100,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012011000}}');
					UPDATE session_v2 SET time_updated = 1779012011000, time_idle = 1779012011000 WHERE id = 'ses_multi_api';
				`)
				require.NoError(t, err)
				future := time.Now().Add(2 * time.Second)
				require.NoError(t, os.Chtimes(dbPath, future, future))
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				after, err := archive.GetSessionFull(t.Context(), "opencode:ses_multi_api")
				require.NoError(t, err)
				assert.Equal(t, 6, after.MessageCount)
				assert.Equal(t, 3, after.UserMessageCount)
				assert.Equal(t, 450, after.TotalOutputTokens)
			})
		}
	}
}

func TestOpenCodeUsageOnlyCorruptTaskPartReplacementWithAppendedPromptCount(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			srcDB := seedOpenCodeV1ForUpgradeSync(t, dbPath)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			upgradeOpenCodeDBToV2(t, srcDB, false)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			// Replace the task part with {} (one malformed part) and append one prompt.
			_, err := srcDB.ExecContext(t.Context(), `
				UPDATE part SET data = '{}' WHERE id = 'prt_04a';
				INSERT INTO session_message VALUES
					('msg_07_u','ses_up','user',5,1779012011000,1779012011000,'{"text":"Follow-up"}');
				UPDATE session_v2 SET time_updated = 1779012011000, time_idle = 1779012011000 WHERE id = 'ses_up';
			`)
			require.NoError(t, err)
			future := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(dbPath, future, future))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_up")
			require.NoError(t, err)
			assert.Equal(t, 7, after.MessageCount)
			assert.Equal(t, 3, after.UserMessageCount)
			assert.Equal(t, 7300, after.TotalOutputTokens)
		})
	}
}

func TestOpenCodeFirstImportWithRecoverablePartCorruptionPreservesLegacyProvenance(t *testing.T) {
	t.Parallel()
	providers := []struct {
		name     string
		agent    parser.AgentType
		dbName   string
		idPrefix string
	}{
		{name: "opencode", agent: parser.AgentOpenCode, dbName: "opencode.db", idPrefix: "opencode:"},
		{name: "kilo", agent: parser.AgentKilo, dbName: "kilo.db", idPrefix: "kilo:"},
		{name: "mimocode", agent: parser.AgentMiMoCode, dbName: "mimocode.db", idPrefix: "mimocode:"},
		{name: "icodemate", agent: parser.AgentIcodemate, dbName: "icodemate.db", idPrefix: "icodemate:"},
	}
	for _, prov := range providers {
		for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(prov.name+"_"+string(policy), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				dbPath := filepath.Join(dir, prov.dbName)
				srcDB := seedOpenCodeV1ForUpgradeSync(t, dbPath)
				upgradeOpenCodeDBToV2(t, srcDB, false)
				// Corrupt prt_02a BEFORE the initial import (recoverable from session_message).
				_, err := srcDB.ExecContext(t.Context(), `UPDATE part SET data = '{bad' WHERE id = 'prt_02a'`)
				require.NoError(t, err)

				archive := dbtest.OpenTestDB(t)
				if policy != config.ArchiveContentFull {
					archive.SetArchiveContent(policy)
				}
				engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
					AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
					Machine:        "local",
					ArchiveContent: policy,
				})
				t.Cleanup(engine.Close)

				sessionID := prov.idPrefix + "ses_up"
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
				initial, err := archive.GetSessionFull(t.Context(), sessionID)
				require.NoError(t, err)
				require.NotNil(t, initial)
				assert.Equal(t, 7300, initial.TotalOutputTokens)
				assert.Equal(t, 6, initial.MessageCount)

				// Now corrupt the review and summary legacy messages.
				_, err = srcDB.ExecContext(t.Context(), `
					UPDATE message SET data = '{bad' WHERE id IN ('msg_04_review', 'msg_06_summary');
					UPDATE session_v2 SET time_updated = 1779012011000, time_idle = 1779012011000 WHERE id = 'ses_up';
				`)
				require.NoError(t, err)
				future := time.Now().Add(2 * time.Second)
				require.NoError(t, os.Chtimes(dbPath, future, future))
				require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

				after, err := archive.GetSessionFull(t.Context(), sessionID)
				require.NoError(t, err)
				require.NotNil(t, after)
				assert.Equal(t, 7300, after.TotalOutputTokens)
				assert.Equal(t, 6, after.MessageCount)
			})
		}
	}
}

func TestOpenCodeLateLegacyReviewSurvivesMixedMigrationAndLegacyDrop(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_late_rev', 'project-a', 'Late review', 1779012001000, 1779012004000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_cli_u', 'ses_late_rev', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
					('msg_02_cli_a', 'ses_late_rev', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"created":1779012002000}}', 1779012002000, 1779012002000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_late_rev', 'msg_01_cli_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_late_rev', 'msg_02_cli_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
				INSERT INTO session_message VALUES
					('msg_03_api_u','ses_late_rev','user',1,1779012003000,1779012003000,'{"text":"API 2"}'),
					('msg_04_api_a','ses_late_rev','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API 2 reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			before, err := archive.GetSessionFull(t.Context(), "opencode:ses_late_rev")
			require.NoError(t, err)
			assert.Equal(t, 4, before.MessageCount)
			assert.Equal(t, 450, before.TotalOutputTokens)

			// Append a late legacy /review (50 tokens) AFTER the last archived exchange,
			// then run OpenCode's mixed migration into session_v2 (retaining legacy tables).
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_05_rev_u', 'ses_late_rev', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012005000}}', 1779012005000, 1779012005000),
					('msg_06_rev_a', 'ses_late_rev', '{"role":"assistant","parentID":"msg_05_rev_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":20,"output":50,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"created":1779012006000}}', 1779012006000, 1779012006000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_05a', 'ses_late_rev', 'msg_05_rev_u', '{"type":"subtask","prompt":"Review late change","command":"review","agent":"review"}', 1779012005000, 1779012005000),
					('prt_06a', 'ses_late_rev', 'msg_06_rev_a', '{"type":"tool","callID":"call_late_rev","tool":"task","state":{"status":"completed","input":{"description":"review"},"output":"LGTM"}}', 1779012006000, 1779012006000);
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				INSERT INTO session_v2 VALUES ('ses_late_rev','project-a',NULL,'Late review','/workspace/project-a',1779012001000,1779012006000,1779012006000);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				DELETE FROM session_message WHERE session_id = 'ses_late_rev';
				INSERT INTO session_message VALUES
					('msg_01_cli_u','ses_late_rev','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
					('msg_02_cli_a','ses_late_rev','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}');
			`)
			require.NoError(t, err)
			t1 := time.Now().Add(time.Second)
			require.NoError(t, os.Chtimes(dbPath, t1, t1))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			mid, err := archive.GetSessionFull(t.Context(), "opencode:ses_late_rev")
			require.NoError(t, err)
			assert.Equal(t, 6, mid.MessageCount)
			assert.Equal(t, 500, mid.TotalOutputTokens)

			// Drop legacy tables and append one post-migration prompt.
			_, err = conn.ExecContext(t.Context(), `
				DROP TABLE part; DROP TABLE message; DROP TABLE session;
				INSERT INTO session_message VALUES
					('msg_07_v2_u','ses_late_rev','user',3,1779012007000,1779012007000,'{"text":"After drop"}');
				UPDATE session_v2 SET time_updated = 1779012007000, time_idle = 1779012007000 WHERE id = 'ses_late_rev';
			`)
			require.NoError(t, err)
			t2 := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(dbPath, t2, t2))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_late_rev")
			require.NoError(t, err)
			assert.Equal(t, 7, after.MessageCount)
			assert.Equal(t, 4, after.UserMessageCount)
			assert.Equal(t, 500, after.TotalOutputTokens)
		})
	}
}

func TestOpenCodePre295CLIUndoSyncedBetweenDeletionAndReplacement(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_undo_gap', 'project-a', 'Undo gap', 1779012001000, 1779012004000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_u', 'ses_undo_gap', '{"role":"user"}', 1779012001000, 1779012001000),
					('msg_02_a', 'ses_undo_gap', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":40,"output":100,"cache":{"read":0,"write":0}},"cost":0.005}', 1779012002000, 1779012002000),
					('msg_03_u', 'ses_undo_gap', '{"role":"user"}', 1779012003000, 1779012003000),
					('msg_04_a', 'ses_undo_gap', '{"role":"assistant","parentID":"msg_03_u","modelID":"claude-sonnet-4-5","tokens":{"input":80,"output":300,"cache":{"read":0,"write":0}},"cost":0.015}', 1779012004000, 1779012004000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_undo_gap', 'msg_01_u', '{"type":"text","text":"First"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_undo_gap', 'msg_02_a', '{"type":"text","text":"First reply"}', 1779012002000, 1779012002000),
					('prt_03a', 'ses_undo_gap', 'msg_03_u', '{"type":"text","text":"Second"}', 1779012003000, 1779012003000),
					('prt_04a', 'ses_undo_gap', 'msg_04_a', '{"type":"text","text":"Second reply"}', 1779012004000, 1779012004000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			// Simulate a pre-295 archive where SourceVersion was empty.
			require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
				_, execErr := tx.ExecContext(t.Context(),
					`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_undo_gap'`,
				)
				return execErr
			}))

			// Step 1 of OpenCode CLI undo: delete undone exchange before inserting replacement.
			_, err = conn.ExecContext(t.Context(), `
				DELETE FROM part WHERE message_id IN ('msg_03_u', 'msg_04_a');
				DELETE FROM message WHERE id IN ('msg_03_u', 'msg_04_a');
				UPDATE session SET time_updated = 1779012005000 WHERE id = 'ses_undo_gap';
			`)
			require.NoError(t, err)
			t1 := time.Now().Add(time.Second)
			require.NoError(t, os.Chtimes(dbPath, t1, t1))
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			// Step 2 of OpenCode CLI undo: insert replacement prompt + reply (80 tokens).
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_05_u', 'ses_undo_gap', '{"role":"user"}', 1779012006000, 1779012006000),
					('msg_06_a', 'ses_undo_gap', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}', 1779012007000, 1779012007000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_05a', 'ses_undo_gap', 'msg_05_u', '{"type":"text","text":"Replacement"}', 1779012006000, 1779012006000),
					('prt_06a', 'ses_undo_gap', 'msg_06_a', '{"type":"text","text":"Replacement reply"}', 1779012007000, 1779012007000);
				UPDATE session SET time_updated = 1779012007000 WHERE id = 'ses_undo_gap';
			`)
			require.NoError(t, err)
			t2 := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(dbPath, t2, t2))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_undo_gap")
			require.NoError(t, err)
			assert.Equal(t, 180, after.TotalOutputTokens)
			assert.Equal(t, 4, after.MessageCount)
		})
	}
}

func TestOpenCodePre295ProjectionOnlyRefreshWithPostUpgradeTurnsAllowsPostDropRevert(t *testing.T) {
	t.Parallel()
	for _, hashKind := range []string{"child_digest_no_parts", "v2_hash"} {
		for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(hashKind+"_"+string(policy), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				dbPath := filepath.Join(dir, "opencode.db")
				srcDB := seedOpenCodeV1ForUpgradeSync(t, dbPath)
				upgradeOpenCodeDBToV2(t, srcDB, false)
				// Add two post-upgrade turns: one retained prompt (7th msg) and one
				// exchange (8th & 9th msgs, 100 tok) that will later be reverted.
				_, err := srcDB.ExecContext(t.Context(), `
					INSERT INTO session_message VALUES
						('msg_07_u','ses_up','user',5,1779012011000,1779012011000,'{"text":"Keep post-upgrade prompt"}'),
						('msg_08_u','ses_up','user',6,1779012012000,1779012012000,'{"text":"Revert me"}'),
						('msg_09_a','ses_up','assistant',7,1779012013000,1779012013000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Reverted reply"}],"tokens":{"input":40,"output":100,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012013000}}');
					UPDATE session_v2 SET time_updated = 1779012013000, time_idle = 1779012013000 WHERE id = 'ses_up';
				`)
				require.NoError(t, err)

				// First sync from a v2-only copy (projection-only) to build the exact
				// pre-295 projection-only archive state, then point at the v2+v1 DB.
				projDir := t.TempDir()
				projPath := filepath.Join(projDir, "opencode.db")
				projDB := seedOpenCodeV1ForUpgradeSync(t, projPath)
				upgradeOpenCodeDBToV2(t, projDB, true)
				_, err = projDB.ExecContext(t.Context(), `
					INSERT INTO session_message VALUES
						('msg_07_u','ses_up','user',5,1779012011000,1779012011000,'{"text":"Keep post-upgrade prompt"}'),
						('msg_08_u','ses_up','user',6,1779012012000,1779012012000,'{"text":"Revert me"}'),
						('msg_09_a','ses_up','assistant',7,1779012013000,1779012013000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Reverted reply"}],"tokens":{"input":40,"output":100,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012013000}}');
					UPDATE session_v2 SET time_updated = 1779012013000, time_idle = 1779012013000 WHERE id = 'ses_up';
				`)
				require.NoError(t, err)

				archive := dbtest.OpenTestDB(t)
				if policy != config.ArchiveContentFull {
					archive.SetArchiveContent(policy)
				}
				seedEngine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
					AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {projDir}},
					Machine:        "local",
					ArchiveContent: policy,
				})
				t.Cleanup(seedEngine.Close)
				require.Equal(t, 1, seedEngine.SyncAll(t.Context(), nil).Synced)

				storedHash := "opencode-v2:0000000000000000000000000000000000000000000000000000000000000000"
				if hashKind == "child_digest_no_parts" {
					storedHash = "opencode-child:v1:1779012013000:1779012013000:7:0:0:digest"
				}
				require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
					_, execErr := tx.ExecContext(t.Context(),
						`UPDATE sessions SET source_version = '', data_version = 294, file_path = ?, file_hash = ? WHERE id = 'opencode:ses_up'`,
						dbPath+"#ses_up", storedHash,
					)
					return execErr
				}))

				engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
					AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
					Machine:        "local",
					ArchiveContent: policy,
				})
				t.Cleanup(engine.Close)

				// Refresh against the upgraded v2+v1 DB.
				t1 := time.Now().Add(time.Second)
				require.NoError(t, os.Chtimes(dbPath, t1, t1))
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
				refreshed, err := archive.GetSessionFull(t.Context(), "opencode:ses_up")
				require.NoError(t, err)
				assert.Equal(t, 7400, refreshed.TotalOutputTokens)
				assert.Equal(t, 9, refreshed.MessageCount)

				// Drop legacy tables and revert the last exchange.
				_, err = srcDB.ExecContext(t.Context(), `
					DROP TABLE part; DROP TABLE message; DROP TABLE session;
					DELETE FROM session_message WHERE id IN ('msg_08_u', 'msg_09_a');
					UPDATE session_v2 SET time_updated = 1779012014000, time_idle = 1779012014000 WHERE id = 'ses_up';
				`)
				require.NoError(t, err)
				t2 := time.Now().Add(2 * time.Second)
				require.NoError(t, os.Chtimes(dbPath, t2, t2))
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				after, err := archive.GetSessionFull(t.Context(), "opencode:ses_up")
				require.NoError(t, err)
				assert.Equal(t, 7300, after.TotalOutputTokens)
				assert.Equal(t, 7, after.MessageCount)
			})
		}
	}
}

func TestOpenCodeDropLegacyTablesAndCommitPostUpgradeRevertWithoutReplacement(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			srcDB := seedOpenCodeV1ForUpgradeSync(t, dbPath)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			upgradeOpenCodeDBToV2(t, srcDB, false)
			_, err := srcDB.ExecContext(t.Context(), `
				INSERT INTO session_message VALUES
					('msg_07_u','ses_up','user',5,1779012011000,1779012011000,'{"text":"Post-upgrade"}'),
					('msg_08_a','ses_up','assistant',6,1779012012000,1779012012000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Post-upgrade reply"}],"tokens":{"input":40,"output":100,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012012000}}');
				UPDATE session_v2 SET time_updated = 1779012012000, time_idle = 1779012012000 WHERE id = 'ses_up';
			`)
			require.NoError(t, err)
			t1 := time.Now().Add(time.Second)
			require.NoError(t, os.Chtimes(dbPath, t1, t1))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			before, err := archive.GetSessionFull(t.Context(), "opencode:ses_up")
			require.NoError(t, err)
			assert.Equal(t, 7400, before.TotalOutputTokens)
			assert.Equal(t, 8, before.MessageCount)

			// Drop legacy tables AND commit a post-upgrade revert WITHOUT replacement.
			_, err = srcDB.ExecContext(t.Context(), `
				DROP TABLE part; DROP TABLE message; DROP TABLE session;
				DELETE FROM session_message WHERE id IN ('msg_07_u', 'msg_08_a');
				UPDATE session_v2 SET time_updated = 1779012013000, time_idle = 1779012013000 WHERE id = 'ses_up';
			`)
			require.NoError(t, err)
			t2 := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(dbPath, t2, t2))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_up")
			require.NoError(t, err)
			assert.Equal(t, 7300, after.TotalOutputTokens)
			assert.Equal(t, 6, after.MessageCount)
		})
	}
}

func TestOpenCodeCompletedLegacyCompactionWithoutReviewDropAndAppendCountsMatch(t *testing.T) {
	t.Parallel()
	providers := []struct {
		name     string
		agent    parser.AgentType
		dbName   string
		idPrefix string
	}{
		{name: "opencode", agent: parser.AgentOpenCode, dbName: "opencode.db", idPrefix: "opencode:"},
		{name: "kilo", agent: parser.AgentKilo, dbName: "kilo.db", idPrefix: "kilo:"},
		{name: "mimocode", agent: parser.AgentMiMoCode, dbName: "mimocode.db", idPrefix: "mimocode:"},
		{name: "icodemate", agent: parser.AgentIcodemate, dbName: "icodemate.db", idPrefix: "icodemate:"},
	}
	for _, prov := range providers {
		for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(prov.name+"_"+string(policy), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				dbPath := filepath.Join(dir, prov.dbName)
				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
					INSERT INTO session (id, project_id, title, time_created, time_updated)
						VALUES ('ses_comp', 'project-a', 'Compaction only', 1779012001000, 1779012006000);
					INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
						('msg_01_user', 'ses_comp', '{"role":"user"}', 1779012001000, 1779012001000),
						('msg_02_asst', 'ses_comp', '{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}', 1779012002000, 1779012002000),
						('msg_05_compact', 'ses_comp', '{"role":"user"}', 1779012005000, 1779012005000),
						('msg_06_summary', 'ses_comp', '{"role":"assistant","parentID":"msg_05_compact","summary":true,"finish":"stop","modelID":"claude-sonnet-4-5","tokens":{"input":500,"output":6000,"cache":{"read":0,"write":0}},"cost":0.40}', 1779012006000, 1779012006000);
					INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
						('prt_01a', 'ses_comp', 'msg_01_user', '{"type":"text","text":"Check repo"}', 1779012001000, 1779012001000),
						('prt_01b', 'ses_comp', 'msg_01_user', '{"type":"text","text":"Reminder A","synthetic":true}', 1779012001001, 1779012001001),
						('prt_02a', 'ses_comp', 'msg_02_asst', '{"type":"text","text":"Initial answer"}', 1779012002000, 1779012002000),
						('prt_05a', 'ses_comp', 'msg_05_compact', '{"type":"compaction","auto":true}', 1779012005000, 1779012005000),
						('prt_06a', 'ses_comp', 'msg_06_summary', '{"type":"text","text":"Compacted summary"}', 1779012006000, 1779012006000);
				`)
				require.NoError(t, err)

				archive := dbtest.OpenTestDB(t)
				if policy != config.ArchiveContentFull {
					archive.SetArchiveContent(policy)
				}
				engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
					AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
					Machine:        "local",
					ArchiveContent: policy,
				})
				t.Cleanup(engine.Close)

				sessionID := prov.idPrefix + "ses_comp"
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				// Upgrade to v2, drop legacy tables, and append one post-upgrade exchange.
				_, err = conn.ExecContext(t.Context(), `
					CREATE TABLE session_v2 (
						id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
						directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
						time_idle INTEGER
					);
					INSERT INTO session_v2 VALUES ('ses_comp','project-a',NULL,'Compaction only','/workspace/project-a',1779012001000,1779012012000,1779012012000);
					CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
					INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
					CREATE TABLE session_message (
						id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
						type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
						time_updated INTEGER NOT NULL, data TEXT NOT NULL
					);
					CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
					CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
					CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
					CREATE INDEX session_message_time_created_idx ON session_message(time_created);
					INSERT INTO session_message VALUES
						('msg_01_user','ses_comp','user',1,1779012001000,1779012001000,'{"text":"Check repo"}'),
						('msg_01_synth','ses_comp','synthetic',2,1779012001000,1779012001000,'{"text":"Reminder A"}'),
						('msg_02_asst','ses_comp','assistant',3,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Initial answer"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}'),
						('msg_05_compact','ses_comp','compaction',4,1779012005000,1779012006000,'{"status":"completed","summary":"Compacted summary"}'),
						('msg_07_u','ses_comp','user',5,1779012011000,1779012011000,'{"text":"Follow up"}'),
						('msg_08_a','ses_comp','assistant',6,1779012012000,1779012012000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Follow up reply"}],"tokens":{"input":40,"output":100,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012012000}}');
					DROP TABLE part; DROP TABLE message; DROP TABLE session;
				`)
				require.NoError(t, err)
				future := time.Now().Add(2 * time.Second)
				require.NoError(t, os.Chtimes(dbPath, future, future))
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				after, err := archive.GetSessionFull(t.Context(), sessionID)
				require.NoError(t, err)
				assert.Equal(t, 6, after.MessageCount)
				assert.Equal(t, 2, after.UserMessageCount)
				assert.Equal(t, 6400, after.TotalOutputTokens)
			})
		}
	}
}

func TestOpenCodeUnansweredAPIPromptBetweenCLIExchangesSurvivesFinalCLIRevert(t *testing.T) {
	t.Parallel()
	for _, syncIntermediate := range []bool{true, false} {
		for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			name := string(policy)
			if syncIntermediate {
				name += "_two_step"
			} else {
				name += "_one_step"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				dbPath := filepath.Join(dir, "opencode.db")
				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
				require.NoError(t, err)
				// CLI(1) -> unanswered API prompt -> CLI(2).
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
					INSERT INTO session (id, project_id, title, time_created, time_updated)
						VALUES ('ses_unans', 'project-a', 'Unanswered API', 1779012001000, 1779012005000);
					INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
						('msg_01_cli_u', 'ses_unans', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
						('msg_02_cli_a', 'ses_unans', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":100,"output":200,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"created":1779012002000}}', 1779012002000, 1779012002000),
						('msg_04_cli_u', 'ses_unans', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012004000}}', 1779012004000, 1779012004000),
						('msg_05_cli_a', 'ses_unans', '{"role":"assistant","parentID":"msg_04_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":50,"output":100,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"created":1779012005000}}', 1779012005000, 1779012005000);
					INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
						('prt_01a', 'ses_unans', 'msg_01_cli_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
						('prt_02a', 'ses_unans', 'msg_02_cli_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
						('prt_04a', 'ses_unans', 'msg_04_cli_u', '{"type":"text","text":"CLI 2"}', 1779012004000, 1779012004000),
						('prt_05a', 'ses_unans', 'msg_05_cli_a', '{"type":"text","text":"CLI 2 reply"}', 1779012005000, 1779012005000);
					CREATE TABLE session_message (
						id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
						type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
						time_updated INTEGER NOT NULL, data TEXT NOT NULL
					);
					CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
					CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
					CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
					CREATE INDEX session_message_time_created_idx ON session_message(time_created);
					INSERT INTO session_message VALUES
						('msg_03_api_u','ses_unans','user',1,1779012003000,1779012003000,'{"text":"Unanswered API prompt"}');
				`)
				require.NoError(t, err)

				archive := dbtest.OpenTestDB(t)
				if policy != config.ArchiveContentFull {
					archive.SetArchiveContent(policy)
				}
				engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
					AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
					Machine:        "local",
					ArchiveContent: policy,
				})
				t.Cleanup(engine.Close)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				// Migrate to session_v2 (deleting the unanswered API prompt).
				_, err = conn.ExecContext(t.Context(), `
					CREATE TABLE session_v2 (
						id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
						directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
						time_idle INTEGER
					);
					INSERT INTO session_v2 VALUES ('ses_unans','project-a',NULL,'Unanswered API','/workspace/project-a',1779012001000,1779012005500,1779012005500);
					CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
					INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
					DELETE FROM session_message WHERE session_id = 'ses_unans';
					INSERT INTO session_message VALUES
						('msg_01_cli_u','ses_unans','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
						('msg_02_cli_a','ses_unans','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":200,"cache":{"read":0,"write":0}},"cost":0.01}'),
						('msg_04_cli_u','ses_unans','user',3,1779012004000,1779012004000,'{"text":"CLI 2"}'),
						('msg_05_cli_a','ses_unans','assistant',4,1779012005000,1779012005000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 2 reply"}],"tokens":{"input":50,"output":100,"cache":{"read":0,"write":0}},"cost":0.005}');
				`)
				require.NoError(t, err)
				if syncIntermediate {
					t1 := time.Now().Add(time.Second)
					require.NoError(t, os.Chtimes(dbPath, t1, t1))
					require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
				}

				// Revert the final CLI exchange (CLI 2) and add a replacement exchange.
				_, err = conn.ExecContext(t.Context(), `
					DELETE FROM session_message WHERE id IN ('msg_04_cli_u', 'msg_05_cli_a');
					INSERT INTO session_message VALUES
						('msg_06_v2_u','ses_unans','user',3,1779012006000,1779012006000,'{"text":"Replacement"}'),
						('msg_07_v2_a','ses_unans','assistant',4,1779012007000,1779012007000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}},"cost":0.003,"time":{"streamed":1779012007000}}');
					UPDATE session_v2 SET time_updated = 1779012007000, time_idle = 1779012007000 WHERE id = 'ses_unans';
				`)
				require.NoError(t, err)
				t2 := time.Now().Add(2 * time.Second)
				require.NoError(t, os.Chtimes(dbPath, t2, t2))
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				after, err := archive.GetSessionFull(t.Context(), "opencode:ses_unans")
				require.NoError(t, err)
				assert.Equal(t, 5, after.MessageCount)
				assert.Equal(t, 3, after.UserMessageCount)
				assert.Equal(t, 250, after.TotalOutputTokens)
			})
		}
	}
}

func TestOpenCodeMixedMigrationToolChangeNoticeCountsMatchBeforeAndAfterPartialRevert(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_notice', 'project-a', 'Tool notice', 1779012001000, 1779012006000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_cli_u', 'ses_notice', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
					('msg_02_cli_a', 'ses_notice', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":100,"output":200,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"created":1779012002000}}', 1779012002000, 1779012002000),
					('msg_05_cli_u', 'ses_notice', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012005000}}', 1779012005000, 1779012005000),
					('msg_06_cli_a', 'ses_notice', '{"role":"assistant","parentID":"msg_05_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":50,"output":100,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"created":1779012006000}}', 1779012006000, 1779012006000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_notice', 'msg_01_cli_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_notice', 'msg_02_cli_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
					('prt_05a', 'ses_notice', 'msg_05_cli_u', '{"type":"text","text":"CLI 3"}', 1779012005000, 1779012005000),
					('prt_06a', 'ses_notice', 'msg_06_cli_a', '{"type":"text","text":"CLI 3 reply"}', 1779012006000, 1779012006000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
				INSERT INTO session_message VALUES
					('msg_03_api_u','ses_notice','user',1,1779012003000,1779012003000,'{"text":"API 2"}'),
					('msg_04_api_a','ses_notice','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API 2 reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			// Migrate to session_v2 (deleting API 2, inserting producer tool-change notice).
			_, err = conn.ExecContext(t.Context(), `
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				INSERT INTO session_v2 VALUES ('ses_notice','project-a',NULL,'Tool notice','/workspace/project-a',1779012001000,1779012006500,1779012006500);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				DELETE FROM session_message WHERE session_id = 'ses_notice';
				INSERT INTO session_message VALUES
					('msg_01_cli_u','ses_notice','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
					('msg_02_cli_a','ses_notice','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":200,"cache":{"read":0,"write":0}},"cost":0.01}'),
					('msg_05_cli_u','ses_notice','user',3,1779012005000,1779012005000,'{"text":"CLI 3"}'),
					('msg_06_cli_a','ses_notice','assistant',4,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 3 reply"}],"tokens":{"input":50,"output":100,"cache":{"read":0,"write":0}},"cost":0.005}'),
					('msg_tool_notice','ses_notice','system',5,1779012006000,1779012006000,'{"text":"This session was migrated from an older version of OpenCode. Tool names have changed."}');
			`)
			require.NoError(t, err)
			t1 := time.Now().Add(time.Second)
			require.NoError(t, os.Chtimes(dbPath, t1, t1))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			mid, err := archive.GetSessionFull(t.Context(), "opencode:ses_notice")
			require.NoError(t, err)
			assert.Equal(t, 7, mid.MessageCount)
			assert.Equal(t, 3, mid.UserMessageCount)
			assert.Equal(t, 450, mid.TotalOutputTokens)

			// Partial revert of CLI 3 (and tool notice after it) + replacement exchange.
			_, err = conn.ExecContext(t.Context(), `
				DELETE FROM session_message WHERE id IN ('msg_05_cli_u', 'msg_06_cli_a', 'msg_tool_notice');
				INSERT INTO session_message VALUES
					('msg_07_v2_u','ses_notice','user',3,1779012007000,1779012007000,'{"text":"Replacement"}'),
					('msg_08_v2_a','ses_notice','assistant',4,1779012008000,1779012008000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004,"time":{"streamed":1779012008000}}');
				UPDATE session_v2 SET time_updated = 1779012008000, time_idle = 1779012008000 WHERE id = 'ses_notice';
			`)
			require.NoError(t, err)
			t2 := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(dbPath, t2, t2))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_notice")
			require.NoError(t, err)
			assert.Equal(t, 6, after.MessageCount)
			assert.Equal(t, 3, after.UserMessageCount)
			assert.Equal(t, 430, after.TotalOutputTokens)
		})
	}
}

func TestOpenCodeDeleteRestoreReviewPromptPartDoesNotDoubleCount(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			srcDB := seedOpenCodeV1ForUpgradeSync(t, dbPath)
			upgradeOpenCodeDBToV2(t, srcDB, false)
			_, err := srcDB.ExecContext(t.Context(), `
				INSERT INTO session_message VALUES
					('msg_07_u','ses_up','user',5,1779012011000,1779012011000,'{"text":"Post-upgrade"}'),
					('msg_08_a','ses_up','assistant',6,1779012012000,1779012012000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Post-upgrade reply"}],"tokens":{"input":40,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012012000}}');
				UPDATE session_v2 SET time_updated = 1779012012000, time_idle = 1779012012000 WHERE id = 'ses_up';
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)

			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			initial, err := archive.GetSessionFull(t.Context(), "opencode:ses_up")
			require.NoError(t, err)
			assert.Equal(t, 8, initial.MessageCount)
			assert.Equal(t, 3, initial.UserMessageCount)

			// Delete the review prompt part and sync.
			_, err = srcDB.ExecContext(t.Context(), `
				DELETE FROM part WHERE id = 'prt_03a';
				UPDATE session_v2 SET time_updated = 1779012013000, time_idle = 1779012013000 WHERE id = 'ses_up';
			`)
			require.NoError(t, err)
			t1 := time.Now().Add(time.Second)
			require.NoError(t, os.Chtimes(dbPath, t1, t1))
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			mid, err := archive.GetSessionFull(t.Context(), "opencode:ses_up")
			require.NoError(t, err)
			assert.Equal(t, 8, mid.MessageCount)
			assert.Equal(t, 3, mid.UserMessageCount)

			// Restore the review prompt part and append another prompt.
			_, err = srcDB.ExecContext(t.Context(), `
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_03a', 'ses_up', 'msg_03_subtask', '{"type":"subtask","prompt":"Review the diff","command":"review","agent":"review"}', 1779012003000, 1779012003000);
				INSERT INTO session_message VALUES
					('msg_09_u','ses_up','user',7,1779012014000,1779012014000,'{"text":"Another prompt"}');
				UPDATE session_v2 SET time_updated = 1779012014000, time_idle = 1779012014000 WHERE id = 'ses_up';
			`)
			require.NoError(t, err)
			t2 := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(dbPath, t2, t2))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_up")
			require.NoError(t, err)
			assert.Equal(t, 9, after.MessageCount)
			assert.Equal(t, 4, after.UserMessageCount)
			assert.Equal(t, 7450, after.TotalOutputTokens)
		})
	}
}

func TestOpenCodeSecondCompactionContainingPriorSummaryPreservesBothUsages(t *testing.T) {
	t.Parallel()
	providers := []struct {
		name     string
		agent    parser.AgentType
		dbName   string
		idPrefix string
	}{
		{name: "opencode", agent: parser.AgentOpenCode, dbName: "opencode.db", idPrefix: "opencode:"},
		{name: "kilo", agent: parser.AgentKilo, dbName: "kilo.db", idPrefix: "kilo:"},
		{name: "mimocode", agent: parser.AgentMiMoCode, dbName: "mimocode.db", idPrefix: "mimocode:"},
		{name: "icodemate", agent: parser.AgentIcodemate, dbName: "icodemate.db", idPrefix: "icodemate:"},
	}
	variants := []struct {
		name            string
		secondOutTokens int
		secondCost      float64
		wantTotalTokens int
		wantCostMin     float64
	}{
		{name: "larger_second", secondOutTokens: 6500, secondCost: 0.45, wantTotalTokens: 12800, wantCostMin: 0.85},
		{name: "smaller_second", secondOutTokens: 200, secondCost: 0.02, wantTotalTokens: 6500, wantCostMin: 0.43},
	}
	for _, prov := range providers {
		for _, v := range variants {
			for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
				t.Run(prov.name+"_"+v.name+"_"+string(policy), func(t *testing.T) {
					t.Parallel()
					dir := t.TempDir()
					dbPath := filepath.Join(dir, prov.dbName)
					conn, err := sql.Open("sqlite3", dbPath)
					require.NoError(t, err)
					t.Cleanup(func() { _ = conn.Close() })
					_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
					require.NoError(t, err)
					_, err = conn.ExecContext(t.Context(), `
						INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
						INSERT INTO session (id, project_id, title, time_created, time_updated)
							VALUES ('ses_comp2', 'project-a', 'Two compactions', 1779012001000, 1779012006000);
						INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
							('msg_01_user', 'ses_comp2', '{"role":"user"}', 1779012001000, 1779012001000),
							('msg_02_asst', 'ses_comp2', '{"role":"assistant","parentID":"msg_01_user","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}', 1779012002000, 1779012002000),
							('msg_05_compact', 'ses_comp2', '{"role":"user"}', 1779012005000, 1779012005000),
							('msg_06_summary', 'ses_comp2', '{"role":"assistant","parentID":"msg_05_compact","summary":true,"finish":"stop","modelID":"claude-sonnet-4-5","tokens":{"input":500,"output":6000,"cache":{"read":0,"write":0}},"cost":0.40}', 1779012006000, 1779012006000);
						INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
							('prt_01a', 'ses_comp2', 'msg_01_user', '{"type":"text","text":"Check repo"}', 1779012001000, 1779012001000),
							('prt_02a', 'ses_comp2', 'msg_02_asst', '{"type":"text","text":"Initial answer"}', 1779012002000, 1779012002000),
							('prt_02b', 'ses_comp2', 'msg_02_asst', '{"type":"step-finish","cost":0.0135}', 1779012002001, 1779012002001),
							('prt_05a', 'ses_comp2', 'msg_05_compact', '{"type":"compaction","auto":true}', 1779012005000, 1779012005000),
							('prt_06a', 'ses_comp2', 'msg_06_summary', '{"type":"text","text":"Compacted summary"}', 1779012006000, 1779012006000),
							('prt_06b', 'ses_comp2', 'msg_06_summary', '{"type":"step-finish","cost":0.40}', 1779012006001, 1779012006001);
					`)
					require.NoError(t, err)

					archive := dbtest.OpenTestDB(t)
					if policy != config.ArchiveContentFull {
						archive.SetArchiveContent(policy)
					}
					engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
						AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
						Machine:        "local",
						ArchiveContent: policy,
					})
					t.Cleanup(engine.Close)

					sessionID := prov.idPrefix + "ses_comp2"
					require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

					// Upgrade to v2, drop legacy tables, and append a second compaction
					// whose summary contains the first summary's text.
					secondData := fmt.Sprintf(
						`{"status":"completed","summary":"Updated recap:\nCompacted summary\nExtra notes","model":{"id":"claude-sonnet-4-5"},"tokens":{"input":500,"output":%d,"cache":{"read":0,"write":0}},"cost":%.4f}`,
						v.secondOutTokens, v.secondCost,
					)
					_, err = conn.ExecContext(t.Context(), `
						CREATE TABLE session_v2 (
							id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
							directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
							time_idle INTEGER
						);
						INSERT INTO session_v2 VALUES ('ses_comp2','project-a',NULL,'Two compactions','/workspace/project-a',1779012001000,1779012012000,1779012012000);
						CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
						INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
						CREATE TABLE session_message (
							id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
							type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
							time_updated INTEGER NOT NULL, data TEXT NOT NULL
						);
						CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
						CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
						CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
						CREATE INDEX session_message_time_created_idx ON session_message(time_created);
						INSERT INTO session_message VALUES
							('msg_01_user','ses_comp2','user',1,1779012001000,1779012001000,'{"text":"Check repo"}'),
							('msg_02_asst','ses_comp2','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Initial answer"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.0135}'),
							('msg_05_compact','ses_comp2','compaction',3,1779012005000,1779012006000,'{"status":"completed","summary":"Compacted summary"}'),
							('msg_09_compact2','ses_comp2','compaction',4,1779012011000,1779012012000,?);
						DROP TABLE part; DROP TABLE message; DROP TABLE session;
					`, secondData)
					require.NoError(t, err)
					future := time.Now().Add(2 * time.Second)
					require.NoError(t, os.Chtimes(dbPath, future, future))
					require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

					after, err := archive.GetSessionFull(t.Context(), sessionID)
					require.NoError(t, err)
					assert.Equal(t, v.wantTotalTokens, after.TotalOutputTokens)
					assert.Equal(t, 5, after.MessageCount)

					msgs, err := archive.GetAllMessages(t.Context(), sessionID)
					require.NoError(t, err)
					var totalCost float64
					for _, m := range msgs {
						if len(m.TokenUsage) == 0 {
							continue
						}
						u := usagefacts.ParseTokenUsage(string(m.TokenUsage))
						if u.RecordedCostMicrodollars != nil {
							totalCost += float64(*u.RecordedCostMicrodollars) / 1e6
						}
					}
					assert.GreaterOrEqual(t, totalCost, v.wantCostMin)
				})
			}
		}
	}
}

func TestOpenCodePre295ProjectionOnlyV2HashRevertBeforeFirstRefreshDoesNotResurrect(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			srcDB := seedOpenCodeV1ForUpgradeSync(t, dbPath)
			upgradeOpenCodeDBToV2(t, srcDB, false)
			// Build a v294 projection-only archive containing a 100-token post-upgrade
			// exchange with an opencode-v2: hash, then revert that exchange BEFORE the
			// first v295 refresh.
			projDir := t.TempDir()
			projPath := filepath.Join(projDir, "opencode.db")
			projDB := seedOpenCodeV1ForUpgradeSync(t, projPath)
			upgradeOpenCodeDBToV2(t, projDB, true)
			_, err := projDB.ExecContext(t.Context(), `
				INSERT INTO session_message VALUES
					('msg_07_u','ses_up','user',5,1779012011000,1779012011000,'{"text":"Revert me"}'),
					('msg_08_a','ses_up','assistant',6,1779012012000,1779012012000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Reverted reply"}],"tokens":{"input":40,"output":100,"cache":{"read":0,"write":0}},"cost":0.005,"time":{"streamed":1779012012000}}');
				UPDATE session_v2 SET time_updated = 1779012012000, time_idle = 1779012012000 WHERE id = 'ses_up';
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			seedEngine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {projDir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(seedEngine.Close)
			require.Equal(t, 1, seedEngine.SyncAll(t.Context(), nil).Synced)

			require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
				_, execErr := tx.ExecContext(t.Context(),
					`UPDATE sessions SET source_version = '', data_version = 294, file_path = ?, file_hash = 'opencode-v2:0000000000000000000000000000000000000000000000000000000000000000' WHERE id = 'opencode:ses_up'`,
					dbPath+"#ses_up",
				)
				return execErr
			}))

			// Source DB has msg_07_u / msg_08_a already reverted before first v295 sync.
			_, err = srcDB.ExecContext(t.Context(), `
				UPDATE session_v2 SET time_updated = 1779012013000, time_idle = 1779012013000 WHERE id = 'ses_up';
			`)
			require.NoError(t, err)

			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_up")
			require.NoError(t, err)
			assert.Equal(t, 7300, after.TotalOutputTokens)
			assert.Equal(t, 6, after.MessageCount)
		})
	}
}

func TestOpenCodePre295CLIUndoWithMissingPartDoesNotResurrect(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			// 4 CLI messages with only 3 part rows (msg_04_a is usage-only without a part)
			// plus an empty session_message table (1.18.25 schema).
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_undo3', 'project-a', 'CLI undo missing part', 1779012001000, 1779012004000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_u', 'ses_undo3', '{"role":"user"}', 1779012001000, 1779012001000),
					('msg_02_a', 'ses_undo3', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":50,"output":100,"cache":{"read":0,"write":0}},"cost":0.005}', 1779012002000, 1779012002000),
					('msg_03_u', 'ses_undo3', '{"role":"user"}', 1779012003000, 1779012003000),
					('msg_04_a', 'ses_undo3', '{"role":"assistant","parentID":"msg_03_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.015}', 1779012004000, 1779012004000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_undo3', 'msg_01_u', '{"type":"text","text":"First prompt"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_undo3', 'msg_02_a', '{"type":"text","text":"First reply"}', 1779012002000, 1779012002000),
					('prt_03a', 'ses_undo3', 'msg_03_u', '{"type":"text","text":"Second prompt"}', 1779012003000, 1779012003000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			// Simulate pre-295 archive state.
			require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
				_, execErr := tx.ExecContext(t.Context(),
					`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_undo3'`,
				)
				return execErr
			}))

			// Step 1: CLI undo deletes msg_03_u and msg_04_a; sync between deletion and replacement.
			_, err = conn.ExecContext(t.Context(), `
				DELETE FROM part WHERE message_id IN ('msg_03_u', 'msg_04_a');
				DELETE FROM message WHERE id IN ('msg_03_u', 'msg_04_a');
				UPDATE session SET time_updated = 1779012005000 WHERE id = 'ses_undo3';
			`)
			require.NoError(t, err)
			t1 := time.Now().Add(time.Second)
			require.NoError(t, os.Chtimes(dbPath, t1, t1))
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			// Step 2: Replacement CLI exchange (80 output tokens -> total 180).
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_05_u', 'ses_undo3', '{"role":"user"}', 1779012006000, 1779012006000),
					('msg_06_a', 'ses_undo3', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}', 1779012007000, 1779012007000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_05a', 'ses_undo3', 'msg_05_u', '{"type":"text","text":"Replacement prompt"}', 1779012006000, 1779012006000),
					('prt_06a', 'ses_undo3', 'msg_06_a', '{"type":"text","text":"Replacement reply"}', 1779012007000, 1779012007000);
				UPDATE session SET time_updated = 1779012007000 WHERE id = 'ses_undo3';
			`)
			require.NoError(t, err)
			t2 := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(dbPath, t2, t2))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_undo3")
			require.NoError(t, err)
			assert.Equal(t, 4, after.MessageCount)
			assert.Equal(t, 2, after.UserMessageCount)
			assert.Equal(t, 180, after.TotalOutputTokens)
		})
	}
}

func TestOpenCodePre295MixedReviewAndAPIMigrationPreservesPromptCounts(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			// Mixed 1.18.25 session: CLI exchange + /review subtask turn + API exchange.
			// First seed WITHOUT the subtask part to produce the exact v294 archive
			// (5 messages, 2 user prompts — v294 skipped subtask parts).
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_rev_api', 'project-a', 'Review + API', 1779012001000, 1779012006000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_cli_u', 'ses_rev_api', '{"role":"user"}', 1779012001000, 1779012001000),
					('msg_02_cli_a', 'ses_rev_api', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}', 1779012002000, 1779012002000),
					('msg_03_subtask', 'ses_rev_api', '{"role":"user"}', 1779012003000, 1779012003000),
					('msg_04_review', 'ses_rev_api', '{"role":"assistant","parentID":"msg_03_subtask","modelID":"claude-sonnet-4-5","tokens":{"input":200,"output":1000,"cache":{"read":0,"write":0}},"cost":0.065}', 1779012004000, 1779012004000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_rev_api', 'msg_01_cli_u', '{"type":"text","text":"CLI prompt"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_rev_api', 'msg_02_cli_a', '{"type":"text","text":"CLI reply"}', 1779012002000, 1779012002000),
					('prt_04a', 'ses_rev_api', 'msg_04_review', '{"type":"tool","callID":"call_rev","tool":"task","state":{"status":"completed","input":{"description":"review"},"output":"Looks good"}}', 1779012004000, 1779012004000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
				INSERT INTO session_message VALUES
					('msg_05_api_u','ses_rev_api','user',1,1779012005000,1779012005000,'{"text":"API prompt"}'),
					('msg_06_api_a','ses_rev_api','assistant',2,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012006000}}');
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			before, err := archive.GetSessionFull(t.Context(), "opencode:ses_rev_api")
			require.NoError(t, err)
			require.Equal(t, 5, before.MessageCount)
			require.Equal(t, 2, before.UserMessageCount)

			// Mark archive as v294 (empty source_version).
			require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
				_, execErr := tx.ExecContext(t.Context(),
					`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_rev_api'`,
				)
				return execErr
			}))

			// Restore the /review subtask part (which existed in v294 DB but v294 skipped)
			// and migrate to session_v2 (dropping the API exchange from session_message).
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_03a', 'ses_rev_api', 'msg_03_subtask', '{"type":"subtask","prompt":"Review the diff","command":"review","agent":"review"}', 1779012003000, 1779012003000);
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				INSERT INTO session_v2 VALUES ('ses_rev_api','project-a',NULL,'Review + API','/workspace/project-a',1779012001000,1779012007000,1779012007000);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				DELETE FROM session_message WHERE session_id = 'ses_rev_api';
				INSERT INTO session_message VALUES
					('msg_01_cli_u','ses_rev_api','user',1,1779012001000,1779012001000,'{"text":"CLI prompt"}'),
					('msg_02_cli_a','ses_rev_api','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}');
			`)
			require.NoError(t, err)
			t1 := time.Now().Add(time.Second)
			require.NoError(t, os.Chtimes(dbPath, t1, t1))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_rev_api")
			require.NoError(t, err)
			assert.Equal(t, 6, after.MessageCount)
			assert.Equal(t, 3, after.UserMessageCount)
			assert.Equal(t, 1450, after.TotalOutputTokens)
		})
	}
}

func TestOpenCodeConsecutiveUnansweredPromptsRevertPreservesEarlierAPIPrompt(t *testing.T) {
	t.Parallel()
	for _, sessionOffsetMs := range []int64{0, 1} {
		for _, syncIntermediate := range []bool{true, false} {
			for _, apiBeforeCLI := range []bool{true, false} {
				for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
					name := fmt.Sprintf("%s_off%d", policy, sessionOffsetMs)
					if syncIntermediate {
						name += "_two_step"
					} else {
						name += "_one_step"
					}
					if apiBeforeCLI {
						name += "_api_before_cli"
					} else {
						name += "_cli_before_api"
					}
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, "opencode.db")
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)

						apiTS, cliTS := int64(1779012003000), int64(1779012004000)
						if !apiBeforeCLI {
							cliTS, apiTS = 1779012003000, 1779012004000
						}
						sessUpdated := int64(1779012004000) + sessionOffsetMs
						cliUserData := fmt.Sprintf(`{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":%d}}`, cliTS)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_consec', 'project-a', 'Consecutive unanswered', 1779012001000, ?);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_cli_u', 'ses_consec', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
								('msg_02_cli_a', 'ses_consec', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":100,"output":200,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"created":1779012002000}}', 1779012002000, 1779012002000),
								('msg_04_cli_u', 'ses_consec', ?, ?, ?);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_consec', 'msg_01_cli_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_consec', 'msg_02_cli_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_04a', 'ses_consec', 'msg_04_cli_u', '{"type":"text","text":"Unanswered CLI prompt"}', ?, ?);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
							CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
							CREATE INDEX session_message_time_created_idx ON session_message(time_created);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_consec','user',1,?,?,'{"text":"Unanswered API prompt"}');
						`, sessUpdated, cliUserData, cliTS, cliTS, cliTS, cliTS, apiTS, apiTS)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						// Migrate to session_v2 (deleting the unanswered API prompt).
						_, err = conn.ExecContext(t.Context(), `
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
							INSERT INTO session_v2 VALUES ('ses_consec','project-a',NULL,'Consecutive unanswered','/workspace/project-a',1779012001000,1779012004500,1779012004500);
							CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
							INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
							DELETE FROM session_message WHERE session_id = 'ses_consec';
							INSERT INTO session_message VALUES
								('msg_01_cli_u','ses_consec','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
								('msg_02_cli_a','ses_consec','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":200,"cache":{"read":0,"write":0}},"cost":0.01}'),
								('msg_04_cli_u','ses_consec','user',3,?,?,'{"text":"Unanswered CLI prompt"}');
						`, cliTS, cliTS)
						require.NoError(t, err)
						if syncIntermediate {
							t1 := time.Now().Add(time.Second)
							require.NoError(t, os.Chtimes(dbPath, t1, t1))
							require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
						}

						// Revert the unanswered CLI prompt and append a replacement exchange.
						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM session_message WHERE id = 'msg_04_cli_u';
							INSERT INTO session_message VALUES
								('msg_05_v2_u','ses_consec','user',3,1779012006000,1779012006000,'{"text":"Replacement"}'),
								('msg_06_v2_a','ses_consec','assistant',4,1779012007000,1779012007000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}},"cost":0.003,"time":{"streamed":1779012007000}}');
							UPDATE session_v2 SET time_updated = 1779012007000, time_idle = 1779012007000 WHERE id = 'ses_consec';
						`)
						require.NoError(t, err)
						t2 := time.Now().Add(2 * time.Second)
						require.NoError(t, os.Chtimes(dbPath, t2, t2))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), "opencode:ses_consec")
						require.NoError(t, err)
						if apiBeforeCLI {
							assert.Equal(t, 5, after.MessageCount)
							assert.Equal(t, 3, after.UserMessageCount)
						} else {
							assert.Equal(t, 4, after.MessageCount)
							assert.Equal(t, 2, after.UserMessageCount)
						}
						assert.Equal(t, 250, after.TotalOutputTokens)
					})
				}
			}
		}
	}
}

func TestOpenCodePre295CLIUndoReplaceThenUpgradeDoesNotResurrectUndoneExchange(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_undo_up', 'project-a', 'Undo then upgrade', 1779012001000, 1779012004000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_u', 'ses_undo_up', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
					('msg_02_a', 'ses_undo_up', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.005,"tokens":{"input":50,"output":100,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012002000}}', 1779012002000, 1779012002000),
					('msg_03_u', 'ses_undo_up', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012003000}}', 1779012003000, 1779012003000),
					('msg_04_a', 'ses_undo_up', '{"role":"assistant","parentID":"msg_03_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.015,"tokens":{"input":150,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012004000}}', 1779012004000, 1779012004000);
				-- Three part rows for four messages (msg_04_a carries usage on message.data with no part).
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_undo_up', 'msg_01_u', '{"type":"text","text":"First prompt"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_undo_up', 'msg_02_a', '{"type":"text","text":"First reply"}', 1779012002000, 1779012002000),
					('prt_03a', 'ses_undo_up', 'msg_03_u', '{"type":"text","text":"Undone prompt"}', 1779012003000, 1779012003000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			// Simulate a genuine v294 archive (empty source_version).
			require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
				_, execErr := tx.ExecContext(t.Context(),
					`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_undo_up'`,
				)
				return execErr
			}))

			// Delete the second exchange (CLI undo) and sync before replacement.
			_, err = conn.ExecContext(t.Context(), `
				DELETE FROM part WHERE message_id IN ('msg_03_u', 'msg_04_a');
				DELETE FROM message WHERE id IN ('msg_03_u', 'msg_04_a');
				UPDATE session SET time_updated = 1779012004500 WHERE id = 'ses_undo_up';
			`)
			require.NoError(t, err)
			t1 := time.Now().Add(time.Second)
			require.NoError(t, os.Chtimes(dbPath, t1, t1))
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			// Replace the second exchange (80 output tokens, $0.004) and migrate to v2.
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_05_u', 'ses_undo_up', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012005000}}', 1779012005000, 1779012005000),
					('msg_06_a', 'ses_undo_up', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.004,"tokens":{"input":40,"output":80,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012006000}}', 1779012006000, 1779012006000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_05a', 'ses_undo_up', 'msg_05_u', '{"type":"text","text":"Replacement prompt"}', 1779012005000, 1779012005000),
					('prt_06a', 'ses_undo_up', 'msg_06_a', '{"type":"text","text":"Replacement reply"}', 1779012006000, 1779012006000);
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				INSERT INTO session_v2 VALUES ('ses_undo_up','project-a',NULL,'Undo then upgrade','/workspace/project-a',1779012001000,1779012006000,1779012006000);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				INSERT INTO session_message VALUES
					('msg_01_u','ses_undo_up','user',1,1779012001000,1779012001000,'{"text":"First prompt"}'),
					('msg_02_a','ses_undo_up','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"First reply"}],"tokens":{"input":50,"output":100,"cache":{"read":0,"write":0}},"cost":0.005}'),
					('msg_05_u','ses_undo_up','user',3,1779012005000,1779012005000,'{"text":"Replacement prompt"}'),
					('msg_06_a','ses_undo_up','assistant',4,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":40,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
			`)
			require.NoError(t, err)
			t2 := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(dbPath, t2, t2))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_undo_up")
			require.NoError(t, err)
			assert.Equal(t, 4, after.MessageCount)
			assert.Equal(t, 180, after.TotalOutputTokens)

			// Verify a subsequent v2 append does not resurrect the undone exchange.
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO session_message VALUES
					('msg_07_u','ses_undo_up','user',5,1779012007000,1779012007000,'{"text":"Follow-up"}'),
					('msg_08_a','ses_undo_up','assistant',6,1779012008000,1779012008000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Follow-up reply"}],"tokens":{"input":10,"output":20,"cache":{"read":0,"write":0}},"cost":0.001,"time":{"streamed":1779012008000}}');
				UPDATE session_v2 SET time_updated = 1779012008000, time_idle = 1779012008000 WHERE id = 'ses_undo_up';
			`)
			require.NoError(t, err)
			t3 := time.Now().Add(3 * time.Second)
			require.NoError(t, os.Chtimes(dbPath, t3, t3))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			final, err := archive.GetSessionFull(t.Context(), "opencode:ses_undo_up")
			require.NoError(t, err)
			assert.Equal(t, 6, final.MessageCount)
			assert.Equal(t, 200, final.TotalOutputTokens)
		})
	}
}

func TestOpenCodeMixedPreMigrationAPIRevertDoesNotResurrect(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_api_rev', 'project-a', 'Pre-migration API revert', 1779012001000, 1779012004000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_cli_u', 'ses_api_rev', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
					('msg_02_cli_a', 'ses_api_rev', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012002000}}', 1779012002000, 1779012002000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_api_rev', 'msg_01_cli_u', '{"type":"text","text":"CLI prompt"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_api_rev', 'msg_02_cli_a', '{"type":"text","text":"CLI reply"}', 1779012002000, 1779012002000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
				CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
				CREATE INDEX session_message_time_created_idx ON session_message(time_created);
				INSERT INTO session_message VALUES
					('msg_03_api_u','ses_api_rev','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
					('msg_04_api_a','ses_api_rev','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			before, err := archive.GetSessionFull(t.Context(), "opencode:ses_api_rev")
			require.NoError(t, err)
			require.Equal(t, 4, before.MessageCount)
			require.Equal(t, 450, before.TotalOutputTokens)

			// Before v2 migration (no session_v2 table), revert the sole API exchange.
			_, err = conn.ExecContext(t.Context(), `
				DELETE FROM session_message WHERE session_id = 'ses_api_rev';
				UPDATE session SET time_updated = 1779012005000 WHERE id = 'ses_api_rev';
			`)
			require.NoError(t, err)
			t1 := time.Now().Add(time.Second)
			require.NoError(t, os.Chtimes(dbPath, t1, t1))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_api_rev")
			require.NoError(t, err)
			assert.Equal(t, 2, after.MessageCount)
			assert.Equal(t, 300, after.TotalOutputTokens)
		})
	}
}

func sumOpenCodeRecordedCostMicrodollars(t *testing.T, archive *archivedb.DB, sessionID string) int64 {
	t.Helper()
	msgs, err := archive.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	var total int64
	for _, m := range msgs {
		if len(m.TokenUsage) == 0 {
			continue
		}
		u := usagefacts.ParseTokenUsage(string(m.TokenUsage))
		if u.RecordedCostMicrodollars != nil {
			total += *u.RecordedCostMicrodollars
		}
	}
	return total
}

func TestOpenCodePre295CLIUndoReplaceMigrateBeforeNextSyncDoesNotResurrect(t *testing.T) {
	t.Parallel()
	providers := []struct {
		name     string
		agent    parser.AgentType
		dbName   string
		idPrefix string
	}{
		{name: "opencode", agent: parser.AgentOpenCode, dbName: "opencode.db", idPrefix: "opencode:"},
		{name: "kilo", agent: parser.AgentKilo, dbName: "kilo.db", idPrefix: "kilo:"},
		{name: "mimocode", agent: parser.AgentMiMoCode, dbName: "mimocode.db", idPrefix: "mimocode:"},
		{name: "icodemate", agent: parser.AgentIcodemate, dbName: "icodemate.db", idPrefix: "icodemate:"},
	}
	for _, prov := range providers {
		for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(prov.name+"_"+string(policy), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				dbPath := filepath.Join(dir, prov.dbName)
				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
					INSERT INTO session (id, project_id, title, time_created, time_updated)
						VALUES ('ses_undo_mig', 'project-a', 'Undo replace migrate', 1779012001000, 1779012004000);
					INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
						('msg_01_u', 'ses_undo_mig', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
						('msg_02_a', 'ses_undo_mig', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":50,"output":100,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012002000}}', 1779012002000, 1779012002000),
						('msg_03_u', 'ses_undo_mig', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012003000}}', 1779012003000, 1779012003000),
						('msg_04_a', 'ses_undo_mig', '{"role":"assistant","parentID":"msg_03_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":150,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012004000}}', 1779012004000, 1779012004000);
					INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
						('prt_01a', 'ses_undo_mig', 'msg_01_u', '{"type":"text","text":"First prompt"}', 1779012001000, 1779012001000),
						('prt_02a', 'ses_undo_mig', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
						('prt_04a', 'ses_undo_mig', 'msg_04_a', '{"type":"step-finish","cost":0.015}', 1779012004000, 1779012004000);
					CREATE TABLE session_message (
						id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
						type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
						time_updated INTEGER NOT NULL, data TEXT NOT NULL
					);
					CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				`)
				require.NoError(t, err)

				archive := dbtest.OpenTestDB(t)
				if policy != config.ArchiveContentFull {
					archive.SetArchiveContent(policy)
				}
				engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
					AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
					Machine:        "local",
					ArchiveContent: policy,
				})
				t.Cleanup(engine.Close)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				sessionID := prov.idPrefix + "ses_undo_mig"
				require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
					_, execErr := tx.ExecContext(t.Context(),
						`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`,
						sessionID,
					)
					return execErr
				}))

				// Undo second exchange, replace it (80 output tokens, $0.004), and migrate to v2 BEFORE next sync.
				_, err = conn.ExecContext(t.Context(), `
					DELETE FROM part WHERE message_id IN ('msg_03_u', 'msg_04_a');
					DELETE FROM message WHERE id IN ('msg_03_u', 'msg_04_a');
					INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
						('msg_05_u', 'ses_undo_mig', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012005000}}', 1779012005000, 1779012005000),
						('msg_06_a', 'ses_undo_mig', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":40,"output":80,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012006000}}', 1779012006000, 1779012006000);
					INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
						('prt_05a', 'ses_undo_mig', 'msg_05_u', '{"type":"text","text":"Replacement prompt"}', 1779012005000, 1779012005000),
						('prt_06a', 'ses_undo_mig', 'msg_06_a', '{"type":"step-finish","cost":0.004}', 1779012006000, 1779012006000);
					UPDATE session SET time_updated = 1779012006000 WHERE id = 'ses_undo_mig';
					CREATE TABLE session_v2 (
						id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
						directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
						time_idle INTEGER
					);
					INSERT INTO session_v2 VALUES ('ses_undo_mig','project-a',NULL,'Undo replace migrate','/workspace/project-a',1779012001000,1779012006000,1779012006000);
					CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
					INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
					INSERT INTO session_message VALUES
						('msg_01_u','ses_undo_mig','user',1,1779012001000,1779012001000,'{"text":"First prompt"}'),
						('msg_02_a','ses_undo_mig','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"First reply"}],"tokens":{"input":50,"output":100,"cache":{"read":0,"write":0}},"cost":0.005}'),
						('msg_05_u','ses_undo_mig','user',3,1779012005000,1779012005000,'{"text":"Replacement prompt"}'),
						('msg_06_a','ses_undo_mig','assistant',4,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":40,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
				`)
				require.NoError(t, err)
				t1 := time.Now().Add(time.Second)
				require.NoError(t, os.Chtimes(dbPath, t1, t1))
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				after, err := archive.GetSessionFull(t.Context(), sessionID)
				require.NoError(t, err)
				assert.Equal(t, 4, after.MessageCount)
				assert.Equal(t, 180, after.TotalOutputTokens)
				assert.Equal(t, int64(9000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
			})
		}
	}
}

func TestOpenCodeMixedRevertSoleAPIExchangeThenMigrateBeforeNextSyncDoesNotResurrect(t *testing.T) {
	t.Parallel()
	for _, pre295 := range []bool{false, true} {
		for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			name := string(policy)
			if pre295 {
				name += "_v294"
			} else {
				name += "_v295"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				dbPath := filepath.Join(dir, "opencode.db")
				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
					INSERT INTO session (id, project_id, title, time_created, time_updated)
						VALUES ('ses_api_rev_mig', 'project-a', 'Revert API then migrate', 1779012001000, 1779012004000);
					INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
						('msg_01_cli_u', 'ses_api_rev_mig', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
						('msg_02_cli_a', 'ses_api_rev_mig', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"cost":0.01,"tokens":{"input":100,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1779012002000}}', 1779012002000, 1779012002000);
					INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
						('prt_01a', 'ses_api_rev_mig', 'msg_01_cli_u', '{"type":"text","text":"CLI prompt"}', 1779012001000, 1779012001000),
						('prt_02a', 'ses_api_rev_mig', 'msg_02_cli_a', '{"type":"text","text":"CLI reply"}', 1779012002000, 1779012002000);
					CREATE TABLE session_message (
						id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
						type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
						time_updated INTEGER NOT NULL, data TEXT NOT NULL
					);
					CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
					INSERT INTO session_message VALUES
						('msg_03_api_u','ses_api_rev_mig','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
						('msg_04_api_a','ses_api_rev_mig','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
				`)
				require.NoError(t, err)

				archive := dbtest.OpenTestDB(t)
				if policy != config.ArchiveContentFull {
					archive.SetArchiveContent(policy)
				}
				engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
					AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
					Machine:        "local",
					ArchiveContent: policy,
				})
				t.Cleanup(engine.Close)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				if pre295 {
					require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
						_, execErr := tx.ExecContext(t.Context(),
							`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_api_rev_mig'`,
						)
						return execErr
					}))
				}

				// Revert sole API exchange (advancing session.time_updated) AND migrate to v2 before next sync.
				_, err = conn.ExecContext(t.Context(), `
					DELETE FROM session_message WHERE session_id = 'ses_api_rev_mig';
					UPDATE session SET time_updated = 1779012005000 WHERE id = 'ses_api_rev_mig';
					CREATE TABLE session_v2 (
						id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
						directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
						time_idle INTEGER
					);
					INSERT INTO session_v2 VALUES ('ses_api_rev_mig','project-a',NULL,'Revert API then migrate','/workspace/project-a',1779012001000,1779012005000,1779012005000);
					CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
					INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
					INSERT INTO session_message VALUES
						('msg_01_cli_u','ses_api_rev_mig','user',1,1779012001000,1779012001000,'{"text":"CLI prompt"}'),
						('msg_02_cli_a','ses_api_rev_mig','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}');
				`)
				require.NoError(t, err)
				t1 := time.Now().Add(time.Second)
				require.NoError(t, os.Chtimes(dbPath, t1, t1))
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				after, err := archive.GetSessionFull(t.Context(), "opencode:ses_api_rev_mig")
				require.NoError(t, err)
				// Advancing session.time_updated without modifying legacy
				// messages/title/directory before loose_psylocke is
				// indistinguishable from OpenCode's unrevert (undo followed by
				// redo) before migration; preserve archived API history in both
				// full and usage-only archives rather than risking data loss.
				assert.Equal(t, 4, after.MessageCount)
				assert.Equal(t, 450, after.TotalOutputTokens)
			})
		}
	}
}

func TestOpenCodeArchivedV1ReviewMigrateWithMissingStepFinishPartPreservesCost(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_rev_cost', 'project-a', 'Review step-finish cost', 1779012001000, 1779012004000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_u', 'ses_rev_cost', '{"role":"user"}', 1779012001000, 1779012001000),
					('msg_02_a', 'ses_rev_cost', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":50,"output":100,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
					('msg_03_rev_u', 'ses_rev_cost', '{"role":"user"}', 1779012003000, 1779012003000),
					('msg_04_rev_a', 'ses_rev_cost', '{"role":"assistant","parentID":"msg_03_rev_u","modelID":"claude-sonnet-4-5","tokens":{"input":150,"output":300,"cache":{"read":0,"write":0}}}', 1779012004000, 1779012004000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_rev_cost', 'msg_01_u', '{"type":"text","text":"First prompt"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_rev_cost', 'msg_02_a', '{"type":"text","text":"First reply"}', 1779012002000, 1779012002000),
					('prt_02b', 'ses_rev_cost', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002001, 1779012002001),
					('prt_03a', 'ses_rev_cost', 'msg_03_rev_u', '{"type":"subtask","prompt":"Review the diff","command":"review","agent":"review"}', 1779012003000, 1779012003000),
					('prt_04a', 'ses_rev_cost', 'msg_04_rev_a', '{"type":"tool","callID":"call_rev","tool":"task","state":{"status":"completed","input":{"description":"review"},"output":"Looks good"}}', 1779012004000, 1779012004000),
					('prt_04b', 'ses_rev_cost', 'msg_04_rev_a', '{"type":"step-finish","cost":0.015}', 1779012004001, 1779012004001);
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			require.Equal(t, int64(20000), sumOpenCodeRecordedCostMicrodollars(t, archive, "opencode:ses_rev_cost"))

			// Migrate to session_v2 while losing the review's step-finish part row.
			_, err = conn.ExecContext(t.Context(), `
				DELETE FROM part WHERE id = 'prt_04b';
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				INSERT INTO session_v2 VALUES ('ses_rev_cost','project-a',NULL,'Review step-finish cost','/workspace/project-a',1779012001000,1779012005000,1779012005000);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				INSERT INTO session_message VALUES
					('msg_01_u','ses_rev_cost','user',1,1779012001000,1779012001000,'{"text":"First prompt"}'),
					('msg_02_a','ses_rev_cost','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"First reply"}],"tokens":{"input":50,"output":100,"cache":{"read":0,"write":0}},"cost":0.005}');
			`)
			require.NoError(t, err)
			t1 := time.Now().Add(time.Second)
			require.NoError(t, os.Chtimes(dbPath, t1, t1))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_rev_cost")
			require.NoError(t, err)
			assert.Equal(t, 4, after.MessageCount)
			assert.Equal(t, 400, after.TotalOutputTokens)
			assert.Equal(t, int64(20000), sumOpenCodeRecordedCostMicrodollars(t, archive, "opencode:ses_rev_cost"))
		})
	}
}

func TestOpenCodePre295ConsecutiveUnansweredPromptsRevertPreservesEarlierAPIPrompt(t *testing.T) {
	t.Parallel()
	for _, sessionOffsetMs := range []int64{0, 1} {
		for _, syncIntermediate := range []bool{true, false} {
			for _, apiBeforeCLI := range []bool{true, false} {
				for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
					name := fmt.Sprintf("%s_off%d", policy, sessionOffsetMs)
					if syncIntermediate {
						name += "_two_step"
					} else {
						name += "_one_step"
					}
					if apiBeforeCLI {
						name += "_api_before_cli"
					} else {
						name += "_cli_before_api"
					}
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, "opencode.db")
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)

						apiTS, cliTS := int64(1779012003000), int64(1779012004000)
						if !apiBeforeCLI {
							cliTS, apiTS = 1779012003000, 1779012004000
						}
						sessUpdated := int64(1779012004000) + sessionOffsetMs
						cliUserData := fmt.Sprintf(`{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":%d}}`, cliTS)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_consec294', 'project-a', 'Consecutive unanswered v294', 1779012001000, ?);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_cli_u', 'ses_consec294', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
								('msg_02_cli_a', 'ses_consec294', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":100,"output":200,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"created":1779012002000}}', 1779012002000, 1779012002000),
								('msg_04_cli_u', 'ses_consec294', ?, ?, ?);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_consec294', 'msg_01_cli_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_consec294', 'msg_02_cli_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_04a', 'ses_consec294', 'msg_04_cli_u', '{"type":"text","text":"Unanswered CLI prompt"}', ?, ?);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_consec294','user',1,?,?,'{"text":"Unanswered API prompt"}');
						`, sessUpdated, cliUserData, cliTS, cliTS, cliTS, cliTS, apiTS, apiTS)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						// Simulate a genuine v294 archive (empty source_version).
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, execErr := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_consec294'`,
							)
							return execErr
						}))

						// Migrate to session_v2 (deleting the unanswered API prompt).
						_, err = conn.ExecContext(t.Context(), `
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
							INSERT INTO session_v2 VALUES ('ses_consec294','project-a',NULL,'Consecutive unanswered v294','/workspace/project-a',1779012001000,1779012004500,1779012004500);
							CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
							INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
							DELETE FROM session_message WHERE session_id = 'ses_consec294';
							INSERT INTO session_message VALUES
								('msg_01_cli_u','ses_consec294','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
								('msg_02_cli_a','ses_consec294','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":200,"cache":{"read":0,"write":0}},"cost":0.01}'),
								('msg_04_cli_u','ses_consec294','user',3,?,?,'{"text":"Unanswered CLI prompt"}');
						`, cliTS, cliTS)
						require.NoError(t, err)
						if syncIntermediate {
							t1 := time.Now().Add(time.Second)
							require.NoError(t, os.Chtimes(dbPath, t1, t1))
							require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
						}

						// Revert the unanswered CLI prompt and append a replacement exchange.
						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM session_message WHERE id = 'msg_04_cli_u';
							INSERT INTO session_message VALUES
								('msg_05_v2_u','ses_consec294','user',3,1779012006000,1779012006000,'{"text":"Replacement"}'),
								('msg_06_v2_a','ses_consec294','assistant',4,1779012007000,1779012007000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}},"cost":0.003,"time":{"streamed":1779012007000}}');
							UPDATE session_v2 SET time_updated = 1779012007000, time_idle = 1779012007000 WHERE id = 'ses_consec294';
						`)
						require.NoError(t, err)
						t2 := time.Now().Add(2 * time.Second)
						require.NoError(t, os.Chtimes(dbPath, t2, t2))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), "opencode:ses_consec294")
						require.NoError(t, err)
						// On pre-295 usage-only archives, zero-token prompts are
						// stripped without storing their timestamps. When
						// session.time_updated strictly trails the final CLI
						// prompt (sessionOffsetMs > 0), the archive holds no
						// timestamp distinguishing API-before-CLI from
						// CLI-before-API, so reconciliation keeps the rescued
						// prompt at the session cutoff without a timing heuristic.
						if apiBeforeCLI && (policy != config.ArchiveContentUsage || sessionOffsetMs <= 0) {
							assert.Equal(t, 5, after.MessageCount)
							assert.Equal(t, 3, after.UserMessageCount)
						} else {
							assert.Equal(t, 4, after.MessageCount)
							assert.Equal(t, 2, after.UserMessageCount)
						}
						assert.Equal(t, 250, after.TotalOutputTokens)
					})
				}
			}
		}
	}
}

func TestOpenCodePre295MixedAppendCLIThenMigratePreservesAPIHistory(t *testing.T) {
	t.Parallel()
	providers := []struct {
		name     string
		agent    parser.AgentType
		dbName   string
		idPrefix string
	}{
		{name: "opencode", agent: parser.AgentOpenCode, dbName: "opencode.db", idPrefix: "opencode:"},
		{name: "kilo", agent: parser.AgentKilo, dbName: "kilo.db", idPrefix: "kilo:"},
		{name: "mimocode", agent: parser.AgentMiMoCode, dbName: "mimocode.db", idPrefix: "mimocode:"},
		{name: "icodemate", agent: parser.AgentIcodemate, dbName: "icodemate.db", idPrefix: "icodemate:"},
	}
	for _, prov := range providers {
		for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(prov.name+"_"+string(policy), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				dbPath := filepath.Join(dir, prov.dbName)
				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
					INSERT INTO session (id, project_id, title, time_created, time_updated)
						VALUES ('ses_mix_app', 'project-a', 'Mixed append', 1779012001000, 1779012004000);
					INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
						('msg_01_cli_u', 'ses_mix_app', '{"role":"user"}', 1779012001000, 1779012001000),
						('msg_02_cli_a', 'ses_mix_app', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000);
					INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
						('prt_01a', 'ses_mix_app', 'msg_01_cli_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
						('prt_02a', 'ses_mix_app', 'msg_02_cli_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000);
					CREATE TABLE session_message (
						id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
						type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
						time_updated INTEGER NOT NULL, data TEXT NOT NULL
					);
					CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
					INSERT INTO session_message VALUES
						('msg_03_api_u','ses_mix_app','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
						('msg_04_api_a','ses_mix_app','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
				`)
				require.NoError(t, err)

				archive := dbtest.OpenTestDB(t)
				if policy != config.ArchiveContentFull {
					archive.SetArchiveContent(policy)
				}
				engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
					AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
					Machine:        "local",
					ArchiveContent: policy,
				})
				t.Cleanup(engine.Close)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				sessionID := prov.idPrefix + "ses_mix_app"
				require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
					_, execErr := tx.ExecContext(t.Context(),
						`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`,
						sessionID,
					)
					return execErr
				}))

				// Append a new CLI exchange (50 tokens, $0.002), then migrate before next sync.
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
						('msg_05_cli_u', 'ses_mix_app', '{"role":"user"}', 1779012005000, 1779012005000),
						('msg_06_cli_a', 'ses_mix_app', '{"role":"assistant","parentID":"msg_05_cli_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
					INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
						('prt_05a', 'ses_mix_app', 'msg_05_cli_u', '{"type":"text","text":"CLI 2"}', 1779012005000, 1779012005000),
						('prt_06a', 'ses_mix_app', 'msg_06_cli_a', '{"type":"step-finish","cost":0.002}', 1779012006000, 1779012006000);
					UPDATE session SET time_updated = 1779012006000 WHERE id = 'ses_mix_app';
					CREATE TABLE session_v2 (
						id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
						directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
						time_idle INTEGER
					);
					INSERT INTO session_v2 VALUES ('ses_mix_app','project-a',NULL,'Mixed append','/workspace/project-a',1779012001000,1779012006000,1779012006000);
					CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
					INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
					DELETE FROM session_message WHERE session_id = 'ses_mix_app';
					INSERT INTO session_message VALUES
						('msg_01_cli_u','ses_mix_app','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
						('msg_02_cli_a','ses_mix_app','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
						('msg_05_cli_u','ses_mix_app','user',3,1779012005000,1779012005000,'{"text":"CLI 2"}'),
						('msg_06_cli_a','ses_mix_app','assistant',4,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 2 reply"}],"tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}},"cost":0.002}');
				`)
				require.NoError(t, err)
				t1 := time.Now().Add(time.Second)
				require.NoError(t, os.Chtimes(dbPath, t1, t1))
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				after, err := archive.GetSessionFull(t.Context(), sessionID)
				require.NoError(t, err)
				assert.Equal(t, 6, after.MessageCount)
				assert.Equal(t, 500, after.TotalOutputTokens)
				assert.Equal(t, int64(17000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
			})
		}
	}
}

func TestOpenCodeMixedRenameBeforeMigrationPreservesAPIHistory(t *testing.T) {
	t.Parallel()
	for _, pre295 := range []bool{false, true} {
		for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			name := string(policy)
			if pre295 {
				name += "_v294"
			} else {
				name += "_v295"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				dbPath := filepath.Join(dir, "opencode.db")
				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
					INSERT INTO session (id, project_id, title, time_created, time_updated)
						VALUES ('ses_mix_ren', 'project-a', 'Original title', 1779012001000, 1779012004000);
					INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
						('msg_01_cli_u', 'ses_mix_ren', '{"role":"user"}', 1779012001000, 1779012001000),
						('msg_02_cli_a', 'ses_mix_ren', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000);
					INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
						('prt_01a', 'ses_mix_ren', 'msg_01_cli_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
						('prt_02a', 'ses_mix_ren', 'msg_02_cli_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000);
					CREATE TABLE session_message (
						id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
						type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
						time_updated INTEGER NOT NULL, data TEXT NOT NULL
					);
					CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
					INSERT INTO session_message VALUES
						('msg_03_api_u','ses_mix_ren','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
						('msg_04_api_a','ses_mix_ren','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
				`)
				require.NoError(t, err)

				archive := dbtest.OpenTestDB(t)
				if policy != config.ArchiveContentFull {
					archive.SetArchiveContent(policy)
				}
				engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
					AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
					Machine:        "local",
					ArchiveContent: policy,
				})
				t.Cleanup(engine.Close)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				if pre295 {
					require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
						_, execErr := tx.ExecContext(t.Context(),
							`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_mix_ren'`,
						)
						return execErr
					}))
				}

				// Rename session before migration without reverting anything.
				_, err = conn.ExecContext(t.Context(), `
					UPDATE session SET title = 'Renamed title', time_updated = 1779012005000 WHERE id = 'ses_mix_ren';
					CREATE TABLE session_v2 (
						id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
						directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
						time_idle INTEGER
					);
					INSERT INTO session_v2 VALUES ('ses_mix_ren','project-a',NULL,'Renamed title','/workspace/project-a',1779012001000,1779012005000,1779012005000);
					CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
					INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
					DELETE FROM session_message WHERE session_id = 'ses_mix_ren';
					INSERT INTO session_message VALUES
						('msg_01_cli_u','ses_mix_ren','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
						('msg_02_cli_a','ses_mix_ren','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}');
				`)
				require.NoError(t, err)
				t1 := time.Now().Add(time.Second)
				require.NoError(t, os.Chtimes(dbPath, t1, t1))
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				after, err := archive.GetSessionFull(t.Context(), "opencode:ses_mix_ren")
				require.NoError(t, err)
				assert.Equal(t, 4, after.MessageCount)
				assert.Equal(t, 450, after.TotalOutputTokens)
				assert.Equal(t, int64(15000), sumOpenCodeRecordedCostMicrodollars(t, archive, "opencode:ses_mix_ren"))
			})
		}
	}
}

func TestOpenCodePre295CLIUndoReplaceDuringIncompleteMigrationDoesNotResurrect(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_undo_mid', 'project-a', 'Undo mid migration', 1779012001000, 1779012004000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_u', 'ses_undo_mid', '{"role":"user"}', 1779012001000, 1779012001000),
					('msg_02_a', 'ses_undo_mid', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":50,"output":100,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
					('msg_03_u', 'ses_undo_mid', '{"role":"user"}', 1779012003000, 1779012003000),
					('msg_04_a', 'ses_undo_mid', '{"role":"assistant","parentID":"msg_03_u","modelID":"claude-sonnet-4-5","tokens":{"input":150,"output":300,"cache":{"read":0,"write":0}}}', 1779012004000, 1779012004000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_undo_mid', 'msg_01_u', '{"type":"text","text":"First prompt"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_undo_mid', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
					('prt_04a', 'ses_undo_mid', 'msg_04_a', '{"type":"step-finish","cost":0.015}', 1779012004000, 1779012004000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
				_, execErr := tx.ExecContext(t.Context(),
					`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_undo_mid'`,
				)
				return execErr
			}))

			// Undo + replace CLI exchange, then sync during incomplete migration
			// (session_v2 table created, projections cleared, session not yet copied).
			_, err = conn.ExecContext(t.Context(), `
				DELETE FROM part WHERE message_id IN ('msg_03_u', 'msg_04_a');
				DELETE FROM message WHERE id IN ('msg_03_u', 'msg_04_a');
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_05_u', 'ses_undo_mid', '{"role":"user"}', 1779012005000, 1779012005000),
					('msg_06_a', 'ses_undo_mid', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":40,"output":80,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_05a', 'ses_undo_mid', 'msg_05_u', '{"type":"text","text":"Replacement prompt"}', 1779012005000, 1779012005000),
					('prt_06a', 'ses_undo_mid', 'msg_06_a', '{"type":"step-finish","cost":0.004}', 1779012006000, 1779012006000);
				UPDATE session SET time_updated = 1779012006000 WHERE id = 'ses_undo_mid';
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
			`)
			require.NoError(t, err)
			t1 := time.Now().Add(time.Second)
			require.NoError(t, os.Chtimes(dbPath, t1, t1))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			mid, err := archive.GetSessionFull(t.Context(), "opencode:ses_undo_mid")
			require.NoError(t, err)
			assert.Equal(t, 4, mid.MessageCount)
			assert.Equal(t, 180, mid.TotalOutputTokens)
			assert.Equal(t, int64(9000), sumOpenCodeRecordedCostMicrodollars(t, archive, "opencode:ses_undo_mid"))

			// Complete migration into session_v2 and sync again.
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO session_v2 VALUES ('ses_undo_mid','project-a',NULL,'Undo mid migration','/workspace/project-a',1779012001000,1779012007000,1779012007000);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				INSERT INTO session_message VALUES
					('msg_01_u','ses_undo_mid','user',1,1779012001000,1779012001000,'{"text":"First prompt"}'),
					('msg_02_a','ses_undo_mid','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"First reply"}],"tokens":{"input":50,"output":100,"cache":{"read":0,"write":0}},"cost":0.005}'),
					('msg_05_u','ses_undo_mid','user',3,1779012005000,1779012005000,'{"text":"Replacement prompt"}'),
					('msg_06_a','ses_undo_mid','assistant',4,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":40,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
			`)
			require.NoError(t, err)
			t2 := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(dbPath, t2, t2))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_undo_mid")
			require.NoError(t, err)
			assert.Equal(t, 4, after.MessageCount)
			assert.Equal(t, 180, after.TotalOutputTokens)
			assert.Equal(t, int64(9000), sumOpenCodeRecordedCostMicrodollars(t, archive, "opencode:ses_undo_mid"))
		})
	}
}

func TestOpenCodeMixedRevertSoleAPIDuringIncompleteMigrationFullDoesNotResurrect(t *testing.T) {
	t.Parallel()
	for _, pre295 := range []bool{false, true} {
		name := "v295"
		if pre295 {
			name = "v294"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_api_mid', 'project-a', 'Revert API mid migration', 1779012001000, 1779012004000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_cli_u', 'ses_api_mid', '{"role":"user"}', 1779012001000, 1779012001000),
					('msg_02_cli_a', 'ses_api_mid', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_api_mid', 'msg_01_cli_u', '{"type":"text","text":"CLI prompt"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_api_mid', 'msg_02_cli_a', '{"type":"text","text":"CLI reply"}', 1779012002000, 1779012002000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				INSERT INTO session_message VALUES
					('msg_03_api_u','ses_api_mid','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
					('msg_04_api_a','ses_api_mid','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			if pre295 {
				require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
					_, execErr := tx.ExecContext(t.Context(),
						`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_api_mid'`,
					)
					return execErr
				}))
			}

			// Revert sole API exchange, then sync during incomplete migration.
			_, err = conn.ExecContext(t.Context(), `
				DELETE FROM session_message WHERE session_id = 'ses_api_mid';
				UPDATE session SET time_updated = 1779012005000 WHERE id = 'ses_api_mid';
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
			`)
			require.NoError(t, err)
			t1 := time.Now().Add(time.Second)
			require.NoError(t, os.Chtimes(dbPath, t1, t1))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			mid, err := archive.GetSessionFull(t.Context(), "opencode:ses_api_mid")
			require.NoError(t, err)
			// Advancing session.time_updated without deleting legacy rows before
			// loose_psylocke is indistinguishable from unrevert (undo + redo);
			// preserve archived API history across incomplete and completed
			// migration rather than risking data loss.
			assert.Equal(t, 4, mid.MessageCount)
			assert.Equal(t, 450, mid.TotalOutputTokens)

			// Complete migration into session_v2 and sync again.
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO session_v2 VALUES ('ses_api_mid','project-a',NULL,'Revert API mid migration','/workspace/project-a',1779012001000,1779012006000,1779012006000);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				INSERT INTO session_message VALUES
					('msg_01_cli_u','ses_api_mid','user',1,1779012001000,1779012001000,'{"text":"CLI prompt"}'),
					('msg_02_cli_a','ses_api_mid','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.01}');
			`)
			require.NoError(t, err)
			t2 := time.Now().Add(2 * time.Second)
			require.NoError(t, os.Chtimes(dbPath, t2, t2))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_api_mid")
			require.NoError(t, err)
			assert.Equal(t, 4, after.MessageCount)
			assert.Equal(t, 450, after.TotalOutputTokens)
		})
	}
}

func TestOpenCodePre295CloselySpacedPromptsCLIBeforeAPIRevertMatchesFull(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			// CLI unanswered prompt precedes API prompt by 500 ms, and
			// session.time_updated trails the API prompt by 1 ms.
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_500ms', 'project-a', '500ms spacing', 1779012001000, 1779012003501);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_cli_u', 'ses_500ms', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
					('msg_02_cli_a', 'ses_500ms', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":100,"output":200,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"created":1779012002000}}', 1779012002000, 1779012002000),
					('msg_04_cli_u', 'ses_500ms', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012003000}}', 1779012003000, 1779012003000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_500ms', 'msg_01_cli_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_500ms', 'msg_02_cli_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
					('prt_04a', 'ses_500ms', 'msg_04_cli_u', '{"type":"text","text":"CLI unanswered"}', 1779012003000, 1779012003000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				INSERT INTO session_message VALUES
					('msg_03_api_u','ses_500ms','user',1,1779012003500,1779012003500,'{"text":"API unanswered"}');
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			if policy != config.ArchiveContentFull {
				archive.SetArchiveContent(policy)
			}
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:        "local",
				ArchiveContent: policy,
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
				_, execErr := tx.ExecContext(t.Context(),
					`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_500ms'`,
				)
				return execErr
			}))

			// Migrate and revert the CLI prompt, appending a replacement exchange.
			_, err = conn.ExecContext(t.Context(), `
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				INSERT INTO session_v2 VALUES ('ses_500ms','project-a',NULL,'500ms spacing','/workspace/project-a',1779012001000,1779012007000,1779012007000);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				DELETE FROM session_message WHERE session_id = 'ses_500ms';
				INSERT INTO session_message VALUES
					('msg_01_cli_u','ses_500ms','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
					('msg_02_cli_a','ses_500ms','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":200,"cache":{"read":0,"write":0}},"cost":0.01}'),
					('msg_05_v2_u','ses_500ms','user',3,1779012006000,1779012006000,'{"text":"Replacement"}'),
					('msg_06_v2_a','ses_500ms','assistant',4,1779012007000,1779012007000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}},"cost":0.003,"time":{"streamed":1779012007000}}');
			`)
			require.NoError(t, err)
			t1 := time.Now().Add(time.Second)
			require.NoError(t, os.Chtimes(dbPath, t1, t1))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_500ms")
			require.NoError(t, err)
			assert.Equal(t, 4, after.MessageCount)
			assert.Equal(t, 2, after.UserMessageCount)
			assert.Equal(t, 250, after.TotalOutputTokens)
		})
	}
}

func TestOpenCodeMixedCLIUndoReplaceThenMigratePreservesAPIWithoutResurrectingCLI(t *testing.T) {
	t.Parallel()
	providers := []struct {
		name     string
		agent    parser.AgentType
		dbName   string
		idPrefix string
	}{
		{name: "opencode", agent: parser.AgentOpenCode, dbName: "opencode.db", idPrefix: "opencode:"},
		{name: "kilo", agent: parser.AgentKilo, dbName: "kilo.db", idPrefix: "kilo:"},
		{name: "mimocode", agent: parser.AgentMiMoCode, dbName: "mimocode.db", idPrefix: "mimocode:"},
		{name: "icodemate", agent: parser.AgentIcodemate, dbName: "icodemate.db", idPrefix: "icodemate:"},
	}
	for _, prov := range providers {
		for _, pre295 := range []bool{false, true} {
			for _, incompleteMig := range []bool{false, true} {
				for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
					name := fmt.Sprintf("%s_%s", prov.name, policy)
					if pre295 {
						name += "_v294"
					} else {
						name += "_v295"
					}
					if incompleteMig {
						name += "_incomplete"
					} else {
						name += "_complete"
					}
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						// Archive CLI_1 (300 tok, $0.005) -> API_1 (150 tok, $0.010) -> CLI_2 (50 tok, $0.002).
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_mix_undo', 'project-a', 'Mixed undo', 1779012001000, 1779012006000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_cli_u', 'ses_mix_undo', '{"role":"user"}', 1779012001000, 1779012001000),
								('msg_02_cli_a', 'ses_mix_undo', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_05_cli_u', 'ses_mix_undo', '{"role":"user"}', 1779012005000, 1779012005000),
								('msg_06_cli_a', 'ses_mix_undo', '{"role":"assistant","parentID":"msg_05_cli_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_mix_undo', 'msg_01_cli_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_mix_undo', 'msg_02_cli_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_mix_undo', 'msg_02_cli_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
								('prt_05a', 'ses_mix_undo', 'msg_05_cli_u', '{"type":"text","text":"CLI 2 undone"}', 1779012005000, 1779012005000),
								('prt_06a', 'ses_mix_undo', 'msg_06_cli_a', '{"type":"text","text":"CLI 2 reply undone"}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_mix_undo', 'msg_06_cli_a', '{"type":"step-finish","cost":0.002}', 1779012006000, 1779012006000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_mix_undo','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_mix_undo','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_mix_undo"
						if pre295 {
							require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
								_, execErr := tx.ExecContext(t.Context(),
									`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`,
									sessionID,
								)
								return execErr
							}))
						}

						// Undo CLI_2 and replace with CLI_3 (80 tok, $0.004), then migrate before syncing.
						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_05_cli_u', 'msg_06_cli_a');
							DELETE FROM message WHERE id IN ('msg_05_cli_u', 'msg_06_cli_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_07_cli_u', 'ses_mix_undo', '{"role":"user"}', 1779012007000, 1779012007000),
								('msg_08_cli_a', 'ses_mix_undo', '{"role":"assistant","parentID":"msg_07_cli_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_07a', 'ses_mix_undo', 'msg_07_cli_u', '{"type":"text","text":"CLI 3 replacement"}', 1779012007000, 1779012007000),
								('prt_08a', 'ses_mix_undo', 'msg_08_cli_a', '{"type":"text","text":"CLI 3 reply"}', 1779012008000, 1779012008000),
								('prt_08b', 'ses_mix_undo', 'msg_08_cli_a', '{"type":"step-finish","cost":0.004}', 1779012008000, 1779012008000);
							UPDATE session SET time_updated = 1779012008000 WHERE id = 'ses_mix_undo';
							DELETE FROM session_message WHERE session_id = 'ses_mix_undo';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_mix_undo','project-a',NULL,'Mixed undo','/workspace/project-a',1779012001000,1779012008500,1779012008500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_cli_u','ses_mix_undo','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_cli_a','ses_mix_undo','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
									('msg_07_cli_u','ses_mix_undo','user',3,1779012007000,1779012007000,'{"text":"CLI 3 replacement"}'),
									('msg_08_cli_a','ses_mix_undo','assistant',4,1779012008000,1779012008000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 3 reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
						assert.Equal(t, int64(19000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
					})
				}
			}
		}
	}
}

func TestOpenCodePostMigrationRenameDoesNotResurrectPreMigrationRevertedAPI(t *testing.T) {
	t.Parallel()
	for _, pre295 := range []bool{false, true} {
		name := "v295"
		if pre295 {
			name = "v294"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "opencode.db")
			conn, err := sql.Open("sqlite3", dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `
				INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
				INSERT INTO session (id, project_id, title, time_created, time_updated)
					VALUES ('ses_v2_ren', 'project-a', 'Original title', 1779012001000, 1779012004000);
				INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
					('msg_01_cli_u', 'ses_v2_ren', '{"role":"user"}', 1779012001000, 1779012001000),
					('msg_02_cli_a', 'ses_v2_ren', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000);
				INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
					('prt_01a', 'ses_v2_ren', 'msg_01_cli_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
					('prt_02a', 'ses_v2_ren', 'msg_02_cli_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000);
				CREATE TABLE session_message (
					id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
					type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
					time_updated INTEGER NOT NULL, data TEXT NOT NULL
				);
				CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
				INSERT INTO session_message VALUES
					('msg_03_api_u','ses_v2_ren','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
					('msg_04_api_a','ses_v2_ren','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
			`)
			require.NoError(t, err)

			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			if pre295 {
				require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
					_, execErr := tx.ExecContext(t.Context(),
						`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_v2_ren'`,
					)
					return execErr
				}))
			}

			// Revert the sole API exchange before migration (advancing legacy
			// session.time_updated without changing legacy session.title), then
			// migrate and rename in session_v2 before syncing.
			_, err = conn.ExecContext(t.Context(), `
				DELETE FROM session_message WHERE session_id = 'ses_v2_ren';
				UPDATE session SET time_updated = 1779012005000 WHERE id = 'ses_v2_ren';
				CREATE TABLE session_v2 (
					id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
					directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
					time_idle INTEGER
				);
				INSERT INTO session_v2 VALUES ('ses_v2_ren','project-a',NULL,'Renamed in v2','/workspace/project-a',1779012001000,1779012006000,1779012006000);
				CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
				INSERT INTO session_message VALUES
					('msg_01_cli_u','ses_v2_ren','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
					('msg_02_cli_a','ses_v2_ren','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}');
			`)
			require.NoError(t, err)
			t1 := time.Now().Add(time.Second)
			require.NoError(t, os.Chtimes(dbPath, t1, t1))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			after, err := archive.GetSessionFull(t.Context(), "opencode:ses_v2_ren")
			require.NoError(t, err)
			// Advancing legacy session.time_updated without deleting legacy rows
			// before loose_psylocke is indistinguishable from unrevert (undo +
			// redo); preserve archived API history while keeping the v2 rename.
			assert.Equal(t, 4, after.MessageCount)
			assert.Equal(t, 450, after.TotalOutputTokens)
			assert.Equal(t, int64(15000), sumOpenCodeRecordedCostMicrodollars(t, archive, "opencode:ses_v2_ren"))
			if assert.NotNil(t, after.SessionName) {
				assert.Equal(t, "Renamed in v2", *after.SessionName)
			}
		})
	}
}

func TestOpenCodeAPIFirst11825AppendCLIThenMigratePreservesAPIHistory(t *testing.T) {
	t.Parallel()
	rawFixture, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "opencode_v2", "messages.json"))
	require.NoError(t, err)
	type fixtureRow struct {
		ID          string          `json:"id"`
		Type        string          `json:"type"`
		Seq         int             `json:"seq"`
		TimeCreated int64           `json:"time_created"`
		TimeUpdated int64           `json:"time_updated"`
		Data        json.RawMessage `json:"data"`
	}
	var rows []fixtureRow
	require.NoError(t, json.Unmarshal(rawFixture, &rows))
	require.NotEmpty(t, rows)
	var minTS, maxTS int64
	for i, r := range rows {
		if i == 0 || r.TimeCreated < minTS {
			minTS = r.TimeCreated
		}
		if r.TimeUpdated > maxTS {
			maxTS = r.TimeUpdated
		}
	}

	providers := []struct {
		name     string
		agent    parser.AgentType
		dbName   string
		idPrefix string
	}{
		{name: "opencode", agent: parser.AgentOpenCode, dbName: "opencode.db", idPrefix: "opencode:"},
		{name: "kilo", agent: parser.AgentKilo, dbName: "kilo.db", idPrefix: "kilo:"},
		{name: "mimocode", agent: parser.AgentMiMoCode, dbName: "mimocode.db", idPrefix: "mimocode:"},
		{name: "icodemate", agent: parser.AgentIcodemate, dbName: "icodemate.db", idPrefix: "icodemate:"},
	}
	for _, prov := range providers {
		for _, pre295 := range []bool{false, true} {
			for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
				name := fmt.Sprintf("%s_%s", prov.name, policy)
				if pre295 {
					name += "_v294"
				} else {
					name += "_v295"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					dir := t.TempDir()
					dbPath := filepath.Join(dir, prov.dbName)
					conn, err := sql.Open("sqlite3", dbPath)
					require.NoError(t, err)
					t.Cleanup(func() { _ = conn.Close() })
					_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
					require.NoError(t, err)
					_, err = conn.ExecContext(t.Context(), `
						INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
						INSERT INTO session (id, project_id, title, time_created, time_updated)
							VALUES ('ses_api_first', 'project-a', 'API first', ?, ?);
						CREATE TABLE session_message (
							id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
							type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
							time_updated INTEGER NOT NULL, data TEXT NOT NULL
						);
						CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
					`, minTS, maxTS)
					require.NoError(t, err)
					for _, r := range rows {
						_, err = conn.ExecContext(t.Context(),
							`INSERT INTO session_message VALUES (?, 'ses_api_first', ?, ?, ?, ?, ?)`,
							r.ID, r.Type, r.Seq, r.TimeCreated, r.TimeUpdated, string(r.Data),
						)
						require.NoError(t, err)
					}

					archive := dbtest.OpenTestDB(t)
					if policy != config.ArchiveContentFull {
						archive.SetArchiveContent(policy)
					}
					engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
						AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
						Machine:        "local",
						ArchiveContent: policy,
					})
					t.Cleanup(engine.Close)
					require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

					sessionID := prov.idPrefix + "ses_api_first"
					initial, err := archive.GetSessionFull(t.Context(), sessionID)
					require.NoError(t, err)
					assert.Equal(t, 4, initial.MessageCount)
					assert.Equal(t, 102, initial.TotalOutputTokens)

					if pre295 {
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, execErr := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`,
								sessionID,
							)
							return execErr
						}))
					}

					// Append a CLI exchange (50 tokens) and migrate before syncing.
					cliU := maxTS + 1000
					cliA := maxTS + 2000
					_, err = conn.ExecContext(t.Context(), `
						INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
							('msg_cli_u', 'ses_api_first', '{"role":"user"}', ?, ?),
							('msg_cli_a', 'ses_api_first', '{"role":"assistant","parentID":"msg_cli_u","modelID":"big-pickle","tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}}}', ?, ?);
						INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
							('prt_cli_u', 'ses_api_first', 'msg_cli_u', '{"type":"text","text":"Follow-up CLI prompt"}', ?, ?),
							('prt_cli_a', 'ses_api_first', 'msg_cli_a', '{"type":"text","text":"Follow-up CLI reply"}', ?, ?);
						UPDATE session SET time_updated = ? WHERE id = 'ses_api_first';
						CREATE TABLE session_v2 (
							id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
							directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
							time_idle INTEGER
						);
						INSERT INTO session_v2 VALUES ('ses_api_first','project-a',NULL,'API first','/workspace/project-a',?,?,?);
						CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
						INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
						DELETE FROM session_message WHERE session_id = 'ses_api_first';
						INSERT INTO session_message VALUES
							('msg_cli_u','ses_api_first','user',1,?,?,'{"text":"Follow-up CLI prompt"}'),
							('msg_cli_a','ses_api_first','assistant',2,?,?,'{"model":{"id":"big-pickle"},"content":[{"type":"text","text":"Follow-up CLI reply"}],"tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}}}');
					`, cliU, cliU, cliA, cliA, cliU, cliU, cliA, cliA, cliA, minTS, cliA, cliA, cliU, cliU, cliA, cliA)
					require.NoError(t, err)
					t1 := time.Now().Add(time.Second)
					require.NoError(t, os.Chtimes(dbPath, t1, t1))
					require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

					after, err := archive.GetSessionFull(t.Context(), sessionID)
					require.NoError(t, err)
					assert.Equal(t, 6, after.MessageCount)
					assert.Equal(t, 152, after.TotalOutputTokens)
				})
			}
		}
	}
}

func TestOpenCodeTightPromptOrderingAndMetadataLagWithoutHeuristic(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		cliTS          int64
		apiTS          int64
		sessUpdated    int64
		pre295         bool
		wantFullMsgs   int
		wantFullUsers  int
		wantUsageMsgs  int
		wantUsageUsers int
	}{
		{
			name:           "v295_cli_before_api_5ms_lag_1ms",
			cliTS:          1779012003000,
			apiTS:          1779012003005,
			sessUpdated:    1779012003006,
			pre295:         false,
			wantFullMsgs:   4,
			wantFullUsers:  2,
			wantUsageMsgs:  4,
			wantUsageUsers: 2,
		},
		{
			name:           "v295_api_before_cli_5ms_lag_15ms",
			apiTS:          1779012003000,
			cliTS:          1779012003005,
			sessUpdated:    1779012003020,
			pre295:         false,
			wantFullMsgs:   5,
			wantFullUsers:  3,
			wantUsageMsgs:  5,
			wantUsageUsers: 3,
		},
		{
			name:           "v294_cli_before_api_5ms_lag_1ms",
			cliTS:          1779012003000,
			apiTS:          1779012003005,
			sessUpdated:    1779012003006,
			pre295:         true,
			wantFullMsgs:   4,
			wantFullUsers:  2,
			wantUsageMsgs:  4,
			wantUsageUsers: 2,
		},
	}
	for _, tc := range cases {
		for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
			t.Run(tc.name+"_"+string(policy), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				dbPath := filepath.Join(dir, "opencode.db")
				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
				require.NoError(t, err)
				cliUserData := fmt.Sprintf(`{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":%d}}`, tc.cliTS)
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
					INSERT INTO session (id, project_id, title, time_created, time_updated)
						VALUES ('ses_tight', 'project-a', 'Tight prompts', 1779012001000, ?);
					INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
						('msg_01_cli_u', 'ses_tight', '{"role":"user","agent":"code","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"},"time":{"created":1779012001000}}', 1779012001000, 1779012001000),
						('msg_02_cli_a', 'ses_tight', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","providerID":"anthropic","mode":"code","agent":"code","path":{"cwd":"/workspace/project-a","root":"/workspace/project-a"},"tokens":{"input":100,"output":200,"reasoning":0,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"created":1779012002000}}', 1779012002000, 1779012002000),
						('msg_04_cli_u', 'ses_tight', ?, ?, ?);
					INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
						('prt_01a', 'ses_tight', 'msg_01_cli_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
						('prt_02a', 'ses_tight', 'msg_02_cli_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
						('prt_04a', 'ses_tight', 'msg_04_cli_u', '{"type":"text","text":"CLI unanswered"}', ?, ?);
					CREATE TABLE session_message (
						id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
						type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
						time_updated INTEGER NOT NULL, data TEXT NOT NULL
					);
					CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
					INSERT INTO session_message VALUES
						('msg_03_api_u','ses_tight','user',1,?,?,'{"text":"API unanswered"}');
				`, tc.sessUpdated, cliUserData, tc.cliTS, tc.cliTS, tc.cliTS, tc.cliTS, tc.apiTS, tc.apiTS)
				require.NoError(t, err)

				archive := dbtest.OpenTestDB(t)
				if policy != config.ArchiveContentFull {
					archive.SetArchiveContent(policy)
				}
				engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
					AgentDirs:      map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
					Machine:        "local",
					ArchiveContent: policy,
				})
				t.Cleanup(engine.Close)
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				if tc.pre295 {
					require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
						_, execErr := tx.ExecContext(t.Context(),
							`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = 'opencode:ses_tight'`,
						)
						return execErr
					}))
				}

				// Migrate and revert the CLI unanswered prompt, appending a replacement exchange.
				_, err = conn.ExecContext(t.Context(), `
					CREATE TABLE session_v2 (
						id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
						directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
						time_idle INTEGER
					);
					INSERT INTO session_v2 VALUES ('ses_tight','project-a',NULL,'Tight prompts','/workspace/project-a',1779012001000,1779012007000,1779012007000);
					CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
					INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
					DELETE FROM session_message WHERE session_id = 'ses_tight';
					INSERT INTO session_message VALUES
						('msg_01_cli_u','ses_tight','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
						('msg_02_cli_a','ses_tight','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":200,"cache":{"read":0,"write":0}},"cost":0.01}'),
						('msg_05_v2_u','ses_tight','user',3,1779012006000,1779012006000,'{"text":"Replacement"}'),
						('msg_06_v2_a','ses_tight','assistant',4,1779012007000,1779012007000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}},"cost":0.003,"time":{"streamed":1779012007000}}');
				`)
				require.NoError(t, err)
				t1 := time.Now().Add(time.Second)
				require.NoError(t, os.Chtimes(dbPath, t1, t1))
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

				after, err := archive.GetSessionFull(t.Context(), "opencode:ses_tight")
				require.NoError(t, err)
				wantMsgs, wantUsers := tc.wantFullMsgs, tc.wantFullUsers
				if policy == config.ArchiveContentUsage {
					wantMsgs, wantUsers = tc.wantUsageMsgs, tc.wantUsageUsers
				}
				assert.Equal(t, wantMsgs, after.MessageCount)
				assert.Equal(t, wantUsers, after.UserMessageCount)
				assert.Equal(t, 250, after.TotalOutputTokens)
			})
		}
	}
}

func TestOpenCodeV2UpgradeRound8EdgeCases(t *testing.T) {
	t.Parallel()
	rawFixture, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "opencode_v2", "messages.json"))
	require.NoError(t, err)
	type fixtureRow struct {
		ID          string          `json:"id"`
		Type        string          `json:"type"`
		Seq         int             `json:"seq"`
		TimeCreated int64           `json:"time_created"`
		TimeUpdated int64           `json:"time_updated"`
		Data        json.RawMessage `json:"data"`
	}
	var fixtureRows []fixtureRow
	require.NoError(t, json.Unmarshal(rawFixture, &fixtureRows))
	require.Len(t, fixtureRows, 4)
	var minTS, maxTS int64
	for i, r := range fixtureRows {
		if i == 0 || r.TimeCreated < minTS {
			minTS = r.TimeCreated
		}
		if r.TimeUpdated > maxTS {
			maxTS = r.TimeUpdated
		}
	}

	providers := []struct {
		name     string
		agent    parser.AgentType
		dbName   string
		idPrefix string
	}{
		{name: "opencode", agent: parser.AgentOpenCode, dbName: "opencode.db", idPrefix: "opencode:"},
		{name: "kilo", agent: parser.AgentKilo, dbName: "kilo.db", idPrefix: "kilo:"},
		{name: "mimocode", agent: parser.AgentMiMoCode, dbName: "mimocode.db", idPrefix: "mimocode:"},
		{name: "icodemate", agent: parser.AgentIcodemate, dbName: "icodemate.db", idPrefix: "icodemate:"},
	}

	t.Run("v294_mixed_undo_with_step_start_and_image_attachments_preserves_api", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, incompleteMig := range []bool{false, true} {
				for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
					name := fmt.Sprintf("%s_%s_incomplete=%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						// CLI_1 (300 tok, $0.005) -> API_1 (150 tok, $0.010) -> CLI_2 (50 tok, $0.002)
						// with two image attachments on CLI_2 prompt and step-start on CLI_2 reply (6 parts).
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r8_parts', 'project-a', 'Mixed parts', 1779012001000, 1779012006000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_cli_u', 'ses_r8_parts', '{"role":"user"}', 1779012001000, 1779012001000),
								('msg_02_cli_a', 'ses_r8_parts', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_05_cli_u', 'ses_r8_parts', '{"role":"user"}', 1779012005000, 1779012005000),
								('msg_06_cli_a', 'ses_r8_parts', '{"role":"assistant","parentID":"msg_05_cli_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r8_parts', 'msg_01_cli_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02s', 'ses_r8_parts', 'msg_02_cli_a', '{"type":"step-start"}', 1779012002000, 1779012002000),
								('prt_02a', 'ses_r8_parts', 'msg_02_cli_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r8_parts', 'msg_02_cli_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
								('prt_05a', 'ses_r8_parts', 'msg_05_cli_u', '{"type":"text","text":"CLI 2 undone"}', 1779012005000, 1779012005000),
								('prt_05b', 'ses_r8_parts', 'msg_05_cli_u', '{"type":"file","filename":"a.png","mime":"image/png","url":"data:image/png;base64,AA=="}', 1779012005000, 1779012005000),
								('prt_05c', 'ses_r8_parts', 'msg_05_cli_u', '{"type":"file","filename":"b.png","mime":"image/png","url":"data:image/png;base64,AA=="}', 1779012005000, 1779012005000),
								('prt_06s', 'ses_r8_parts', 'msg_06_cli_a', '{"type":"step-start"}', 1779012006000, 1779012006000),
								('prt_06a', 'ses_r8_parts', 'msg_06_cli_a', '{"type":"text","text":"CLI 2 reply undone"}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_r8_parts', 'msg_06_cli_a', '{"type":"step-finish","cost":0.002}', 1779012006000, 1779012006000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r8_parts','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_r8_parts','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r8_parts"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, execErr := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`,
								sessionID,
							)
							return execErr
						}))

						// Undo CLI_2 and replace with CLI_3 (80 tok, $0.004), then migrate before syncing.
						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_05_cli_u', 'msg_06_cli_a');
							DELETE FROM message WHERE id IN ('msg_05_cli_u', 'msg_06_cli_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_07_cli_u', 'ses_r8_parts', '{"role":"user"}', 1779012007000, 1779012007000),
								('msg_08_cli_a', 'ses_r8_parts', '{"role":"assistant","parentID":"msg_07_cli_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_07a', 'ses_r8_parts', 'msg_07_cli_u', '{"type":"text","text":"CLI 3 replacement"}', 1779012007000, 1779012007000),
								('prt_08a', 'ses_r8_parts', 'msg_08_cli_a', '{"type":"text","text":"CLI 3 reply"}', 1779012008000, 1779012008000),
								('prt_08b', 'ses_r8_parts', 'msg_08_cli_a', '{"type":"step-finish","cost":0.004}', 1779012008000, 1779012008000);
							UPDATE session SET time_updated = 1779012008000 WHERE id = 'ses_r8_parts';
							DELETE FROM session_message WHERE session_id = 'ses_r8_parts';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r8_parts','project-a',NULL,'Mixed parts','/workspace/project-a',1779012001000,1779012008500,1779012008500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_cli_u','ses_r8_parts','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_cli_a','ses_r8_parts','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
									('msg_07_cli_u','ses_r8_parts','user',3,1779012007000,1779012007000,'{"text":"CLI 3 replacement"}'),
									('msg_08_cli_a','ses_r8_parts','assistant',4,1779012008000,1779012008000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 3 reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
						assert.Equal(t, int64(19000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
					})
				}
			}
		}
	})

	t.Run("v295_full_mixed_cli_delete_then_migrate_then_v2_replacement_preserves_api", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, incompleteMig := range []bool{false, true} {
				for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
					name := fmt.Sprintf("%s_%s_incomplete=%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r8_v2rep', 'project-a', 'V2 replace', 1779012001000, 1779012006000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_cli_u', 'ses_r8_v2rep', '{"role":"user"}', 1779012001000, 1779012001000),
								('msg_02_cli_a', 'ses_r8_v2rep', '{"role":"assistant","parentID":"msg_01_cli_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_05_cli_u', 'ses_r8_v2rep', '{"role":"user"}', 1779012005000, 1779012005000),
								('msg_06_cli_a', 'ses_r8_v2rep', '{"role":"assistant","parentID":"msg_05_cli_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r8_v2rep', 'msg_01_cli_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r8_v2rep', 'msg_02_cli_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r8_v2rep', 'msg_02_cli_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
								('prt_05a', 'ses_r8_v2rep', 'msg_05_cli_u', '{"type":"text","text":"CLI 2 deleted"}', 1779012005000, 1779012005000),
								('prt_06a', 'ses_r8_v2rep', 'msg_06_cli_a', '{"type":"text","text":"CLI 2 reply deleted"}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_r8_v2rep', 'msg_06_cli_a', '{"type":"step-finish","cost":0.002}', 1779012006000, 1779012006000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r8_v2rep','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_r8_v2rep','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						// Delete final CLI exchange, advance legacy session.time_updated,
						// migrate, then add replacement in v2 (not in legacy message table).
						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_05_cli_u', 'msg_06_cli_a');
							DELETE FROM message WHERE id IN ('msg_05_cli_u', 'msg_06_cli_a');
							UPDATE session SET time_updated = 1779012007000 WHERE id = 'ses_r8_v2rep';
							DELETE FROM session_message WHERE session_id = 'ses_r8_v2rep';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if incompleteMig {
							t1 := time.Now().Add(time.Second)
							require.NoError(t, os.Chtimes(dbPath, t1, t1))
							require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
						}
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO session_v2 VALUES ('ses_r8_v2rep','project-a',NULL,'V2 replace','/workspace/project-a',1779012001000,1779012009000,1779012009000);
							CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
							INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
							INSERT INTO session_message VALUES
								('msg_01_cli_u','ses_r8_v2rep','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
								('msg_02_cli_a','ses_r8_v2rep','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
								('msg_07_v2_u','ses_r8_v2rep','user',3,1779012008000,1779012008000,'{"text":"V2 replacement"}'),
								('msg_08_v2_a','ses_r8_v2rep','assistant',4,1779012009000,1779012009000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"V2 reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004,"time":{"streamed":1779012009000}}');
						`)
						require.NoError(t, err)
						t2 := time.Now().Add(2 * time.Second)
						require.NoError(t, os.Chtimes(dbPath, t2, t2))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r8_v2rep"
						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
						assert.Equal(t, int64(19000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
					})
				}
			}
		}
	})

	t.Run("api_preserving_migration_does_not_resurrect_deleted_cli_or_reverted_api", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, pre295 := range []bool{false, true} {
				for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
					name := fmt.Sprintf("%s_%s_v294=%t", prov.name, policy, pre295)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						cliU := maxTS + 1000
						cliA := maxTS + 2000
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r8_pres', 'project-a', 'API preserving', ?, ?);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_cli_u', 'ses_r8_pres', '{"role":"user"}', ?, ?),
								('msg_cli_a', 'ses_r8_pres', '{"role":"assistant","parentID":"msg_cli_u","modelID":"big-pickle","tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}}}', ?, ?);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_cli_u', 'ses_r8_pres', 'msg_cli_u', '{"type":"text","text":"Temporary CLI"}', ?, ?),
								('prt_cli_a', 'ses_r8_pres', 'msg_cli_a', '{"type":"text","text":"Temporary CLI reply"}', ?, ?);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
						`, minTS, cliA, cliU, cliU, cliA, cliA, cliU, cliU, cliA, cliA)
						require.NoError(t, err)
						for _, r := range fixtureRows {
							_, err = conn.ExecContext(t.Context(),
								`INSERT INTO session_message VALUES (?, 'ses_r8_pres', ?, ?, ?, ?, ?)`,
								r.ID, r.Type, r.Seq, r.TimeCreated, r.TimeUpdated, string(r.Data),
							)
							require.NoError(t, err)
						}

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r8_pres"
						if pre295 {
							require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
								_, execErr := tx.ExecContext(t.Context(),
									`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`,
									sessionID,
								)
								return execErr
							}))
						}

						// Remove the CLI exchange, run API-preserving migration (legacy tables
						// remain intact with 0 rows for this session, API rows preserved in v2),
						// and append an 80-token v2 exchange.
						v2U := cliA + 1000
						v2A := cliA + 2000
						_, err = conn.ExecContext(t.Context(), fmt.Sprintf(`
							DELETE FROM part WHERE session_id = 'ses_r8_pres';
							DELETE FROM message WHERE session_id = 'ses_r8_pres';
							UPDATE session SET time_updated = %d WHERE id = 'ses_r8_pres';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
							INSERT INTO session_v2 VALUES ('ses_r8_pres','project-a',NULL,'API preserving','/workspace/project-a',%d,%d,%d);
							CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
							INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
							INSERT INTO session_message VALUES
								('msg_v2_u','ses_r8_pres','user',20,%d,%d,'{"text":"V2 follow-up"}'),
								('msg_v2_a','ses_r8_pres','assistant',21,%d,%d,'{"model":{"id":"big-pickle"},"content":[{"type":"text","text":"V2 reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0,"time":{"streamed":%d}}');
						`, cliA+500, minTS, v2A, v2A, v2U, v2U, v2A, v2A, v2A))
						require.NoError(t, err)
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 182, after.TotalOutputTokens)
					})
				}
			}
		}
	})

	t.Run("v295_api_only_committed_revert_and_system_message_count", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, dropLegacy := range []bool{false, true} {
				for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
					name := fmt.Sprintf("%s_%s_drop=%t", prov.name, policy, dropLegacy)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						// Sub-case A: intact API-only migration + 50-token v2 append must report
						// 6 messages (never double-counting the existing system message).
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r8_api', 'project-a', 'API intact', ?, ?);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
						`, minTS, maxTS)
						require.NoError(t, err)
						for _, r := range fixtureRows {
							_, err = conn.ExecContext(t.Context(),
								`INSERT INTO session_message VALUES (?, 'ses_r8_api', ?, ?, ?, ?, ?)`,
								r.ID, r.Type, r.Seq, r.TimeCreated, r.TimeUpdated, string(r.Data),
							)
							require.NoError(t, err)
						}

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						v2U := maxTS + 1000
						v2A := maxTS + 2000
						_, err = conn.ExecContext(t.Context(), fmt.Sprintf(`
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
							INSERT INTO session_v2 VALUES ('ses_r8_api','project-a',NULL,'API intact','/workspace/project-a',%d,%d,%d);
							CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
							INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
							INSERT INTO session_message VALUES
								('msg_v2_u','ses_r8_api','user',20,%d,%d,'{"text":"V2 prompt"}'),
								('msg_v2_a','ses_r8_api','assistant',21,%d,%d,'{"model":{"id":"big-pickle"},"content":[{"type":"text","text":"V2 reply"}],"tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}},"cost":0,"time":{"streamed":%d}}');
						`, minTS, v2A, v2A, v2U, v2U, v2A, v2A, v2A))
						require.NoError(t, err)
						if dropLegacy {
							_, err = conn.ExecContext(t.Context(), `DROP TABLE part; DROP TABLE message; DROP TABLE session;`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r8_api"
						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 152, after.TotalOutputTokens)

						// Sub-case B: v295 API-only committed revert before first post-migration
						// sync must not resurrect the reverted API assistant message.
						dir2 := t.TempDir()
						dbPath2 := filepath.Join(dir2, prov.dbName)
						conn2, err := sql.Open("sqlite3", dbPath2)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn2.Close() })
						_, err = conn2.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn2.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r8_apirev', 'project-a', 'API revert', ?, ?);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
						`, minTS, maxTS)
						require.NoError(t, err)
						for _, r := range fixtureRows {
							_, err = conn2.ExecContext(t.Context(),
								`INSERT INTO session_message VALUES (?, 'ses_r8_apirev', ?, ?, ?, ?, ?)`,
								r.ID, r.Type, r.Seq, r.TimeCreated, r.TimeUpdated, string(r.Data),
							)
							require.NoError(t, err)
						}

						archive2 := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive2.SetArchiveContent(policy)
						}
						engine2 := syncengine.NewEngine(t.Context(), archive2, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir2}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine2.Close)
						require.Equal(t, 1, engine2.SyncAll(t.Context(), nil).Synced)

						// Migrate API-preservingly and commit a revert dropping the last two API rows
						// (the system row and the 25-token final assistant reply), leaving 2 rows / 77 tokens.
						_, err = conn2.ExecContext(t.Context(), `
							DELETE FROM session_message WHERE id IN (?, ?);
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
							INSERT INTO session_v2 VALUES ('ses_r8_apirev','project-a',NULL,'API revert','/workspace/project-a',?,?,?);
							CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
							INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
						`, fixtureRows[2].ID, fixtureRows[3].ID, minTS, maxTS+1000, maxTS+1000)
						require.NoError(t, err)
						if dropLegacy {
							_, err = conn2.ExecContext(t.Context(), `DROP TABLE part; DROP TABLE message; DROP TABLE session;`)
							require.NoError(t, err)
						}
						t2 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath2, t2, t2))
						require.Equal(t, 1, engine2.SyncAll(t.Context(), nil).Synced)

						revID := prov.idPrefix + "ses_r8_apirev"
						afterRev, err := archive2.GetSessionFull(t.Context(), revID)
						require.NoError(t, err)
						assert.Equal(t, 2, afterRev.MessageCount)
						assert.Equal(t, 77, afterRev.TotalOutputTokens)
					})
				}
			}
		}
	})
}

func TestOpenCodeV2UpgradeRound9Pre295UndoEdgeCases(t *testing.T) {
	t.Parallel()
	providers := []struct {
		name     string
		agent    parser.AgentType
		dbName   string
		idPrefix string
	}{
		{name: "opencode", agent: parser.AgentOpenCode, dbName: "opencode.db", idPrefix: "opencode:"},
		{name: "kilo", agent: parser.AgentKilo, dbName: "kilo.db", idPrefix: "kilo:"},
		{name: "mimocode", agent: parser.AgentMiMoCode, dbName: "mimocode.db", idPrefix: "mimocode:"},
		{name: "icodemate", agent: parser.AgentIcodemate, dbName: "icodemate.db", idPrefix: "icodemate:"},
	}

	// Subtest 1: Multiple CLI undos before replacement and migration.
	t.Run("multiple_cli_undos_before_replacement_and_migration", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, incompleteMig := range []bool{false, true} {
				for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
					name := fmt.Sprintf("%s_%s_incomplete=%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r9_multi', 'project-a', 'Multi undo', 1779012001000, 1779012006000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r9_multi', '{"role":"user"}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r9_multi', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_03_u', 'ses_r9_multi', '{"role":"user"}', 1779012003000, 1779012003000),
								('msg_04_a', 'ses_r9_multi', '{"role":"assistant","parentID":"msg_03_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":60,"cache":{"read":0,"write":0}}}', 1779012004000, 1779012004000),
								('msg_05_u', 'ses_r9_multi', '{"role":"user"}', 1779012005000, 1779012005000),
								('msg_06_a', 'ses_r9_multi', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r9_multi', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r9_multi', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r9_multi', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
								('prt_03a', 'ses_r9_multi', 'msg_03_u', '{"type":"text","text":"CLI 2 undone"}', 1779012003000, 1779012003000),
								('prt_04a', 'ses_r9_multi', 'msg_04_a', '{"type":"text","text":"CLI 2 reply undone"}', 1779012004000, 1779012004000),
								('prt_04b', 'ses_r9_multi', 'msg_04_a', '{"type":"step-finish","cost":0.003}', 1779012004000, 1779012004000),
								('prt_05a', 'ses_r9_multi', 'msg_05_u', '{"type":"text","text":"CLI 3 undone"}', 1779012005000, 1779012005000),
								('prt_06a', 'ses_r9_multi', 'msg_06_a', '{"type":"text","text":"CLI 3 reply undone"}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_r9_multi', 'msg_06_a', '{"type":"step-finish","cost":0.002}', 1779012006000, 1779012006000);
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r9_multi"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_03_u', 'msg_04_a', 'msg_05_u', 'msg_06_a');
							DELETE FROM message WHERE id IN ('msg_03_u', 'msg_04_a', 'msg_05_u', 'msg_06_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_07_u', 'ses_r9_multi', '{"role":"user"}', 1779012007000, 1779012007000),
								('msg_08_a', 'ses_r9_multi', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_07a', 'ses_r9_multi', 'msg_07_u', '{"type":"text","text":"CLI 4 replacement"}', 1779012007000, 1779012007000),
								('prt_08a', 'ses_r9_multi', 'msg_08_a', '{"type":"text","text":"CLI 4 reply"}', 1779012008000, 1779012008000),
								('prt_08b', 'ses_r9_multi', 'msg_08_a', '{"type":"step-finish","cost":0.004}', 1779012008000, 1779012008000);
							UPDATE session SET time_updated = 1779012008000 WHERE id = 'ses_r9_multi';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r9_multi','project-a',NULL,'Multi undo','/workspace/project-a',1779012001000,1779012008500,1779012008500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r9_multi','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r9_multi','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
									('msg_07_u','ses_r9_multi','user',3,1779012007000,1779012007000,'{"text":"CLI 4 replacement"}'),
									('msg_08_a','ses_r9_multi','assistant',4,1779012008000,1779012008000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 4 reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 4, after.MessageCount)
						assert.Equal(t, 2, after.UserMessageCount)
						assert.Equal(t, 380, after.TotalOutputTokens)
						assert.Equal(t, int64(9000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
					})
				}
			}
		}
	})

	// Subtest 2: Missing single legacy step-finish cost part + CLI append + migration preserves API.
	t.Run("missing_step_finish_part_preserves_api_exchange", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, incompleteMig := range []bool{false, true} {
				for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
					name := fmt.Sprintf("%s_%s_incomplete=%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r9_sf', 'project-a', 'Missing step-finish', 1779012001000, 1779012004000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r9_sf', '{"role":"user"}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r9_sf', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r9_sf', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r9_sf', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r9_sf', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r9_sf','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_r9_sf','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r9_sf"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						// Remove 1 legacy step-finish part on surviving msg_02_a, append CLI 2, and migrate.
						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE id = 'prt_02b';
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_05_u', 'ses_r9_sf', '{"role":"user"}', 1779012005000, 1779012005000),
								('msg_06_a', 'ses_r9_sf', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_05a', 'ses_r9_sf', 'msg_05_u', '{"type":"text","text":"CLI 2"}', 1779012005000, 1779012005000),
								('prt_06a', 'ses_r9_sf', 'msg_06_a', '{"type":"text","text":"CLI 2 reply"}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_r9_sf', 'msg_06_a', '{"type":"step-finish","cost":0.004}', 1779012006000, 1779012006000);
							UPDATE session SET time_updated = 1779012006000 WHERE id = 'ses_r9_sf';
							DELETE FROM session_message WHERE session_id = 'ses_r9_sf';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r9_sf','project-a',NULL,'Missing step-finish','/workspace/project-a',1779012001000,1779012006500,1779012006500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r9_sf','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r9_sf','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0}'),
									('msg_05_u','ses_r9_sf','user',3,1779012005000,1779012005000,'{"text":"CLI 2"}'),
									('msg_06_a','ses_r9_sf','assistant',4,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 2 reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
						assert.Equal(t, int64(19000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
					})
				}
			}
		}
	})

	// Subtest 3: Undo final /review (whose subtask user row was omitted by v294) preserves API.
	t.Run("undo_final_review_preserves_api_exchange", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, incompleteMig := range []bool{false, true} {
				for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
					name := fmt.Sprintf("%s_%s_incomplete=%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						// Simulate v294 archive: msg_05_subtask existed in legacy message+part
						// tables (so opencode-child:v1 recorded its part), while v294 skipped
						// subtask parts and emitted only msg_06_review.
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r9_rev', 'project-a', 'Review undo', 1779012001000, 1779012006000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r9_rev', '{"role":"user"}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r9_rev', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_05_subtask', 'ses_r9_rev', '{"role":"user"}', 1779012005000, 1779012005000),
								('msg_06_review', 'ses_r9_rev', '{"role":"assistant","parentID":"msg_05_subtask","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r9_rev', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r9_rev', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r9_rev', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
								('prt_05a', 'ses_r9_rev', 'msg_05_subtask', '{"type":"subtask","prompt":"","command":"","agent":"review"}', 1779012005000, 1779012005000),
								('prt_06a', 'ses_r9_rev', 'msg_06_review', '{"type":"tool","callID":"call_rev","tool":"task","state":{"status":"completed","input":{"description":"review"},"output":"ok"}}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_r9_rev', 'msg_06_review', '{"type":"step-finish","cost":0.002}', 1779012006000, 1779012006000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r9_rev','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_r9_rev','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r9_rev"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_05_subtask', 'msg_06_review');
							DELETE FROM message WHERE id IN ('msg_05_subtask', 'msg_06_review');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_07_u', 'ses_r9_rev', '{"role":"user"}', 1779012007000, 1779012007000),
								('msg_08_a', 'ses_r9_rev', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_07a', 'ses_r9_rev', 'msg_07_u', '{"type":"text","text":"CLI replacement"}', 1779012007000, 1779012007000),
								('prt_08a', 'ses_r9_rev', 'msg_08_a', '{"type":"text","text":"CLI reply"}', 1779012008000, 1779012008000),
								('prt_08b', 'ses_r9_rev', 'msg_08_a', '{"type":"step-finish","cost":0.004}', 1779012008000, 1779012008000);
							UPDATE session SET time_updated = 1779012008000 WHERE id = 'ses_r9_rev';
							DELETE FROM session_message WHERE session_id = 'ses_r9_rev';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r9_rev','project-a',NULL,'Review undo','/workspace/project-a',1779012001000,1779012008500,1779012008500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r9_rev','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r9_rev','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
									('msg_07_u','ses_r9_rev','user',3,1779012007000,1779012007000,'{"text":"CLI replacement"}'),
									('msg_08_a','ses_r9_rev','assistant',4,1779012008000,1779012008000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
						assert.Equal(t, int64(19000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
					})
				}
			}
		}
	})

	// Subtest 4: API exchange last chronologically, undo last CLI exchange before migration.
	t.Run("api_last_chronologically_undo_last_cli_preserves_api", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, incompleteMig := range []bool{false, true} {
				for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
					name := fmt.Sprintf("%s_%s_incomplete=%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						// CLI1 (1000..2000), CLI2 (3000..4000, session.time_updated=4000),
						// API (5000..6000 in session_message).
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r9_apilast', 'project-a', 'API last', 1779012001000, 1779012004000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r9_apilast', '{"role":"user"}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r9_apilast', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_03_u', 'ses_r9_apilast', '{"role":"user"}', 1779012003000, 1779012003000),
								('msg_04_a', 'ses_r9_apilast', '{"role":"assistant","parentID":"msg_03_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}}}', 1779012004000, 1779012004000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r9_apilast', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r9_apilast', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r9_apilast', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
								('prt_03a', 'ses_r9_apilast', 'msg_03_u', '{"type":"text","text":"CLI 2 undone"}', 1779012003000, 1779012003000),
								('prt_04a', 'ses_r9_apilast', 'msg_04_a', '{"type":"text","text":"CLI 2 reply undone"}', 1779012004000, 1779012004000),
								('prt_04b', 'ses_r9_apilast', 'msg_04_a', '{"type":"step-finish","cost":0.002}', 1779012004000, 1779012004000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_05_api_u','ses_r9_apilast','user',1,1779012005000,1779012005000,'{"text":"API prompt"}'),
								('msg_06_api_a','ses_r9_apilast','assistant',2,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012006000}}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r9_apilast"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_03_u', 'msg_04_a');
							DELETE FROM message WHERE id IN ('msg_03_u', 'msg_04_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_07_u', 'ses_r9_apilast', '{"role":"user"}', 1779012007000, 1779012007000),
								('msg_08_a', 'ses_r9_apilast', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_07a', 'ses_r9_apilast', 'msg_07_u', '{"type":"text","text":"CLI 3 replacement"}', 1779012007000, 1779012007000),
								('prt_08a', 'ses_r9_apilast', 'msg_08_a', '{"type":"text","text":"CLI 3 reply"}', 1779012008000, 1779012008000),
								('prt_08b', 'ses_r9_apilast', 'msg_08_a', '{"type":"step-finish","cost":0.004}', 1779012008000, 1779012008000);
							UPDATE session SET time_updated = 1779012008000 WHERE id = 'ses_r9_apilast';
							DELETE FROM session_message WHERE session_id = 'ses_r9_apilast';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r9_apilast','project-a',NULL,'API last','/workspace/project-a',1779012001000,1779012008500,1779012008500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r9_apilast','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r9_apilast','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
									('msg_07_u','ses_r9_apilast','user',3,1779012007000,1779012007000,'{"text":"CLI 3 replacement"}'),
									('msg_08_a','ses_r9_apilast','assistant',4,1779012008000,1779012008000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 3 reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
						assert.Equal(t, int64(19000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
					})
				}
			}
		}
	})

	// Subtest 5: Undone CLI prompt carrying synthetic attached text keeps exact user prompt count in usage-only mode.
	t.Run("undone_cli_prompt_with_synthetic_attached_text_preserves_user_count", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, incompleteMig := range []bool{false, true} {
				for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
					name := fmt.Sprintf("%s_%s_incomplete=%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r9_synth', 'project-a', 'Synthetic attach', 1779012001000, 1779012006000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r9_synth', '{"role":"user"}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r9_synth', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_05_u', 'ses_r9_synth', '{"role":"user"}', 1779012005000, 1779012005000),
								('msg_06_a', 'ses_r9_synth', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r9_synth', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r9_synth', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r9_synth', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
								('prt_05a', 'ses_r9_synth', 'msg_05_u', '{"type":"text","text":"CLI 2 undone"}', 1779012005000, 1779012005000),
								('prt_05b', 'ses_r9_synth', 'msg_05_u', '{"type":"text","text":"Synthetic reminder","synthetic":true}', 1779012005000, 1779012005000),
								('prt_06a', 'ses_r9_synth', 'msg_06_a', '{"type":"text","text":"CLI 2 reply undone"}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_r9_synth', 'msg_06_a', '{"type":"step-finish","cost":0.002}', 1779012006000, 1779012006000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r9_synth','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_r9_synth','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r9_synth"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_05_u', 'msg_06_a');
							DELETE FROM message WHERE id IN ('msg_05_u', 'msg_06_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_07_u', 'ses_r9_synth', '{"role":"user"}', 1779012007000, 1779012007000),
								('msg_08_a', 'ses_r9_synth', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_07a', 'ses_r9_synth', 'msg_07_u', '{"type":"text","text":"CLI 3 replacement"}', 1779012007000, 1779012007000),
								('prt_08a', 'ses_r9_synth', 'msg_08_a', '{"type":"text","text":"CLI 3 reply"}', 1779012008000, 1779012008000),
								('prt_08b', 'ses_r9_synth', 'msg_08_a', '{"type":"step-finish","cost":0.004}', 1779012008000, 1779012008000);
							UPDATE session SET time_updated = 1779012008000 WHERE id = 'ses_r9_synth';
							DELETE FROM session_message WHERE session_id = 'ses_r9_synth';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r9_synth','project-a',NULL,'Synthetic attach','/workspace/project-a',1779012001000,1779012008500,1779012008500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r9_synth','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r9_synth','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
									('msg_07_u','ses_r9_synth','user',3,1779012007000,1779012007000,'{"text":"CLI 3 replacement"}'),
									('msg_08_a','ses_r9_synth','assistant',4,1779012008000,1779012008000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 3 reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
						assert.Equal(t, int64(19000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
					})
				}
			}
		}
	})
}

func TestOpenCodeV2UpgradeRound10Pre295UndoEdgeCases(t *testing.T) {
	t.Parallel()
	providers := []struct {
		name     string
		agent    parser.AgentType
		dbName   string
		idPrefix string
	}{
		{name: "opencode", agent: parser.AgentOpenCode, dbName: "opencode.db", idPrefix: "opencode:"},
		{name: "kilo", agent: parser.AgentKilo, dbName: "kilo.db", idPrefix: "kilo:"},
		{name: "mimocode", agent: parser.AgentMiMoCode, dbName: "mimocode.db", idPrefix: "mimocode:"},
		{name: "icodemate", agent: parser.AgentIcodemate, dbName: "icodemate.db", idPrefix: "icodemate:"},
	}

	// Case 1: CLI -> API -> CLI with three text attachments (each generating
	// two synthetic parts). Undoing the last CLI turn, replacing it, and
	// migrating must retain the API exchange (530 tokens, $0.019).
	t.Run("three_text_attachments_preserve_preceding_api", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
				for _, incompleteMig := range []bool{false, true} {
					name := fmt.Sprintf("%s_%s_incomplete_%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r10_att', 'project-a', 'Three attachments', 1779012001000, 1779012006000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r10_att', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r10_att', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_05_u', 'ses_r10_att', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000),
								('msg_06_a', 'ses_r10_att', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r10_att', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02s', 'ses_r10_att', 'msg_02_a', '{"type":"step-start"}', 1779012002000, 1779012002000),
								('prt_02a', 'ses_r10_att', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r10_att', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
								('prt_05a', 'ses_r10_att', 'msg_05_u', '{"type":"text","text":"Check attached files"}', 1779012005000, 1779012005000),
								('prt_05f1', 'ses_r10_att', 'msg_05_u', '{"type":"file","filename":"a.txt","mime":"text/plain","url":"data:text/plain;base64,YQ=="}', 1779012005000, 1779012005000),
								('prt_05s1a', 'ses_r10_att', 'msg_05_u', '{"type":"text","text":"Read a.txt header","synthetic":true}', 1779012005000, 1779012005000),
								('prt_05s1b', 'ses_r10_att', 'msg_05_u', '{"type":"text","text":"body a","synthetic":true}', 1779012005000, 1779012005000),
								('prt_05f2', 'ses_r10_att', 'msg_05_u', '{"type":"file","filename":"b.txt","mime":"text/plain","url":"data:text/plain;base64,Yg=="}', 1779012005000, 1779012005000),
								('prt_05s2a', 'ses_r10_att', 'msg_05_u', '{"type":"text","text":"Read b.txt header","synthetic":true}', 1779012005000, 1779012005000),
								('prt_05s2b', 'ses_r10_att', 'msg_05_u', '{"type":"text","text":"body b","synthetic":true}', 1779012005000, 1779012005000),
								('prt_05f3', 'ses_r10_att', 'msg_05_u', '{"type":"file","filename":"c.txt","mime":"text/plain","url":"data:text/plain;base64,Yw=="}', 1779012005000, 1779012005000),
								('prt_05s3a', 'ses_r10_att', 'msg_05_u', '{"type":"text","text":"Read c.txt header","synthetic":true}', 1779012005000, 1779012005000),
								('prt_05s3b', 'ses_r10_att', 'msg_05_u', '{"type":"text","text":"body c","synthetic":true}', 1779012005000, 1779012005000),
								('prt_06s', 'ses_r10_att', 'msg_06_a', '{"type":"step-start"}', 1779012006000, 1779012006000),
								('prt_06a', 'ses_r10_att', 'msg_06_a', '{"type":"text","text":"CLI 2 undone"}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_r10_att', 'msg_06_a', '{"type":"step-finish","cost":0.002}', 1779012006000, 1779012006000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r10_att','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_r10_att','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r10_att"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_05_u', 'msg_06_a');
							DELETE FROM message WHERE id IN ('msg_05_u', 'msg_06_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_07_u', 'ses_r10_att', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012007000, 1779012007000),
								('msg_08_a', 'ses_r10_att', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_07a', 'ses_r10_att', 'msg_07_u', '{"type":"text","text":"Replacement prompt"}', 1779012007000, 1779012007000),
								('prt_08s', 'ses_r10_att', 'msg_08_a', '{"type":"step-start"}', 1779012008000, 1779012008000),
								('prt_08a', 'ses_r10_att', 'msg_08_a', '{"type":"text","text":"Replacement reply"}', 1779012008000, 1779012008000),
								('prt_08b', 'ses_r10_att', 'msg_08_a', '{"type":"step-finish","cost":0.004}', 1779012008000, 1779012008000);
							UPDATE session SET time_updated = 1779012008000 WHERE id = 'ses_r10_att';
							DELETE FROM session_message WHERE session_id = 'ses_r10_att';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r10_att','project-a',NULL,'Three attachments','/workspace/project-a',1779012001000,1779012008500,1779012008500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r10_att','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r10_att','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
									('msg_07_u','ses_r10_att','user',3,1779012007000,1779012007000,'{"text":"Replacement prompt"}'),
									('msg_08_a','ses_r10_att','assistant',4,1779012008000,1779012008000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
						assert.Equal(t, int64(19000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
					})
				}
			}
		}
	})

	// Case 2: Undo two CLI exchanges where the final prompt produced separate
	// tool-call and answer assistant messages. Replace and migrate.
	t.Run("multi_undo_with_separate_tool_and_answer_assistants", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
				for _, incompleteMig := range []bool{false, true} {
					name := fmt.Sprintf("%s_%s_incomplete_%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r10_multi', 'project-a', 'Multi tool answer', 1779012001000, 1779012009000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r10_multi', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r10_multi', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_05_u', 'ses_r10_multi', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000),
								('msg_06_a', 'ses_r10_multi', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":60,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000),
								('msg_07_u', 'ses_r10_multi', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012007000, 1779012007000),
								('msg_08_tool_a', 'ses_r10_multi', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000),
								('msg_09_ans_a', 'ses_r10_multi', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}}}', 1779012009000, 1779012009000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r10_multi', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r10_multi', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r10_multi', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
								('prt_05a', 'ses_r10_multi', 'msg_05_u', '{"type":"text","text":"CLI 2 undone"}', 1779012005000, 1779012005000),
								('prt_06a', 'ses_r10_multi', 'msg_06_a', '{"type":"text","text":"CLI 2 reply undone"}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_r10_multi', 'msg_06_a', '{"type":"step-finish","cost":0.003}', 1779012006000, 1779012006000),
								('prt_07a', 'ses_r10_multi', 'msg_07_u', '{"type":"text","text":"CLI 3 undone"}', 1779012007000, 1779012007000),
								('prt_08a', 'ses_r10_multi', 'msg_08_tool_a', '{"type":"tool","callID":"tc-1","tool":"read","state":{"status":"completed","input":{"filePath":"a.go"},"output":"ok"}}', 1779012008000, 1779012008000),
								('prt_08b', 'ses_r10_multi', 'msg_08_tool_a', '{"type":"step-finish","cost":0.001}', 1779012008000, 1779012008000),
								('prt_09a', 'ses_r10_multi', 'msg_09_ans_a', '{"type":"text","text":"CLI 3 answer undone"}', 1779012009000, 1779012009000),
								('prt_09b', 'ses_r10_multi', 'msg_09_ans_a', '{"type":"step-finish","cost":0.001}', 1779012009000, 1779012009000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r10_multi','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_r10_multi','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r10_multi"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_05_u', 'msg_06_a', 'msg_07_u', 'msg_08_tool_a', 'msg_09_ans_a');
							DELETE FROM message WHERE id IN ('msg_05_u', 'msg_06_a', 'msg_07_u', 'msg_08_tool_a', 'msg_09_ans_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_10_u', 'ses_r10_multi', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012010000, 1779012010000),
								('msg_11_a', 'ses_r10_multi', '{"role":"assistant","parentID":"msg_10_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012011000, 1779012011000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_10a', 'ses_r10_multi', 'msg_10_u', '{"type":"text","text":"Replacement prompt"}', 1779012010000, 1779012010000),
								('prt_11a', 'ses_r10_multi', 'msg_11_a', '{"type":"text","text":"Replacement reply"}', 1779012011000, 1779012011000),
								('prt_11b', 'ses_r10_multi', 'msg_11_a', '{"type":"step-finish","cost":0.004}', 1779012011000, 1779012011000);
							UPDATE session SET time_updated = 1779012011000 WHERE id = 'ses_r10_multi';
							DELETE FROM session_message WHERE session_id = 'ses_r10_multi';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r10_multi','project-a',NULL,'Multi tool answer','/workspace/project-a',1779012001000,1779012011500,1779012011500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r10_multi','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r10_multi','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
									('msg_10_u','ses_r10_multi','user',3,1779012010000,1779012010000,'{"text":"Replacement prompt"}'),
									('msg_11_a','ses_r10_multi','assistant',4,1779012011000,1779012011000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
						assert.Equal(t, int64(19000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
					})
				}
			}
		}
	})

	// Case 3: CLI prompt at 3000ms, session.time_updated at 3001ms, CLI reply
	// at 4000ms, API exchange at 5000-6000ms. Undo CLI, replace, and migrate.
	t.Run("cli_reply_after_session_update_before_api", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
				for _, incompleteMig := range []bool{false, true} {
					name := fmt.Sprintf("%s_%s_incomplete_%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r10_ts', 'project-a', 'Session time lag', 1779012001000, 1779012003001);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r10_ts', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r10_ts', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_03_u', 'ses_r10_ts', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012003000, 1779012003000),
								('msg_04_a', 'ses_r10_ts', '{"role":"assistant","parentID":"msg_03_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}}}', 1779012004000, 1779012004000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r10_ts', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r10_ts', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r10_ts', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
								('prt_03a', 'ses_r10_ts', 'msg_03_u', '{"type":"text","text":"CLI 2 undone"}', 1779012003000, 1779012003000),
								('prt_04a', 'ses_r10_ts', 'msg_04_a', '{"type":"text","text":"CLI 2 reply undone"}', 1779012004000, 1779012004000),
								('prt_04b', 'ses_r10_ts', 'msg_04_a', '{"type":"step-finish","cost":0.002}', 1779012004000, 1779012004000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_05_api_u','ses_r10_ts','user',1,1779012005000,1779012005000,'{"text":"API prompt"}'),
								('msg_06_api_a','ses_r10_ts','assistant',2,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012006000}}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r10_ts"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_03_u', 'msg_04_a');
							DELETE FROM message WHERE id IN ('msg_03_u', 'msg_04_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_07_u', 'ses_r10_ts', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012007000, 1779012007000),
								('msg_08_a', 'ses_r10_ts', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_07a', 'ses_r10_ts', 'msg_07_u', '{"type":"text","text":"Replacement prompt"}', 1779012007000, 1779012007000),
								('prt_08a', 'ses_r10_ts', 'msg_08_a', '{"type":"text","text":"Replacement reply"}', 1779012008000, 1779012008000),
								('prt_08b', 'ses_r10_ts', 'msg_08_a', '{"type":"step-finish","cost":0.004}', 1779012008000, 1779012008000);
							UPDATE session SET time_updated = 1779012008000 WHERE id = 'ses_r10_ts';
							DELETE FROM session_message WHERE session_id = 'ses_r10_ts';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r10_ts','project-a',NULL,'Session time lag','/workspace/project-a',1779012001000,1779012008500,1779012008500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r10_ts','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r10_ts','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
									('msg_07_u','ses_r10_ts','user',3,1779012007000,1779012007000,'{"text":"Replacement prompt"}'),
									('msg_08_a','ses_r10_ts','assistant',4,1779012008000,1779012008000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
						assert.Equal(t, int64(19000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
					})
				}
			}
		}
	})

	// Case 4: Remove one surviving CLI step-finish after an unanswered API
	// prompt, append CLI, and migrate. Both modes keep all three user prompts.
	t.Run("missing_step_finish_preserves_unanswered_api_prompt", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
				for _, incompleteMig := range []bool{false, true} {
					name := fmt.Sprintf("%s_%s_incomplete_%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r10_unans', 'project-a', 'Unanswered API prompt', 1779012001000, 1779012003000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r10_unans', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r10_unans', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r10_unans', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r10_unans', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r10_unans', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r10_unans','user',1,1779012003000,1779012003000,'{"text":"Unanswered API prompt"}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r10_unans"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE id = 'prt_02b';
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_05_u', 'ses_r10_unans', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000),
								('msg_06_a', 'ses_r10_unans', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_05a', 'ses_r10_unans', 'msg_05_u', '{"type":"text","text":"Appended CLI"}', 1779012005000, 1779012005000),
								('prt_06a', 'ses_r10_unans', 'msg_06_a', '{"type":"text","text":"Appended reply"}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_r10_unans', 'msg_06_a', '{"type":"step-finish","cost":0.004}', 1779012006000, 1779012006000);
							UPDATE session SET time_updated = 1779012006000 WHERE id = 'ses_r10_unans';
							DELETE FROM session_message WHERE session_id = 'ses_r10_unans';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r10_unans','project-a',NULL,'Unanswered API prompt','/workspace/project-a',1779012001000,1779012006500,1779012006500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r10_unans','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r10_unans','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}'),
									('msg_05_u','ses_r10_unans','user',3,1779012005000,1779012005000,'{"text":"Appended CLI"}'),
									('msg_06_a','ses_r10_unans','assistant',4,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Appended reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 5, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 380, after.TotalOutputTokens)
					})
				}
			}
		}
	})

	// Case 5: Undo /review with a zero-token task assistant, synthetic summary
	// prompt, and summary reply. Both modes must drop the deleted task without
	// undercounting prompts.
	t.Run("review_undo_with_zero_token_task_and_synthetic_summary", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
				for _, incompleteMig := range []bool{false, true} {
					name := fmt.Sprintf("%s_%s_incomplete_%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r10_rev', 'project-a', 'Review with task', 1779012001000, 1779012008000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r10_rev', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r10_rev', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_05_sub_u', 'ses_r10_rev', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000),
								('msg_06_task_a', 'ses_r10_rev', '{"role":"assistant","parentID":"msg_05_sub_u","modelID":"claude-sonnet-4-5"}', 1779012006000, 1779012006000),
								('msg_07_sum_u', 'ses_r10_rev', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012007000, 1779012007000),
								('msg_08_sum_a', 'ses_r10_rev', '{"role":"assistant","parentID":"msg_07_sum_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r10_rev', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02s', 'ses_r10_rev', 'msg_02_a', '{"type":"step-start"}', 1779012002000, 1779012002000),
								('prt_02a', 'ses_r10_rev', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r10_rev', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
								('prt_05a', 'ses_r10_rev', 'msg_05_sub_u', '{"type":"subtask","prompt":"Review changes","description":"Code review","agent":"review"}', 1779012005000, 1779012005000),
								('prt_06a', 'ses_r10_rev', 'msg_06_task_a', '{"type":"tool","callID":"tc-rev","tool":"task","state":{"status":"completed","input":{"description":"review"},"output":"findings"}}', 1779012006000, 1779012006000),
								('prt_07a', 'ses_r10_rev', 'msg_07_sum_u', '{"type":"text","text":"Summarize review findings","synthetic":true}', 1779012007000, 1779012007000),
								('prt_08s', 'ses_r10_rev', 'msg_08_sum_a', '{"type":"step-start"}', 1779012008000, 1779012008000),
								('prt_08a', 'ses_r10_rev', 'msg_08_sum_a', '{"type":"text","text":"Summary reply undone"}', 1779012008000, 1779012008000),
								('prt_08b', 'ses_r10_rev', 'msg_08_sum_a', '{"type":"step-finish","cost":0.002}', 1779012008000, 1779012008000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r10_rev','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_r10_rev','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						// Emulate genuine v294 archive: v294 skipped subtask-only user rows.
						sessionID := prov.idPrefix + "ses_r10_rev"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							if _, err := tx.ExecContext(t.Context(),
								`DELETE FROM messages WHERE session_id = ? AND source_uuid = 'msg_05_sub_u'`,
								sessionID,
							); err != nil {
								return err
							}
							if _, err := tx.ExecContext(t.Context(),
								`UPDATE messages SET ordinal = ordinal - 1 WHERE session_id = ? AND ordinal > 4`,
								sessionID,
							); err != nil {
								return err
							}
							if _, err := tx.ExecContext(t.Context(),
								`UPDATE usage_events SET message_ordinal = message_ordinal - 1 WHERE session_id = ? AND message_ordinal > 4`,
								sessionID,
							); err != nil {
								return err
							}
							if _, err := tx.ExecContext(t.Context(),
								`DELETE FROM conversation_messages WHERE session_id = ? AND ordinal = 4`,
								sessionID,
							); err != nil {
								return err
							}
							if _, err := tx.ExecContext(t.Context(),
								`UPDATE conversation_messages SET ordinal = ordinal - 1 WHERE session_id = ? AND ordinal > 4`,
								sessionID,
							); err != nil {
								return err
							}
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294, message_count = message_count - 1, user_message_count = user_message_count - 1, next_ordinal = next_ordinal - 1 WHERE id = ?`,
								sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_05_sub_u', 'msg_06_task_a', 'msg_07_sum_u', 'msg_08_sum_a');
							DELETE FROM message WHERE id IN ('msg_05_sub_u', 'msg_06_task_a', 'msg_07_sum_u', 'msg_08_sum_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_09_u', 'ses_r10_rev', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012009000, 1779012009000),
								('msg_10_a', 'ses_r10_rev', '{"role":"assistant","parentID":"msg_09_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012010000, 1779012010000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_09a', 'ses_r10_rev', 'msg_09_u', '{"type":"text","text":"Replacement prompt"}', 1779012009000, 1779012009000),
								('prt_10s', 'ses_r10_rev', 'msg_10_a', '{"type":"step-start"}', 1779012010000, 1779012010000),
								('prt_10a', 'ses_r10_rev', 'msg_10_a', '{"type":"text","text":"Replacement reply"}', 1779012010000, 1779012010000),
								('prt_10b', 'ses_r10_rev', 'msg_10_a', '{"type":"step-finish","cost":0.004}', 1779012010000, 1779012010000);
							UPDATE session SET time_updated = 1779012010000 WHERE id = 'ses_r10_rev';
							DELETE FROM session_message WHERE session_id = 'ses_r10_rev';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r10_rev','project-a',NULL,'Review with task','/workspace/project-a',1779012001000,1779012010500,1779012010500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r10_rev','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r10_rev','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
									('msg_09_u','ses_r10_rev','user',3,1779012009000,1779012009000,'{"text":"Replacement prompt"}'),
									('msg_10_a','ses_r10_rev','assistant',4,1779012010000,1779012010000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
						assert.Equal(t, int64(19000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
					})
				}
			}
		}
	})
}

func TestOpenCodeV2UpgradeRound11Pre295AndMalformedEdgeCases(t *testing.T) {
	t.Parallel()
	providers := []struct {
		name     string
		agent    parser.AgentType
		dbName   string
		idPrefix string
	}{
		{name: "opencode", agent: parser.AgentOpenCode, dbName: "opencode.db", idPrefix: "opencode:"},
		{name: "kilo", agent: parser.AgentKilo, dbName: "kilo.db", idPrefix: "kilo:"},
		{name: "mimocode", agent: parser.AgentMiMoCode, dbName: "mimocode.db", idPrefix: "mimocode:"},
		{name: "icodemate", agent: parser.AgentIcodemate, dbName: "icodemate.db", idPrefix: "icodemate:"},
	}

	// Case 1: Multi-undo with a text attachment on the final prompt (v294 full + v295 full/usage).
	t.Run("multi_undo_with_attachment", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, v294 := range []bool{false, true} {
				policies := []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage}
				if v294 {
					policies = []config.ArchiveContent{config.ArchiveContentFull}
				}
				for _, policy := range policies {
					for _, incompleteMig := range []bool{false, true} {
						name := fmt.Sprintf("%s_v294_%t_%s_incomplete_%t", prov.name, v294, policy, incompleteMig)
						t.Run(name, func(t *testing.T) {
							t.Parallel()
							dir := t.TempDir()
							dbPath := filepath.Join(dir, prov.dbName)
							conn, err := sql.Open("sqlite3", dbPath)
							require.NoError(t, err)
							t.Cleanup(func() { _ = conn.Close() })
							_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
							require.NoError(t, err)
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
								INSERT INTO session (id, project_id, title, time_created, time_updated)
									VALUES ('ses_r11_att', 'project-a', 'Multi undo attachment', 1779012001000, 1779012009000);
								INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
									('msg_01_u', 'ses_r11_att', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
									('msg_02_a', 'ses_r11_att', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
									('msg_05_u', 'ses_r11_att', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000),
									('msg_06_a', 'ses_r11_att', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":60,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000),
									('msg_07_u', 'ses_r11_att', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012007000, 1779012007000),
									('msg_08_tool_a', 'ses_r11_att', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000),
									('msg_09_ans_a', 'ses_r11_att', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}}}', 1779012009000, 1779012009000);
								INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
									('prt_01a', 'ses_r11_att', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
									('prt_02a', 'ses_r11_att', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
									('prt_02b', 'ses_r11_att', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
									('prt_05a', 'ses_r11_att', 'msg_05_u', '{"type":"text","text":"CLI 2 undone"}', 1779012005000, 1779012005000),
									('prt_06a', 'ses_r11_att', 'msg_06_a', '{"type":"text","text":"CLI 2 reply undone"}', 1779012006000, 1779012006000),
									('prt_06b', 'ses_r11_att', 'msg_06_a', '{"type":"step-finish","cost":0.003}', 1779012006000, 1779012006000),
									('prt_07a', 'ses_r11_att', 'msg_07_u', '{"type":"text","text":"CLI 3 undone"}', 1779012007000, 1779012007000),
									('prt_07f1', 'ses_r11_att', 'msg_07_u', '{"type":"file","filename":"a.txt","mime":"text/plain","url":"data:text/plain;base64,YQ=="}', 1779012007000, 1779012007000),
									('prt_07s1a', 'ses_r11_att', 'msg_07_u', '{"type":"text","text":"Read a.txt header","synthetic":true}', 1779012007000, 1779012007000),
									('prt_07s1b', 'ses_r11_att', 'msg_07_u', '{"type":"text","text":"body a","synthetic":true}', 1779012007000, 1779012007000),
									('prt_08a', 'ses_r11_att', 'msg_08_tool_a', '{"type":"tool","callID":"tc-1","tool":"read","state":{"status":"completed","input":{"filePath":"a.go"},"output":"ok"}}', 1779012008000, 1779012008000),
									('prt_08b', 'ses_r11_att', 'msg_08_tool_a', '{"type":"step-finish","cost":0.001}', 1779012008000, 1779012008000),
									('prt_09a', 'ses_r11_att', 'msg_09_ans_a', '{"type":"text","text":"CLI 3 answer undone"}', 1779012009000, 1779012009000),
									('prt_09b', 'ses_r11_att', 'msg_09_ans_a', '{"type":"step-finish","cost":0.001}', 1779012009000, 1779012009000);
								CREATE TABLE session_message (
									id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
									type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
									time_updated INTEGER NOT NULL, data TEXT NOT NULL
								);
								CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
								INSERT INTO session_message VALUES
									('msg_03_api_u','ses_r11_att','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
									('msg_04_api_a','ses_r11_att','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
							`)
							require.NoError(t, err)

							archive := dbtest.OpenTestDB(t)
							if policy != config.ArchiveContentFull {
								archive.SetArchiveContent(policy)
							}
							engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
								AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
								Machine:        "local",
								ArchiveContent: policy,
							})
							t.Cleanup(engine.Close)
							require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

							sessionID := prov.idPrefix + "ses_r11_att"
							if v294 {
								require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
									_, err := tx.ExecContext(t.Context(),
										`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
									)
									return err
								}))
							}

							_, err = conn.ExecContext(t.Context(), `
								DELETE FROM part WHERE message_id IN ('msg_05_u', 'msg_06_a', 'msg_07_u', 'msg_08_tool_a', 'msg_09_ans_a');
								DELETE FROM message WHERE id IN ('msg_05_u', 'msg_06_a', 'msg_07_u', 'msg_08_tool_a', 'msg_09_ans_a');
								INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
									('msg_10_u', 'ses_r11_att', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012010000, 1779012010000),
									('msg_11_a', 'ses_r11_att', '{"role":"assistant","parentID":"msg_10_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012011000, 1779012011000);
								INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
									('prt_10a', 'ses_r11_att', 'msg_10_u', '{"type":"text","text":"Replacement prompt"}', 1779012010000, 1779012010000),
									('prt_11a', 'ses_r11_att', 'msg_11_a', '{"type":"text","text":"Replacement reply"}', 1779012011000, 1779012011000),
									('prt_11b', 'ses_r11_att', 'msg_11_a', '{"type":"step-finish","cost":0.004}', 1779012011000, 1779012011000);
								UPDATE session SET time_updated = 1779012011000 WHERE id = 'ses_r11_att';
								DELETE FROM session_message WHERE session_id = 'ses_r11_att';
								CREATE TABLE session_v2 (
									id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
									directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
									time_idle INTEGER
								);
							`)
							require.NoError(t, err)
							if !incompleteMig {
								_, err = conn.ExecContext(t.Context(), `
									INSERT INTO session_v2 VALUES ('ses_r11_att','project-a',NULL,'Multi undo attachment','/workspace/project-a',1779012001000,1779012011500,1779012011500);
									CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
									INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
									INSERT INTO session_message VALUES
										('msg_01_u','ses_r11_att','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
										('msg_02_a','ses_r11_att','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
										('msg_10_u','ses_r11_att','user',3,1779012010000,1779012010000,'{"text":"Replacement prompt"}'),
										('msg_11_a','ses_r11_att','assistant',4,1779012011000,1779012011000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
								`)
								require.NoError(t, err)
							}
							t1 := time.Now().Add(time.Second)
							require.NoError(t, os.Chtimes(dbPath, t1, t1))
							require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

							after, err := archive.GetSessionFull(t.Context(), sessionID)
							require.NoError(t, err)
							assert.Equal(t, 6, after.MessageCount)
							assert.Equal(t, 3, after.UserMessageCount)
							assert.Equal(t, 530, after.TotalOutputTokens)
							assert.Equal(t, int64(19000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
						})
					}
				}
			}
		}
	})

	// Case 2: Interleaved API exchange (6300-6600ms) between two undone CLI exchanges (v294 full + v295 full/usage).
	t.Run("interleaved_api_between_undone_cli_exchanges", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, v294 := range []bool{false, true} {
				policies := []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage}
				if v294 {
					policies = []config.ArchiveContent{config.ArchiveContentFull}
				}
				for _, policy := range policies {
					for _, incompleteMig := range []bool{false, true} {
						name := fmt.Sprintf("%s_v294_%t_%s_incomplete_%t", prov.name, v294, policy, incompleteMig)
						t.Run(name, func(t *testing.T) {
							t.Parallel()
							dir := t.TempDir()
							dbPath := filepath.Join(dir, prov.dbName)
							conn, err := sql.Open("sqlite3", dbPath)
							require.NoError(t, err)
							t.Cleanup(func() { _ = conn.Close() })
							_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
							require.NoError(t, err)
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
								INSERT INTO session (id, project_id, title, time_created, time_updated)
									VALUES ('ses_r11_inter', 'project-a', 'Interleaved API', 1779012001000, 1779012009000);
								INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
									('msg_01_u', 'ses_r11_inter', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
									('msg_02_a', 'ses_r11_inter', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
									('msg_05_u', 'ses_r11_inter', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000),
									('msg_06_a', 'ses_r11_inter', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":60,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000),
									('msg_07_u', 'ses_r11_inter', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012007000, 1779012007000),
									('msg_08_tool_a', 'ses_r11_inter', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000),
									('msg_09_ans_a', 'ses_r11_inter', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}}}', 1779012009000, 1779012009000);
								INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
									('prt_01a', 'ses_r11_inter', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
									('prt_02a', 'ses_r11_inter', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
									('prt_02b', 'ses_r11_inter', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
									('prt_05a', 'ses_r11_inter', 'msg_05_u', '{"type":"text","text":"CLI 2 undone"}', 1779012005000, 1779012005000),
									('prt_06a', 'ses_r11_inter', 'msg_06_a', '{"type":"text","text":"CLI 2 reply undone"}', 1779012006000, 1779012006000),
									('prt_06b', 'ses_r11_inter', 'msg_06_a', '{"type":"step-finish","cost":0.003}', 1779012006000, 1779012006000),
									('prt_07a', 'ses_r11_inter', 'msg_07_u', '{"type":"text","text":"CLI 3 undone"}', 1779012007000, 1779012007000),
									('prt_08a', 'ses_r11_inter', 'msg_08_tool_a', '{"type":"tool","callID":"tc-1","tool":"read","state":{"status":"completed","input":{"filePath":"a.go"},"output":"ok"}}', 1779012008000, 1779012008000),
									('prt_08b', 'ses_r11_inter', 'msg_08_tool_a', '{"type":"step-finish","cost":0.001}', 1779012008000, 1779012008000),
									('prt_09a', 'ses_r11_inter', 'msg_09_ans_a', '{"type":"text","text":"CLI 3 answer undone"}', 1779012009000, 1779012009000),
									('prt_09b', 'ses_r11_inter', 'msg_09_ans_a', '{"type":"step-finish","cost":0.001}', 1779012009000, 1779012009000);
								CREATE TABLE session_message (
									id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
									type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
									time_updated INTEGER NOT NULL, data TEXT NOT NULL
								);
								CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
								INSERT INTO session_message VALUES
									('msg_03_api_u','ses_r11_inter','user',1,1779012006300,1779012006300,'{"text":"API prompt"}'),
									('msg_04_api_a','ses_r11_inter','assistant',2,1779012006600,1779012006600,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012006600}}');
							`)
							require.NoError(t, err)

							archive := dbtest.OpenTestDB(t)
							if policy != config.ArchiveContentFull {
								archive.SetArchiveContent(policy)
							}
							engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
								AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
								Machine:        "local",
								ArchiveContent: policy,
							})
							t.Cleanup(engine.Close)
							require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

							sessionID := prov.idPrefix + "ses_r11_inter"
							if v294 {
								require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
									_, err := tx.ExecContext(t.Context(),
										`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
									)
									return err
								}))
							}

							_, err = conn.ExecContext(t.Context(), `
								DELETE FROM part WHERE message_id IN ('msg_05_u', 'msg_06_a', 'msg_07_u', 'msg_08_tool_a', 'msg_09_ans_a');
								DELETE FROM message WHERE id IN ('msg_05_u', 'msg_06_a', 'msg_07_u', 'msg_08_tool_a', 'msg_09_ans_a');
								INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
									('msg_10_u', 'ses_r11_inter', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012010000, 1779012010000),
									('msg_11_a', 'ses_r11_inter', '{"role":"assistant","parentID":"msg_10_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012011000, 1779012011000);
								INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
									('prt_10a', 'ses_r11_inter', 'msg_10_u', '{"type":"text","text":"Replacement prompt"}', 1779012010000, 1779012010000),
									('prt_11a', 'ses_r11_inter', 'msg_11_a', '{"type":"text","text":"Replacement reply"}', 1779012011000, 1779012011000),
									('prt_11b', 'ses_r11_inter', 'msg_11_a', '{"type":"step-finish","cost":0.004}', 1779012011000, 1779012011000);
								UPDATE session SET time_updated = 1779012011000 WHERE id = 'ses_r11_inter';
								DELETE FROM session_message WHERE session_id = 'ses_r11_inter';
								CREATE TABLE session_v2 (
									id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
									directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
									time_idle INTEGER
								);
							`)
							require.NoError(t, err)
							if !incompleteMig {
								_, err = conn.ExecContext(t.Context(), `
									INSERT INTO session_v2 VALUES ('ses_r11_inter','project-a',NULL,'Interleaved API','/workspace/project-a',1779012001000,1779012011500,1779012011500);
									CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
									INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
									INSERT INTO session_message VALUES
										('msg_01_u','ses_r11_inter','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
										('msg_02_a','ses_r11_inter','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
										('msg_10_u','ses_r11_inter','user',3,1779012010000,1779012010000,'{"text":"Replacement prompt"}'),
										('msg_11_a','ses_r11_inter','assistant',4,1779012011000,1779012011000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
								`)
								require.NoError(t, err)
							}
							t1 := time.Now().Add(time.Second)
							require.NoError(t, os.Chtimes(dbPath, t1, t1))
							require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

							after, err := archive.GetSessionFull(t.Context(), sessionID)
							require.NoError(t, err)
							assert.Equal(t, 6, after.MessageCount)
							assert.Equal(t, 3, after.UserMessageCount)
							assert.Equal(t, 530, after.TotalOutputTokens)
							assert.Equal(t, int64(19000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
						})
					}
				}
			}
		}
	})

	// Case 3: Lagging session.time_updated (5001ms between API 4000ms and undone CLI reply 6000ms).
	t.Run("lagging_session_time_updated_preserves_api", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
				for _, incompleteMig := range []bool{false, true} {
					name := fmt.Sprintf("%s_%s_incomplete_%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r11_lag', 'project-a', 'Lagging session time', 1779012001000, 1779012005001);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r11_lag', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r11_lag', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_05_u', 'ses_r11_lag', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000),
								('msg_06_a', 'ses_r11_lag', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":50,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r11_lag', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02s', 'ses_r11_lag', 'msg_02_a', '{"type":"step-start"}', 1779012002000, 1779012002000),
								('prt_02a', 'ses_r11_lag', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r11_lag', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
								('prt_05a', 'ses_r11_lag', 'msg_05_u', '{"type":"text","text":"Check attached files"}', 1779012005000, 1779012005000),
								('prt_05f1', 'ses_r11_lag', 'msg_05_u', '{"type":"file","filename":"a.txt","mime":"text/plain","url":"data:text/plain;base64,YQ=="}', 1779012005000, 1779012005000),
								('prt_05s1a', 'ses_r11_lag', 'msg_05_u', '{"type":"text","text":"Read a.txt header","synthetic":true}', 1779012005000, 1779012005000),
								('prt_05s1b', 'ses_r11_lag', 'msg_05_u', '{"type":"text","text":"body a","synthetic":true}', 1779012005000, 1779012005000),
								('prt_06s', 'ses_r11_lag', 'msg_06_a', '{"type":"step-start"}', 1779012006000, 1779012006000),
								('prt_06a', 'ses_r11_lag', 'msg_06_a', '{"type":"text","text":"CLI 2 undone"}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_r11_lag', 'msg_06_a', '{"type":"step-finish","cost":0.002}', 1779012006000, 1779012006000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r11_lag','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_r11_lag','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r11_lag"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_05_u', 'msg_06_a');
							DELETE FROM message WHERE id IN ('msg_05_u', 'msg_06_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_07_u', 'ses_r11_lag', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012007000, 1779012007000),
								('msg_08_a', 'ses_r11_lag', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_07a', 'ses_r11_lag', 'msg_07_u', '{"type":"text","text":"Replacement prompt"}', 1779012007000, 1779012007000),
								('prt_08s', 'ses_r11_lag', 'msg_08_a', '{"type":"step-start"}', 1779012008000, 1779012008000),
								('prt_08a', 'ses_r11_lag', 'msg_08_a', '{"type":"text","text":"Replacement reply"}', 1779012008000, 1779012008000),
								('prt_08b', 'ses_r11_lag', 'msg_08_a', '{"type":"step-finish","cost":0.004}', 1779012008000, 1779012008000);
							UPDATE session SET time_updated = 1779012008000 WHERE id = 'ses_r11_lag';
							DELETE FROM session_message WHERE session_id = 'ses_r11_lag';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r11_lag','project-a',NULL,'Lagging session time','/workspace/project-a',1779012001000,1779012008500,1779012008500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r11_lag','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r11_lag','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
									('msg_07_u','ses_r11_lag','user',3,1779012007000,1779012007000,'{"text":"Replacement prompt"}'),
									('msg_08_a','ses_r11_lag','assistant',4,1779012008000,1779012008000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
						assert.Equal(t, int64(19000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
					})
				}
			}
		}
	})

	// Case 4: Recoverable malformed surviving legacy part (`{}`) with intact v2 projection
	// must not resurrect deleted exchanges across v294/v295 and full/usage modes.
	t.Run("recoverable_malformed_part_does_not_resurrect_undone_exchanges", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, v294 := range []bool{false, true} {
				for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
					name := fmt.Sprintf("%s_v294_%t_%s", prov.name, v294, policy)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r11_mal', 'project-a', 'Recoverable malformed part', 1779012001000, 1779012009000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r11_mal', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r11_mal', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_05_u', 'ses_r11_mal', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000),
								('msg_06_a', 'ses_r11_mal', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":60,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000),
								('msg_07_u', 'ses_r11_mal', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012007000, 1779012007000),
								('msg_08_tool_a', 'ses_r11_mal', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000),
								('msg_09_ans_a', 'ses_r11_mal', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}}}', 1779012009000, 1779012009000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r11_mal', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r11_mal', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r11_mal', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
								('prt_05a', 'ses_r11_mal', 'msg_05_u', '{"type":"text","text":"CLI 2 undone"}', 1779012005000, 1779012005000),
								('prt_06a', 'ses_r11_mal', 'msg_06_a', '{"type":"text","text":"CLI 2 reply undone"}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_r11_mal', 'msg_06_a', '{"type":"step-finish","cost":0.003}', 1779012006000, 1779012006000),
								('prt_07a', 'ses_r11_mal', 'msg_07_u', '{"type":"text","text":"CLI 3 undone"}', 1779012007000, 1779012007000),
								('prt_08a', 'ses_r11_mal', 'msg_08_tool_a', '{"type":"tool","callID":"tc-1","tool":"read","state":{"status":"completed","input":{"filePath":"a.go"},"output":"ok"}}', 1779012008000, 1779012008000),
								('prt_08b', 'ses_r11_mal', 'msg_08_tool_a', '{"type":"step-finish","cost":0.001}', 1779012008000, 1779012008000),
								('prt_09a', 'ses_r11_mal', 'msg_09_ans_a', '{"type":"text","text":"CLI 3 answer undone"}', 1779012009000, 1779012009000),
								('prt_09b', 'ses_r11_mal', 'msg_09_ans_a', '{"type":"step-finish","cost":0.001}', 1779012009000, 1779012009000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r11_mal','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_r11_mal','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012004000}}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r11_mal"
						if v294 {
							require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
								_, err := tx.ExecContext(t.Context(),
									`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
								)
								return err
							}))
						}

						_, err = conn.ExecContext(t.Context(), `
							UPDATE part SET data = '{}' WHERE id = 'prt_02a';
							DELETE FROM part WHERE message_id IN ('msg_05_u', 'msg_06_a', 'msg_07_u', 'msg_08_tool_a', 'msg_09_ans_a');
							DELETE FROM message WHERE id IN ('msg_05_u', 'msg_06_a', 'msg_07_u', 'msg_08_tool_a', 'msg_09_ans_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_10_u', 'ses_r11_mal', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012010000, 1779012010000),
								('msg_11_a', 'ses_r11_mal', '{"role":"assistant","parentID":"msg_10_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012011000, 1779012011000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_10a', 'ses_r11_mal', 'msg_10_u', '{"type":"text","text":"Replacement prompt"}', 1779012010000, 1779012010000),
								('prt_11a', 'ses_r11_mal', 'msg_11_a', '{"type":"text","text":"Replacement reply"}', 1779012011000, 1779012011000),
								('prt_11b', 'ses_r11_mal', 'msg_11_a', '{"type":"step-finish","cost":0.004}', 1779012011000, 1779012011000);
							UPDATE session SET time_updated = 1779012011000 WHERE id = 'ses_r11_mal';
							DELETE FROM session_message WHERE session_id = 'ses_r11_mal';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
							INSERT INTO session_v2 VALUES ('ses_r11_mal','project-a',NULL,'Recoverable malformed part','/workspace/project-a',1779012001000,1779012011500,1779012011500);
							CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
							INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
							INSERT INTO session_message VALUES
								('msg_01_u','ses_r11_mal','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
								('msg_02_a','ses_r11_mal','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
								('msg_10_u','ses_r11_mal','user',3,1779012010000,1779012010000,'{"text":"Replacement prompt"}'),
								('msg_11_a','ses_r11_mal','assistant',4,1779012011000,1779012011000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
						`)
						require.NoError(t, err)
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
						assert.Equal(t, int64(19000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
					})
				}
			}
		}
	})

	// Case 5: Removing surviving text part prt_02a (instead of step-finish prt_02b)
	// must still preserve the unanswered API prompt in v294 usage-only archives.
	t.Run("missing_surviving_text_part_preserves_unanswered_api_prompt", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
				for _, incompleteMig := range []bool{false, true} {
					name := fmt.Sprintf("%s_%s_incomplete_%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r11_txt', 'project-a', 'Missing text part', 1779012001000, 1779012003000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r11_txt', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r11_txt', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r11_txt', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r11_txt', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r11_txt', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r11_txt','user',1,1779012003000,1779012003000,'{"text":"Unanswered API prompt"}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r11_txt"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE id = 'prt_02a';
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_05_u', 'ses_r11_txt', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000),
								('msg_06_a', 'ses_r11_txt', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_05a', 'ses_r11_txt', 'msg_05_u', '{"type":"text","text":"Appended CLI"}', 1779012005000, 1779012005000),
								('prt_06a', 'ses_r11_txt', 'msg_06_a', '{"type":"text","text":"Appended reply"}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_r11_txt', 'msg_06_a', '{"type":"step-finish","cost":0.004}', 1779012006000, 1779012006000);
							UPDATE session SET time_updated = 1779012006000 WHERE id = 'ses_r11_txt';
							DELETE FROM session_message WHERE session_id = 'ses_r11_txt';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r11_txt','project-a',NULL,'Missing text part','/workspace/project-a',1779012001000,1779012006500,1779012006500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r11_txt','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r11_txt','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
									('msg_05_u','ses_r11_txt','user',3,1779012005000,1779012005000,'{"text":"Appended CLI"}'),
									('msg_06_a','ses_r11_txt','assistant',4,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Appended reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 5, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 380, after.TotalOutputTokens)
					})
				}
			}
		}
	})
}

func TestOpenCodeV2UpgradeRound12EdgeCases(t *testing.T) {
	t.Parallel()
	providers := []struct {
		name     string
		agent    parser.AgentType
		dbName   string
		idPrefix string
	}{
		{name: "opencode", agent: parser.AgentOpenCode, dbName: "opencode.db", idPrefix: "opencode:"},
		{name: "kilo", agent: parser.AgentKilo, dbName: "kilo.db", idPrefix: "kilo:"},
		{name: "mimocode", agent: parser.AgentMiMoCode, dbName: "mimocode.db", idPrefix: "mimocode:"},
		{name: "icodemate", agent: parser.AgentIcodemate, dbName: "icodemate.db", idPrefix: "icodemate:"},
	}

	// Blocker 1: v294 full (and producer-shaped usage-only) preserves API history
	// when every original CLI turn is undone before replacement and migration.
	t.Run("undo_sole_cli_preserves_api_history", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
				for _, incompleteMig := range []bool{false, true} {
					name := fmt.Sprintf("%s_%s_incomplete_%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r12_sole', 'project-a', 'Undo sole CLI', 1779012001000, 1779012003001);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r12_sole', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r12_sole', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r12_sole', 'msg_01_u', '{"type":"text","text":"CLI 1 undone"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r12_sole', 'msg_02_a', '{"type":"text","text":"CLI 1 reply undone"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r12_sole', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r12_sole','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_r12_sole','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r12_sole"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_01_u', 'msg_02_a');
							DELETE FROM message WHERE id IN ('msg_01_u', 'msg_02_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_05_u', 'ses_r12_sole', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012010000, 1779012010000),
								('msg_06_a', 'ses_r12_sole', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012011000, 1779012011000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_05a', 'ses_r12_sole', 'msg_05_u', '{"type":"text","text":"Replacement prompt"}', 1779012010000, 1779012010000),
								('prt_06a', 'ses_r12_sole', 'msg_06_a', '{"type":"text","text":"Replacement reply"}', 1779012011000, 1779012011000),
								('prt_06b', 'ses_r12_sole', 'msg_06_a', '{"type":"step-finish","cost":0.004}', 1779012011000, 1779012011000);
							UPDATE session SET time_updated = 1779012011000 WHERE id = 'ses_r12_sole';
							DELETE FROM session_message WHERE session_id = 'ses_r12_sole';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r12_sole','project-a',NULL,'Undo sole CLI','/workspace/project-a',1779012001000,1779012011500,1779012011500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_05_u','ses_r12_sole','user',1,1779012010000,1779012010000,'{"text":"Replacement prompt"}'),
									('msg_06_a','ses_r12_sole','assistant',2,1779012011000,1779012011000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 4, after.MessageCount)
						assert.Equal(t, 2, after.UserMessageCount)
						assert.Equal(t, 230, after.TotalOutputTokens)
					})
				}
			}
		}
	})

	// Blocker 2: Staging a CLI revert and clearing it (unrevert / redo) advances
	// session.time_updated without deleting messages; migrating must preserve
	// all archived CLI + API history (450 tokens) in both v294 and v295.
	t.Run("undo_then_redo_unrevert_preserves_api_history", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, v294 := range []bool{false, true} {
				for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
					name := fmt.Sprintf("%s_v294_%t_%s", prov.name, v294, policy)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r12_unrev', 'project-a', 'Undo then redo', 1779012001000, 1779012004000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r12_unrev', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r12_unrev', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r12_unrev', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r12_unrev', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r12_unrev', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r12_unrev','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_r12_unrev','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r12_unrev"
						if v294 {
							require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
								_, err := tx.ExecContext(t.Context(),
									`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
								)
								return err
							}))
						}

						// Stage a CLI revert at 4500 ms, clear it (unrevert) at
						// 5000 ms without deleting messages, then migrate.
						_, err = conn.ExecContext(t.Context(), `
							UPDATE session SET time_updated = 1779012005000 WHERE id = 'ses_r12_unrev';
							DELETE FROM session_message WHERE session_id = 'ses_r12_unrev';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
							INSERT INTO session_v2 VALUES ('ses_r12_unrev','project-a',NULL,'Undo then redo','/workspace/project-a',1779012001000,1779012005500,1779012005500);
							CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
							INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
							INSERT INTO session_message VALUES
								('msg_01_u','ses_r12_unrev','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
								('msg_02_a','ses_r12_unrev','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}');
						`)
						require.NoError(t, err)
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 4, after.MessageCount)
						assert.Equal(t, 2, after.UserMessageCount)
						assert.Equal(t, 450, after.TotalOutputTokens)
					})
				}
			}
		}
	})

	// Blocker 3: v294 usage-only drops both tool and answer steps of an undone
	// multi-step CLI prompt when session.time_updated falls between prompt and
	// tool step (7001 ms).
	t.Run("v294_usage_drops_multistep_cli_answer_with_lagging_session_time", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
				for _, incompleteMig := range []bool{false, true} {
					name := fmt.Sprintf("%s_%s_incomplete_%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r12_multi', 'project-a', 'Multi-step lag', 1779012001000, 1779012007001);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r12_multi', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r12_multi', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_07_u', 'ses_r12_multi', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012007000, 1779012007000),
								('msg_08_tool_a', 'ses_r12_multi', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000),
								('msg_09_ans_a', 'ses_r12_multi', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}}}', 1779012009000, 1779012009000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r12_multi', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r12_multi', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r12_multi', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
								('prt_07a', 'ses_r12_multi', 'msg_07_u', '{"type":"text","text":"CLI 2 undone"}', 1779012007000, 1779012007000),
								('prt_08a', 'ses_r12_multi', 'msg_08_tool_a', '{"type":"tool","callID":"tc-1","tool":"read","state":{"status":"completed","input":{"filePath":"a.go"},"output":"ok"}}', 1779012008000, 1779012008000),
								('prt_08b', 'ses_r12_multi', 'msg_08_tool_a', '{"type":"step-finish","cost":0.001}', 1779012008000, 1779012008000),
								('prt_09a', 'ses_r12_multi', 'msg_09_ans_a', '{"type":"text","text":"CLI 2 answer undone"}', 1779012009000, 1779012009000),
								('prt_09b', 'ses_r12_multi', 'msg_09_ans_a', '{"type":"step-finish","cost":0.001}', 1779012009000, 1779012009000);
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r12_multi"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_07_u', 'msg_08_tool_a', 'msg_09_ans_a');
							DELETE FROM message WHERE id IN ('msg_07_u', 'msg_08_tool_a', 'msg_09_ans_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_10_u', 'ses_r12_multi', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012010000, 1779012010000),
								('msg_11_a', 'ses_r12_multi', '{"role":"assistant","parentID":"msg_10_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012011000, 1779012011000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_10a', 'ses_r12_multi', 'msg_10_u', '{"type":"text","text":"Replacement prompt"}', 1779012010000, 1779012010000),
								('prt_11a', 'ses_r12_multi', 'msg_11_a', '{"type":"text","text":"Replacement reply"}', 1779012011000, 1779012011000),
								('prt_11b', 'ses_r12_multi', 'msg_11_a', '{"type":"step-finish","cost":0.004}', 1779012011000, 1779012011000);
							UPDATE session SET time_updated = 1779012011000 WHERE id = 'ses_r12_multi';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r12_multi','project-a',NULL,'Multi-step lag','/workspace/project-a',1779012001000,1779012011500,1779012011500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r12_multi','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r12_multi','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
									('msg_10_u','ses_r12_multi','user',3,1779012010000,1779012010000,'{"text":"Replacement prompt"}'),
									('msg_11_a','ses_r12_multi','assistant',4,1779012011000,1779012011000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 4, after.MessageCount)
						assert.Equal(t, 2, after.UserMessageCount)
						assert.Equal(t, 380, after.TotalOutputTokens)
						assert.Equal(t, int64(9000), sumOpenCodeRecordedCostMicrodollars(t, archive, sessionID))
					})
				}
			}
		}
	})

	// Blocker 4: v295 usage-only preserves missing CLI prompt count when prt_01a
	// is deleted and its v2 projection has empty text.
	t.Run("v295_usage_preserves_zero_part_cli_prompt_count", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, v294 := range []bool{false, true} {
				for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
					for _, incompleteMig := range []bool{false, true} {
						name := fmt.Sprintf("%s_v294_%t_%s_incomplete_%t", prov.name, v294, policy, incompleteMig)
						t.Run(name, func(t *testing.T) {
							t.Parallel()
							dir := t.TempDir()
							dbPath := filepath.Join(dir, prov.dbName)
							conn, err := sql.Open("sqlite3", dbPath)
							require.NoError(t, err)
							t.Cleanup(func() { _ = conn.Close() })
							_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
							require.NoError(t, err)
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
								INSERT INTO session (id, project_id, title, time_created, time_updated)
									VALUES ('ses_r12_usr', 'project-a', 'Missing user part', 1779012001000, 1779012003000);
								INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
									('msg_01_u', 'ses_r12_usr', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
									('msg_02_a', 'ses_r12_usr', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000);
								INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
									('prt_01a', 'ses_r12_usr', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
									('prt_02a', 'ses_r12_usr', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
									('prt_02b', 'ses_r12_usr', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000);
								CREATE TABLE session_message (
									id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
									type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
									time_updated INTEGER NOT NULL, data TEXT NOT NULL
								);
								CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
								INSERT INTO session_message VALUES
									('msg_03_api_u','ses_r12_usr','user',1,1779012003000,1779012003000,'{"text":"Unanswered API prompt"}');
							`)
							require.NoError(t, err)

							archive := dbtest.OpenTestDB(t)
							if policy != config.ArchiveContentFull {
								archive.SetArchiveContent(policy)
							}
							engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
								AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
								Machine:        "local",
								ArchiveContent: policy,
							})
							t.Cleanup(engine.Close)
							require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

							sessionID := prov.idPrefix + "ses_r12_usr"
							if v294 {
								require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
									_, err := tx.ExecContext(t.Context(),
										`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
									)
									return err
								}))
							}

							_, err = conn.ExecContext(t.Context(), `
								DELETE FROM part WHERE id = 'prt_01a';
								INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
									('msg_05_u', 'ses_r12_usr', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000),
									('msg_06_a', 'ses_r12_usr', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
								INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
									('prt_05a', 'ses_r12_usr', 'msg_05_u', '{"type":"text","text":"Appended CLI"}', 1779012005000, 1779012005000),
									('prt_06a', 'ses_r12_usr', 'msg_06_a', '{"type":"text","text":"Appended reply"}', 1779012006000, 1779012006000),
									('prt_06b', 'ses_r12_usr', 'msg_06_a', '{"type":"step-finish","cost":0.004}', 1779012006000, 1779012006000);
								UPDATE session SET time_updated = 1779012006000 WHERE id = 'ses_r12_usr';
								DELETE FROM session_message WHERE session_id = 'ses_r12_usr';
								CREATE TABLE session_v2 (
									id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
									directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
									time_idle INTEGER
								);
							`)
							require.NoError(t, err)
							if !incompleteMig {
								_, err = conn.ExecContext(t.Context(), `
									INSERT INTO session_v2 VALUES ('ses_r12_usr','project-a',NULL,'Missing user part','/workspace/project-a',1779012001000,1779012006500,1779012006500);
									CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
									INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
									INSERT INTO session_message VALUES
										('msg_01_u','ses_r12_usr','user',1,1779012001000,1779012001000,'{"text":""}'),
										('msg_02_a','ses_r12_usr','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
										('msg_05_u','ses_r12_usr','user',3,1779012005000,1779012005000,'{"text":"Appended CLI"}'),
										('msg_06_a','ses_r12_usr','assistant',4,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Appended reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
								`)
								require.NoError(t, err)
							}
							t1 := time.Now().Add(time.Second)
							require.NoError(t, os.Chtimes(dbPath, t1, t1))
							require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

							after, err := archive.GetSessionFull(t.Context(), sessionID)
							require.NoError(t, err)
							assert.Equal(t, 5, after.MessageCount)
							assert.Equal(t, 3, after.UserMessageCount)
							assert.Equal(t, 380, after.TotalOutputTokens)
						})
					}
				}
			}
		}
	})

	// Blocker 5: Producer-shaped v294 usage-only archives (API emits cost: 0
	// without time.streamed while CLI retains explicit step-finish cost,
	// including $0) resolve both multi-undo with attachment and interleaved API
	// exchanges to 530 tokens, 6 messages, 3 users.
	t.Run("v294_usage_producer_shaped_cost_distinguishes_cli_and_api", func(t *testing.T) {
		t.Parallel()
		for _, scenario := range []string{"multi_undo_attachment", "interleaved_api", "multi_undo_attachment_zero_cli_cost"} {
			for _, prov := range providers {
				for _, incompleteMig := range []bool{false, true} {
					name := fmt.Sprintf("%s_%s_incomplete_%t", scenario, prov.name, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)

						cliCost1, cliCost2, cliCost3 := "0.005", "0.003", "0.001"
						if scenario == "multi_undo_attachment_zero_cli_cost" {
							cliCost1, cliCost2, cliCost3 = "0", "0", "0"
						}
						apiUts, apiAts := "1779012003000", "1779012004000"
						attachParts := `
							('prt_07f1', 'ses_r12_prod', 'msg_07_u', '{"type":"file","filename":"a.txt","mime":"text/plain","url":"data:text/plain;base64,YQ=="}', 1779012007000, 1779012007000),
							('prt_07s1a', 'ses_r12_prod', 'msg_07_u', '{"type":"text","text":"Read a.txt header","synthetic":true}', 1779012007000, 1779012007000),
							('prt_07s1b', 'ses_r12_prod', 'msg_07_u', '{"type":"text","text":"body a","synthetic":true}', 1779012007000, 1779012007000),`
						if scenario == "interleaved_api" {
							apiUts, apiAts = "1779012006300", "1779012006600"
							attachParts = ""
						}

						_, err = conn.ExecContext(t.Context(), fmt.Sprintf(`
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r12_prod', 'project-a', 'Producer-shaped v294', 1779012001000, 1779012009000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r12_prod', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r12_prod', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_05_u', 'ses_r12_prod', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000),
								('msg_06_a', 'ses_r12_prod', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":60,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000),
								('msg_07_u', 'ses_r12_prod', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012007000, 1779012007000),
								('msg_08_tool_a', 'ses_r12_prod', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000),
								('msg_09_ans_a', 'ses_r12_prod', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}}}', 1779012009000, 1779012009000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r12_prod', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r12_prod', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r12_prod', 'msg_02_a', '{"type":"step-finish","cost":%s}', 1779012002000, 1779012002000),
								('prt_05a', 'ses_r12_prod', 'msg_05_u', '{"type":"text","text":"CLI 2 undone"}', 1779012005000, 1779012005000),
								('prt_06a', 'ses_r12_prod', 'msg_06_a', '{"type":"text","text":"CLI 2 reply undone"}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_r12_prod', 'msg_06_a', '{"type":"step-finish","cost":%s}', 1779012006000, 1779012006000),
								('prt_07a', 'ses_r12_prod', 'msg_07_u', '{"type":"text","text":"CLI 3 undone"}', 1779012007000, 1779012007000),
								%s
								('prt_08a', 'ses_r12_prod', 'msg_08_tool_a', '{"type":"tool","callID":"tc-1","tool":"read","state":{"status":"completed","input":{"filePath":"a.go"},"output":"ok"}}', 1779012008000, 1779012008000),
								('prt_08b', 'ses_r12_prod', 'msg_08_tool_a', '{"type":"step-finish","cost":%s}', 1779012008000, 1779012008000),
								('prt_09a', 'ses_r12_prod', 'msg_09_ans_a', '{"type":"text","text":"CLI 3 answer undone"}', 1779012009000, 1779012009000),
								('prt_09b', 'ses_r12_prod', 'msg_09_ans_a', '{"type":"step-finish","cost":%s}', 1779012009000, 1779012009000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r12_prod','user',1,%s,%s,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_r12_prod','assistant',2,%s,%s,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0}');
						`, cliCost1, cliCost2, attachParts, cliCost3, cliCost3, apiUts, apiUts, apiAts, apiAts))
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						archive.SetArchiveContent(config.ArchiveContentUsage)
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: config.ArchiveContentUsage,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r12_prod"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_05_u', 'msg_06_a', 'msg_07_u', 'msg_08_tool_a', 'msg_09_ans_a');
							DELETE FROM message WHERE id IN ('msg_05_u', 'msg_06_a', 'msg_07_u', 'msg_08_tool_a', 'msg_09_ans_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_10_u', 'ses_r12_prod', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012010000, 1779012010000),
								('msg_11_a', 'ses_r12_prod', '{"role":"assistant","parentID":"msg_10_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012011000, 1779012011000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_10a', 'ses_r12_prod', 'msg_10_u', '{"type":"text","text":"Replacement prompt"}', 1779012010000, 1779012010000),
								('prt_11a', 'ses_r12_prod', 'msg_11_a', '{"type":"text","text":"Replacement reply"}', 1779012011000, 1779012011000),
								('prt_11b', 'ses_r12_prod', 'msg_11_a', '{"type":"step-finish","cost":0.004}', 1779012011000, 1779012011000);
							UPDATE session SET time_updated = 1779012011000 WHERE id = 'ses_r12_prod';
							DELETE FROM session_message WHERE session_id = 'ses_r12_prod';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), fmt.Sprintf(`
								INSERT INTO session_v2 VALUES ('ses_r12_prod','project-a',NULL,'Producer-shaped v294','/workspace/project-a',1779012001000,1779012011500,1779012011500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r12_prod','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r12_prod','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":%s}'),
									('msg_10_u','ses_r12_prod','user',3,1779012010000,1779012010000,'{"text":"Replacement prompt"}'),
									('msg_11_a','ses_r12_prod','assistant',4,1779012011000,1779012011000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`, cliCost1))
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
					})
				}
			}
		}
	})
}

func TestOpenCodeV2UpgradeRound13EdgeCases(t *testing.T) {
	t.Parallel()
	providers := []struct {
		name     string
		agent    parser.AgentType
		dbName   string
		idPrefix string
	}{
		{name: "opencode", agent: parser.AgentOpenCode, dbName: "opencode.db", idPrefix: "opencode:"},
		{name: "kilo", agent: parser.AgentKilo, dbName: "kilo.db", idPrefix: "kilo:"},
		{name: "mimocode", agent: parser.AgentMiMoCode, dbName: "mimocode.db", idPrefix: "mimocode:"},
		{name: "icodemate", agent: parser.AgentIcodemate, dbName: "icodemate.db", idPrefix: "icodemate:"},
	}

	// Blocker 1: v294 usage-only interleaved API with missing CLI cost records.
	t.Run("v294_usage_interleaved_api_missing_cli_cost_records", func(t *testing.T) {
		t.Parallel()
		type variant struct {
			name    string
			has02b  bool
			has06b  bool
			has08b  bool
			has09b  bool
			apiJSON string
		}
		variants := []variant{
			{
				name:    "missing_surviving_cli_cost",
				has06b:  true,
				has08b:  true,
				has09b:  true,
				apiJSON: `{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0}`,
			},
			{
				name:    "missing_surviving_and_cli3_costs",
				has06b:  true,
				apiJSON: `{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0}`,
			},
			{
				name:    "missing_all_cli_costs_with_costed_api",
				apiJSON: `{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012006600}}`,
			},
		}
		for _, v := range variants {
			for _, prov := range providers {
				for _, incompleteMig := range []bool{false, true} {
					name := fmt.Sprintf("%s_%s_incomplete_%t", v.name, prov.name, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						var extraParts strings.Builder
						if v.has02b {
							extraParts.WriteString(",('prt_02b', 'ses_r13_inter', 'msg_02_a', '{\"type\":\"step-finish\",\"cost\":0.005}', 1779012002000, 1779012002000)")
						}
						if v.has06b {
							extraParts.WriteString(",('prt_06b', 'ses_r13_inter', 'msg_06_a', '{\"type\":\"step-finish\",\"cost\":0.003}', 1779012006000, 1779012006000)")
						}
						if v.has08b {
							extraParts.WriteString(",('prt_08b', 'ses_r13_inter', 'msg_08_tool_a', '{\"type\":\"step-finish\",\"cost\":0.001}', 1779012008000, 1779012008000)")
						}
						if v.has09b {
							extraParts.WriteString(",('prt_09b', 'ses_r13_inter', 'msg_09_ans_a', '{\"type\":\"step-finish\",\"cost\":0.001}', 1779012009000, 1779012009000)")
						}
						_, err = conn.ExecContext(t.Context(), fmt.Sprintf(`
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r13_inter', 'project-a', 'Interleaved missing cost', 1779012001000, 1779012009000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r13_inter', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r13_inter', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_05_u', 'ses_r13_inter', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000),
								('msg_06_a', 'ses_r13_inter', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":60,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000),
								('msg_07_u', 'ses_r13_inter', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012007000, 1779012007000),
								('msg_08_tool_a', 'ses_r13_inter', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}}}', 1779012008000, 1779012008000),
								('msg_09_ans_a', 'ses_r13_inter', '{"role":"assistant","parentID":"msg_07_u","modelID":"claude-sonnet-4-5","tokens":{"input":10,"output":25,"cache":{"read":0,"write":0}}}', 1779012009000, 1779012009000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r13_inter', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r13_inter', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_05a', 'ses_r13_inter', 'msg_05_u', '{"type":"text","text":"CLI 2 undone"}', 1779012005000, 1779012005000),
								('prt_06a', 'ses_r13_inter', 'msg_06_a', '{"type":"text","text":"CLI 2 reply undone"}', 1779012006000, 1779012006000),
								('prt_07a', 'ses_r13_inter', 'msg_07_u', '{"type":"text","text":"CLI 3 undone"}', 1779012007000, 1779012007000),
								('prt_08a', 'ses_r13_inter', 'msg_08_tool_a', '{"type":"tool","callID":"tc-1","tool":"read","state":{"status":"completed","input":{"filePath":"a.go"},"output":"ok"}}', 1779012008000, 1779012008000),
								('prt_09a', 'ses_r13_inter', 'msg_09_ans_a', '{"type":"text","text":"CLI 3 answer undone"}', 1779012009000, 1779012009000)%s;
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r13_inter','user',1,1779012006300,1779012006300,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_r13_inter','assistant',2,1779012006600,1779012006600,'%s');
						`, extraParts.String(), v.apiJSON))
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						archive.SetArchiveContent(config.ArchiveContentUsage)
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: config.ArchiveContentUsage,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r13_inter"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_05_u', 'msg_06_a', 'msg_07_u', 'msg_08_tool_a', 'msg_09_ans_a');
							DELETE FROM message WHERE id IN ('msg_05_u', 'msg_06_a', 'msg_07_u', 'msg_08_tool_a', 'msg_09_ans_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_10_u', 'ses_r13_inter', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012010000, 1779012010000),
								('msg_11_a', 'ses_r13_inter', '{"role":"assistant","parentID":"msg_10_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012011000, 1779012011000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_10a', 'ses_r13_inter', 'msg_10_u', '{"type":"text","text":"Replacement prompt"}', 1779012010000, 1779012010000),
								('prt_11a', 'ses_r13_inter', 'msg_11_a', '{"type":"text","text":"Replacement reply"}', 1779012011000, 1779012011000),
								('prt_11b', 'ses_r13_inter', 'msg_11_a', '{"type":"step-finish","cost":0.004}', 1779012011000, 1779012011000);
							UPDATE session SET time_updated = 1779012011000 WHERE id = 'ses_r13_inter';
							DELETE FROM session_message WHERE session_id = 'ses_r13_inter';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r13_inter','project-a',NULL,'Interleaved missing cost','/workspace/project-a',1779012001000,1779012011500,1779012011500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r13_inter','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r13_inter','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0}'),
									('msg_10_u','ses_r13_inter','user',3,1779012010000,1779012010000,'{"text":"Replacement prompt"}'),
									('msg_11_a','ses_r13_inter','assistant',4,1779012011000,1779012011000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
					})
				}
			}
		}
	})

	// Blocker 2: v294 usage-only unanswered CLI prompt with two text attachments
	// undone after CLI 300 + API 150 preserves API 150 (530 tokens).
	t.Run("v294_usage_undone_unanswered_cli_prompt_with_two_attachments", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, incompleteMig := range []bool{false, true} {
				name := fmt.Sprintf("%s_incomplete_%t", prov.name, incompleteMig)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					dir := t.TempDir()
					dbPath := filepath.Join(dir, prov.dbName)
					conn, err := sql.Open("sqlite3", dbPath)
					require.NoError(t, err)
					t.Cleanup(func() { _ = conn.Close() })
					_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
					require.NoError(t, err)
					_, err = conn.ExecContext(t.Context(), `
						INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
						INSERT INTO session (id, project_id, title, time_created, time_updated)
							VALUES ('ses_r13_att', 'project-a', 'Unanswered CLI attach', 1779012001000, 1779012005000);
						INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
							('msg_01_u', 'ses_r13_att', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
							('msg_02_a', 'ses_r13_att', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
							('msg_05_u', 'ses_r13_att', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000);
						INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
							('prt_01a', 'ses_r13_att', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
							('prt_02a', 'ses_r13_att', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
							('prt_02b', 'ses_r13_att', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
							('prt_05a', 'ses_r13_att', 'msg_05_u', '{"type":"text","text":"Unanswered with attachments"}', 1779012005000, 1779012005000),
							('prt_05f1', 'ses_r13_att', 'msg_05_u', '{"type":"file","filename":"a.txt","mime":"text/plain","url":"data:text/plain;base64,YQ=="}', 1779012005000, 1779012005000),
							('prt_05s1a', 'ses_r13_att', 'msg_05_u', '{"type":"text","text":"Read a.txt header","synthetic":true}', 1779012005000, 1779012005000),
							('prt_05s1b', 'ses_r13_att', 'msg_05_u', '{"type":"text","text":"body a","synthetic":true}', 1779012005000, 1779012005000),
							('prt_05f2', 'ses_r13_att', 'msg_05_u', '{"type":"file","filename":"b.txt","mime":"text/plain","url":"data:text/plain;base64,Yg=="}', 1779012005000, 1779012005000),
							('prt_05s2a', 'ses_r13_att', 'msg_05_u', '{"type":"text","text":"Read b.txt header","synthetic":true}', 1779012005000, 1779012005000),
							('prt_05s2b', 'ses_r13_att', 'msg_05_u', '{"type":"text","text":"body b","synthetic":true}', 1779012005000, 1779012005000);
						CREATE TABLE session_message (
							id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
							type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
							time_updated INTEGER NOT NULL, data TEXT NOT NULL
						);
						CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
						INSERT INTO session_message VALUES
							('msg_03_api_u','ses_r13_att','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
							('msg_04_api_a','ses_r13_att','assistant',2,1779012004000,1779012004000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0}');
					`)
					require.NoError(t, err)

					archive := dbtest.OpenTestDB(t)
					archive.SetArchiveContent(config.ArchiveContentUsage)
					engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
						AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
						Machine:        "local",
						ArchiveContent: config.ArchiveContentUsage,
					})
					t.Cleanup(engine.Close)
					require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

					sessionID := prov.idPrefix + "ses_r13_att"
					require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
						_, err := tx.ExecContext(t.Context(),
							`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
						)
						return err
					}))

					_, err = conn.ExecContext(t.Context(), `
						DELETE FROM part WHERE message_id = 'msg_05_u';
						DELETE FROM message WHERE id = 'msg_05_u';
						INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
							('msg_10_u', 'ses_r13_att', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012010000, 1779012010000),
							('msg_11_a', 'ses_r13_att', '{"role":"assistant","parentID":"msg_10_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012011000, 1779012011000);
						INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
							('prt_10a', 'ses_r13_att', 'msg_10_u', '{"type":"text","text":"Replacement prompt"}', 1779012010000, 1779012010000),
							('prt_11a', 'ses_r13_att', 'msg_11_a', '{"type":"text","text":"Replacement reply"}', 1779012011000, 1779012011000),
							('prt_11b', 'ses_r13_att', 'msg_11_a', '{"type":"step-finish","cost":0.004}', 1779012011000, 1779012011000);
						UPDATE session SET time_updated = 1779012011000 WHERE id = 'ses_r13_att';
						DELETE FROM session_message WHERE session_id = 'ses_r13_att';
						CREATE TABLE session_v2 (
							id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
							directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
							time_idle INTEGER
						);
					`)
					require.NoError(t, err)
					if !incompleteMig {
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO session_v2 VALUES ('ses_r13_att','project-a',NULL,'Unanswered CLI attach','/workspace/project-a',1779012001000,1779012011500,1779012011500);
							CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
							INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
							INSERT INTO session_message VALUES
								('msg_01_u','ses_r13_att','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
								('msg_02_a','ses_r13_att','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
								('msg_10_u','ses_r13_att','user',3,1779012010000,1779012010000,'{"text":"Replacement prompt"}'),
								('msg_11_a','ses_r13_att','assistant',4,1779012011000,1779012011000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
						`)
						require.NoError(t, err)
					}
					t1 := time.Now().Add(time.Second)
					require.NoError(t, os.Chtimes(dbPath, t1, t1))
					require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

					after, err := archive.GetSessionFull(t.Context(), sessionID)
					require.NoError(t, err)
					assert.Equal(t, 6, after.MessageCount)
					assert.Equal(t, 3, after.UserMessageCount)
					assert.Equal(t, 530, after.TotalOutputTokens)
				})
			}
		}
	})

	// Blocker 3: v294 usage-only undo sole CLI 300 with an unanswered API prompt
	// does not resurrect the undone 300-token CLI answer (80 tokens).
	t.Run("v294_usage_undo_sole_cli_with_unanswered_api_prompt", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, incompleteMig := range []bool{false, true} {
				name := fmt.Sprintf("%s_incomplete_%t", prov.name, incompleteMig)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					dir := t.TempDir()
					dbPath := filepath.Join(dir, prov.dbName)
					conn, err := sql.Open("sqlite3", dbPath)
					require.NoError(t, err)
					t.Cleanup(func() { _ = conn.Close() })
					_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
					require.NoError(t, err)
					_, err = conn.ExecContext(t.Context(), `
						INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
						INSERT INTO session (id, project_id, title, time_created, time_updated)
							VALUES ('ses_r13_uapi', 'project-a', 'Unanswered API prompt', 1779012001000, 1779012003001);
						INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
							('msg_01_u', 'ses_r13_uapi', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
							('msg_02_a', 'ses_r13_uapi', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000);
						INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
							('prt_01a', 'ses_r13_uapi', 'msg_01_u', '{"type":"text","text":"CLI 1 undone"}', 1779012001000, 1779012001000),
							('prt_02a', 'ses_r13_uapi', 'msg_02_a', '{"type":"text","text":"CLI 1 reply undone"}', 1779012002000, 1779012002000),
							('prt_02b', 'ses_r13_uapi', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000);
						CREATE TABLE session_message (
							id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
							type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
							time_updated INTEGER NOT NULL, data TEXT NOT NULL
						);
						CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
						INSERT INTO session_message VALUES
							('msg_03_api_u','ses_r13_uapi','user',1,1779012003000,1779012003000,'{"text":"Unanswered API prompt"}');
					`)
					require.NoError(t, err)

					archive := dbtest.OpenTestDB(t)
					archive.SetArchiveContent(config.ArchiveContentUsage)
					engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
						AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
						Machine:        "local",
						ArchiveContent: config.ArchiveContentUsage,
					})
					t.Cleanup(engine.Close)
					require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

					sessionID := prov.idPrefix + "ses_r13_uapi"
					require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
						_, err := tx.ExecContext(t.Context(),
							`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
						)
						return err
					}))

					_, err = conn.ExecContext(t.Context(), `
						DELETE FROM part WHERE message_id IN ('msg_01_u', 'msg_02_a');
						DELETE FROM message WHERE id IN ('msg_01_u', 'msg_02_a');
						INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
							('msg_05_u', 'ses_r13_uapi', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012010000, 1779012010000),
							('msg_06_a', 'ses_r13_uapi', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012011000, 1779012011000);
						INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
							('prt_05a', 'ses_r13_uapi', 'msg_05_u', '{"type":"text","text":"Replacement prompt"}', 1779012010000, 1779012010000),
							('prt_06a', 'ses_r13_uapi', 'msg_06_a', '{"type":"text","text":"Replacement reply"}', 1779012011000, 1779012011000),
							('prt_06b', 'ses_r13_uapi', 'msg_06_a', '{"type":"step-finish","cost":0.004}', 1779012011000, 1779012011000);
						UPDATE session SET time_updated = 1779012011000 WHERE id = 'ses_r13_uapi';
						DELETE FROM session_message WHERE session_id = 'ses_r13_uapi';
						CREATE TABLE session_v2 (
							id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
							directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
							time_idle INTEGER
						);
					`)
					require.NoError(t, err)
					if !incompleteMig {
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO session_v2 VALUES ('ses_r13_uapi','project-a',NULL,'Unanswered API prompt','/workspace/project-a',1779012001000,1779012011500,1779012011500);
							CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
							INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
							INSERT INTO session_message VALUES
								('msg_05_u','ses_r13_uapi','user',1,1779012010000,1779012010000,'{"text":"Replacement prompt"}'),
								('msg_06_a','ses_r13_uapi','assistant',2,1779012011000,1779012011000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
						`)
						require.NoError(t, err)
					}
					t1 := time.Now().Add(time.Second)
					require.NoError(t, os.Chtimes(dbPath, t1, t1))
					require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

					after, err := archive.GetSessionFull(t.Context(), sessionID)
					require.NoError(t, err)
					assert.Equal(t, 3, after.MessageCount)
					assert.Equal(t, 2, after.UserMessageCount)
					assert.Equal(t, 80, after.TotalOutputTokens)
				})
			}
		}
	})

	// Blocker 4: v294 full and usage-only overlapping API (3000-6300 ms) and
	// undone CLI (5000-6000 ms) with session.time_updated at 5001 ms drops CLI
	// 60 and preserves API 150 (530 tokens).
	t.Run("v294_overlapping_api_and_undone_cli_with_session_time", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
				for _, incompleteMig := range []bool{false, true} {
					name := fmt.Sprintf("%s_%s_incomplete_%t", prov.name, policy, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r13_ovl', 'project-a', 'Overlapping API', 1779012001000, 1779012005001);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r13_ovl', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r13_ovl', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
								('msg_05_u', 'ses_r13_ovl', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000),
								('msg_06_a', 'ses_r13_ovl', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":20,"output":60,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r13_ovl', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r13_ovl', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r13_ovl', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
								('prt_05a', 'ses_r13_ovl', 'msg_05_u', '{"type":"text","text":"CLI 2 undone"}', 1779012005000, 1779012005000),
								('prt_06a', 'ses_r13_ovl', 'msg_06_a', '{"type":"text","text":"CLI 2 reply undone"}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_r13_ovl', 'msg_06_a', '{"type":"step-finish","cost":0.003}', 1779012006000, 1779012006000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r13_ovl','user',1,1779012003000,1779012003000,'{"text":"API prompt"}'),
								('msg_04_api_a','ses_r13_ovl','assistant',2,1779012006300,1779012006300,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"API reply"}],"tokens":{"input":50,"output":150,"cache":{"read":0,"write":0}},"cost":0.01,"time":{"streamed":1779012006300}}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						if policy != config.ArchiveContentFull {
							archive.SetArchiveContent(policy)
						}
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: policy,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r13_ovl"
						require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
							_, err := tx.ExecContext(t.Context(),
								`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
							)
							return err
						}))

						_, err = conn.ExecContext(t.Context(), `
							DELETE FROM part WHERE message_id IN ('msg_05_u', 'msg_06_a');
							DELETE FROM message WHERE id IN ('msg_05_u', 'msg_06_a');
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_10_u', 'ses_r13_ovl', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012010000, 1779012010000),
								('msg_11_a', 'ses_r13_ovl', '{"role":"assistant","parentID":"msg_10_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012011000, 1779012011000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_10a', 'ses_r13_ovl', 'msg_10_u', '{"type":"text","text":"Replacement prompt"}', 1779012010000, 1779012010000),
								('prt_11a', 'ses_r13_ovl', 'msg_11_a', '{"type":"text","text":"Replacement reply"}', 1779012011000, 1779012011000),
								('prt_11b', 'ses_r13_ovl', 'msg_11_a', '{"type":"step-finish","cost":0.004}', 1779012011000, 1779012011000);
							UPDATE session SET time_updated = 1779012011000 WHERE id = 'ses_r13_ovl';
							DELETE FROM session_message WHERE session_id = 'ses_r13_ovl';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r13_ovl','project-a',NULL,'Overlapping API','/workspace/project-a',1779012001000,1779012011500,1779012011500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r13_ovl','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
									('msg_02_a','ses_r13_ovl','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
									('msg_10_u','ses_r13_ovl','user',3,1779012010000,1779012010000,'{"text":"Replacement prompt"}'),
									('msg_11_a','ses_r13_ovl','assistant',4,1779012011000,1779012011000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 6, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 530, after.TotalOutputTokens)
					})
				}
			}
		}
	})

	// Blocker 5: v294 usage-only undo of a 40-token CLI answer containing only
	// step-start and step-finish parts drops it (380 tokens).
	t.Run("v294_usage_undo_step_start_finish_only_cli_answer", func(t *testing.T) {
		t.Parallel()
		for _, prov := range providers {
			for _, incompleteMig := range []bool{false, true} {
				name := fmt.Sprintf("%s_incomplete_%t", prov.name, incompleteMig)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					dir := t.TempDir()
					dbPath := filepath.Join(dir, prov.dbName)
					conn, err := sql.Open("sqlite3", dbPath)
					require.NoError(t, err)
					t.Cleanup(func() { _ = conn.Close() })
					_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
					require.NoError(t, err)
					_, err = conn.ExecContext(t.Context(), `
						INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
						INSERT INTO session (id, project_id, title, time_created, time_updated)
							VALUES ('ses_r13_step', 'project-a', 'Step-only CLI answer', 1779012001000, 1779012006000);
						INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
							('msg_01_u', 'ses_r13_step', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
							('msg_02_a', 'ses_r13_step', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000),
							('msg_05_u', 'ses_r13_step', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000),
							('msg_06_a', 'ses_r13_step', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":15,"output":40,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
						INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
							('prt_01a', 'ses_r13_step', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
							('prt_02s', 'ses_r13_step', 'msg_02_a', '{"type":"step-start"}', 1779012002000, 1779012002000),
							('prt_02a', 'ses_r13_step', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
							('prt_02b', 'ses_r13_step', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000),
							('prt_05a', 'ses_r13_step', 'msg_05_u', '{"type":"text","text":"CLI 2 undone"}', 1779012005000, 1779012005000),
							('prt_06s', 'ses_r13_step', 'msg_06_a', '{"type":"step-start"}', 1779012006000, 1779012006000),
							('prt_06b', 'ses_r13_step', 'msg_06_a', '{"type":"step-finish","cost":0.002}', 1779012006000, 1779012006000);
					`)
					require.NoError(t, err)

					archive := dbtest.OpenTestDB(t)
					archive.SetArchiveContent(config.ArchiveContentUsage)
					engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
						AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
						Machine:        "local",
						ArchiveContent: config.ArchiveContentUsage,
					})
					t.Cleanup(engine.Close)
					require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

					sessionID := prov.idPrefix + "ses_r13_step"
					require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
						_, err := tx.ExecContext(t.Context(),
							`UPDATE sessions SET source_version = '', data_version = 294 WHERE id = ?`, sessionID,
						)
						return err
					}))

					_, err = conn.ExecContext(t.Context(), `
						DELETE FROM part WHERE message_id IN ('msg_05_u', 'msg_06_a');
						DELETE FROM message WHERE id IN ('msg_05_u', 'msg_06_a');
						INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
							('msg_10_u', 'ses_r13_step', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012010000, 1779012010000),
							('msg_11_a', 'ses_r13_step', '{"role":"assistant","parentID":"msg_10_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012011000, 1779012011000);
						INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
							('prt_10a', 'ses_r13_step', 'msg_10_u', '{"type":"text","text":"Replacement prompt"}', 1779012010000, 1779012010000),
							('prt_11s', 'ses_r13_step', 'msg_11_a', '{"type":"step-start"}', 1779012011000, 1779012011000),
							('prt_11a', 'ses_r13_step', 'msg_11_a', '{"type":"text","text":"Replacement reply"}', 1779012011000, 1779012011000),
							('prt_11b', 'ses_r13_step', 'msg_11_a', '{"type":"step-finish","cost":0.004}', 1779012011000, 1779012011000);
						UPDATE session SET time_updated = 1779012011000 WHERE id = 'ses_r13_step';
						CREATE TABLE session_v2 (
							id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
							directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
							time_idle INTEGER
						);
						CREATE TABLE session_message (
							id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
							type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
							time_updated INTEGER NOT NULL, data TEXT NOT NULL
						);
						CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
					`)
					require.NoError(t, err)
					if !incompleteMig {
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO session_v2 VALUES ('ses_r13_step','project-a',NULL,'Step-only CLI answer','/workspace/project-a',1779012001000,1779012011500,1779012011500);
							CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
							INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
							INSERT INTO session_message VALUES
								('msg_01_u','ses_r13_step','user',1,1779012001000,1779012001000,'{"text":"CLI 1"}'),
								('msg_02_a','ses_r13_step','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
								('msg_10_u','ses_r13_step','user',3,1779012010000,1779012010000,'{"text":"Replacement prompt"}'),
								('msg_11_a','ses_r13_step','assistant',4,1779012011000,1779012011000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Replacement reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
						`)
						require.NoError(t, err)
					}
					t1 := time.Now().Add(time.Second)
					require.NoError(t, os.Chtimes(dbPath, t1, t1))
					require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

					after, err := archive.GetSessionFull(t.Context(), sessionID)
					require.NoError(t, err)
					assert.Equal(t, 4, after.MessageCount)
					assert.Equal(t, 2, after.UserMessageCount)
					assert.Equal(t, 380, after.TotalOutputTokens)
				})
			}
		}
	})

	// Blocker 6: v295 usage-only preserves user prompt count when prt_01a is
	// replaced with empty text or {} instead of deleted.
	t.Run("v295_usage_preserves_empty_or_invalid_user_part_prompt_count", func(t *testing.T) {
		t.Parallel()
		for _, partPayload := range []struct {
			name string
			data string
		}{
			{name: "empty_text", data: `{"type":"text","text":""}`},
			{name: "empty_object", data: `{}`},
		} {
			for _, prov := range providers {
				for _, incompleteMig := range []bool{false, true} {
					name := fmt.Sprintf("%s_%s_incomplete_%t", partPayload.name, prov.name, incompleteMig)
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						dbPath := filepath.Join(dir, prov.dbName)
						conn, err := sql.Open("sqlite3", dbPath)
						require.NoError(t, err)
						t.Cleanup(func() { _ = conn.Close() })
						_, err = conn.ExecContext(t.Context(), syncenv.OpenCodeLikeSchema)
						require.NoError(t, err)
						_, err = conn.ExecContext(t.Context(), `
							INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a');
							INSERT INTO session (id, project_id, title, time_created, time_updated)
								VALUES ('ses_r13_emp', 'project-a', 'Empty user part', 1779012001000, 1779012003000);
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_01_u', 'ses_r13_emp', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012001000, 1779012001000),
								('msg_02_a', 'ses_r13_emp', '{"role":"assistant","parentID":"msg_01_u","modelID":"claude-sonnet-4-5","tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}}}', 1779012002000, 1779012002000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_01a', 'ses_r13_emp', 'msg_01_u', '{"type":"text","text":"CLI 1"}', 1779012001000, 1779012001000),
								('prt_02a', 'ses_r13_emp', 'msg_02_a', '{"type":"text","text":"CLI 1 reply"}', 1779012002000, 1779012002000),
								('prt_02b', 'ses_r13_emp', 'msg_02_a', '{"type":"step-finish","cost":0.005}', 1779012002000, 1779012002000);
							CREATE TABLE session_message (
								id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
								type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
								time_updated INTEGER NOT NULL, data TEXT NOT NULL
							);
							CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
							INSERT INTO session_message VALUES
								('msg_03_api_u','ses_r13_emp','user',1,1779012003000,1779012003000,'{"text":"Unanswered API prompt"}');
						`)
						require.NoError(t, err)

						archive := dbtest.OpenTestDB(t)
						archive.SetArchiveContent(config.ArchiveContentUsage)
						engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
							AgentDirs:      map[parser.AgentType][]string{prov.agent: {dir}},
							Machine:        "local",
							ArchiveContent: config.ArchiveContentUsage,
						})
						t.Cleanup(engine.Close)
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						sessionID := prov.idPrefix + "ses_r13_emp"
						_, err = conn.ExecContext(t.Context(), `
							UPDATE part SET data = ? WHERE id = 'prt_01a';
							INSERT INTO message (id, session_id, data, time_created, time_updated) VALUES
								('msg_05_u', 'ses_r13_emp', '{"role":"user","model":{"providerID":"anthropic","modelID":"claude-sonnet-4-5"}}', 1779012005000, 1779012005000),
								('msg_06_a', 'ses_r13_emp', '{"role":"assistant","parentID":"msg_05_u","modelID":"claude-sonnet-4-5","tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}}}', 1779012006000, 1779012006000);
							INSERT INTO part (id, session_id, message_id, data, time_created, time_updated) VALUES
								('prt_05a', 'ses_r13_emp', 'msg_05_u', '{"type":"text","text":"Appended CLI"}', 1779012005000, 1779012005000),
								('prt_06a', 'ses_r13_emp', 'msg_06_a', '{"type":"text","text":"Appended reply"}', 1779012006000, 1779012006000),
								('prt_06b', 'ses_r13_emp', 'msg_06_a', '{"type":"step-finish","cost":0.004}', 1779012006000, 1779012006000);
							UPDATE session SET time_updated = 1779012006000 WHERE id = 'ses_r13_emp';
							DELETE FROM session_message WHERE session_id = 'ses_r13_emp';
							CREATE TABLE session_v2 (
								id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, title TEXT,
								directory TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL,
								time_idle INTEGER
							);
						`, partPayload.data)
						require.NoError(t, err)
						if !incompleteMig {
							_, err = conn.ExecContext(t.Context(), `
								INSERT INTO session_v2 VALUES ('ses_r13_emp','project-a',NULL,'Empty user part','/workspace/project-a',1779012001000,1779012006500,1779012006500);
								CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT NOT NULL);
								INSERT INTO kv VALUES ('migration.v1-v2', '{"phase":"completed"}');
								INSERT INTO session_message VALUES
									('msg_01_u','ses_r13_emp','user',1,1779012001000,1779012001000,'{"text":""}'),
									('msg_02_a','ses_r13_emp','assistant',2,1779012002000,1779012002000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"CLI 1 reply"}],"tokens":{"input":100,"output":300,"cache":{"read":0,"write":0}},"cost":0.005}'),
									('msg_05_u','ses_r13_emp','user',3,1779012005000,1779012005000,'{"text":"Appended CLI"}'),
									('msg_06_a','ses_r13_emp','assistant',4,1779012006000,1779012006000,'{"model":{"id":"claude-sonnet-4-5"},"content":[{"type":"text","text":"Appended reply"}],"tokens":{"input":30,"output":80,"cache":{"read":0,"write":0}},"cost":0.004}');
							`)
							require.NoError(t, err)
						}
						t1 := time.Now().Add(time.Second)
						require.NoError(t, os.Chtimes(dbPath, t1, t1))
						require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

						after, err := archive.GetSessionFull(t.Context(), sessionID)
						require.NoError(t, err)
						assert.Equal(t, 5, after.MessageCount)
						assert.Equal(t, 3, after.UserMessageCount)
						assert.Equal(t, 380, after.TotalOutputTokens)
					})
				}
			}
		}
	})
}
