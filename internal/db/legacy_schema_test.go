package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const legacyMessagesAndToolCallsSchema = `
CREATE TABLE messages (
    id             INTEGER PRIMARY KEY,
    session_id     TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    ordinal        INTEGER NOT NULL,
    role           TEXT NOT NULL,
    content        TEXT NOT NULL,
    timestamp      TEXT,
    has_thinking   INTEGER NOT NULL DEFAULT 0,
    has_tool_use   INTEGER NOT NULL DEFAULT 0,
    content_length INTEGER NOT NULL DEFAULT 0,
    UNIQUE(session_id, ordinal)
);
CREATE TABLE tool_calls (
    id         INTEGER PRIMARY KEY,
    message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    tool_name  TEXT NOT NULL,
    category   TEXT NOT NULL
);`

const preParentLegacySchema = `
CREATE TABLE sessions (
    id          TEXT PRIMARY KEY,
    project     TEXT NOT NULL,
    machine     TEXT NOT NULL DEFAULT 'local',
    agent       TEXT NOT NULL DEFAULT 'claude',
    first_message TEXT,
    started_at  TEXT,
    ended_at    TEXT,
    message_count INTEGER NOT NULL DEFAULT 0,
    file_path   TEXT,
    file_size   INTEGER,
    file_mtime  INTEGER,
    file_hash   TEXT,
    created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);` + legacyMessagesAndToolCallsSchema

const v06LegacySchema = `
CREATE TABLE sessions (
    id          TEXT PRIMARY KEY,
    project     TEXT NOT NULL,
    machine     TEXT NOT NULL DEFAULT 'local',
    agent       TEXT NOT NULL DEFAULT 'claude',
    first_message TEXT,
    started_at  TEXT,
    ended_at    TEXT,
    message_count INTEGER NOT NULL DEFAULT 0,
    user_message_count INTEGER NOT NULL DEFAULT 0,
    file_path   TEXT,
    file_size   INTEGER,
    file_mtime  INTEGER,
    file_hash   TEXT,
    parent_session_id TEXT,
    created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE TABLE messages (
    id             INTEGER PRIMARY KEY,
    session_id     TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    ordinal        INTEGER NOT NULL,
    role           TEXT NOT NULL,
    content        TEXT NOT NULL,
    timestamp      TEXT,
    has_thinking   INTEGER NOT NULL DEFAULT 0,
    has_tool_use   INTEGER NOT NULL DEFAULT 0,
    content_length INTEGER NOT NULL DEFAULT 0,
    UNIQUE(session_id, ordinal)
);
CREATE TABLE tool_calls (
    id         INTEGER PRIMARY KEY,
    message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    tool_name  TEXT NOT NULL,
    category   TEXT NOT NULL,
    tool_use_id TEXT,
    input_json TEXT,
    skill_name TEXT,
    result_content_length INTEGER
);
CREATE TABLE insights (
    id          INTEGER PRIMARY KEY,
    type        TEXT NOT NULL,
    date_from   TEXT NOT NULL,
    date_to     TEXT NOT NULL,
    project     TEXT,
    agent       TEXT NOT NULL,
    model       TEXT,
    prompt      TEXT,
    content     TEXT NOT NULL,
    created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE INDEX idx_insights_lookup
    ON insights(type, date_from, project);`

const legacyArchiveRows = `
INSERT INTO sessions (
    id, project, machine, agent, first_message, message_count,
    file_path, file_size, file_mtime, file_hash
) VALUES (
    'legacy-session', 'project-a', 'local', 'claude',
    'archived prompt', 1, '/archive/session.jsonl', 128, 42, 'legacy-hash'
);
INSERT INTO messages (
    id, session_id, ordinal, role, content, has_tool_use, content_length
) VALUES (
    1, 'legacy-session', 0, 'assistant', 'archived answer', 1, 15
);
INSERT INTO tool_calls (
    id, message_id, session_id, tool_name, category
) VALUES (
    1, 1, 'legacy-session', 'Read', 'Read'
);`

func TestOpenLegacySchemasPreservesArchiveAndRequestsResync(t *testing.T) {
	tests := []struct {
		name            string
		schema          string
		wantInsightDate string
		userVersion     int
		wantVersion     int
	}{
		{
			name:        "pre-parent-link archive",
			schema:      preParentLegacySchema,
			userVersion: archiveOnlyVersionBase + 125,
			wantVersion: 125,
		},
		{
			name:            "v0.6 archive with range insight",
			schema:          v06LegacySchema,
			wantInsightDate: "2026-02-23",
			userVersion:     dataVersion,
			wantVersion:     fullRebuildDataVersion() - 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "legacy.db")
			conn, err := sql.Open("sqlite3", makeDSN(path, false))
			require.NoError(t, err)
			conn.SetMaxOpenConns(1)

			_, err = conn.ExecContext(t.Context(), tc.schema)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), legacyArchiveRows)
			require.NoError(t, err)
			if tc.wantInsightDate != "" {
				_, err = conn.ExecContext(t.Context(), `
					INSERT INTO insights (
						id, type, date_from, date_to, project,
						agent, model, prompt, content
					) VALUES (
						1, 'daily', '2026-02-23', '2026-02-23',
						'project-a', 'claude', 'model-a',
						'summarize', 'archived insight'
					)`)
				require.NoError(t, err)
			}
			_, err = conn.ExecContext(t.Context(), fmt.Sprintf(
				"PRAGMA user_version = %d", tc.userVersion,
			))
			require.NoError(t, err)
			if tc.userVersion >= archiveOnlyVersionBase {
				_, err = conn.ExecContext(t.Context(), `CREATE TABLE archive_metadata (key TEXT PRIMARY KEY, value TEXT NOT NULL, created_at TEXT, updated_at TEXT); INSERT INTO archive_metadata(key,value) VALUES ('archive_only','1')`)
				require.NoError(t, err)
			}
			require.NoError(t, conn.Close())

			d, err := Open(t.Context(), path)
			require.NoError(t, err)
			var freshnessIndex int
			require.NoError(t, d.getReader().QueryRow(t.Context(), "SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_sessions_source_freshness'").Scan(&freshnessIndex))
			assert.Equal(t, 1, freshnessIndex)
			assert.True(t, d.NeedsResync())
			version, only, err := readUserVersion(t.Context(), d.getReader())
			require.NoError(t, err)
			_, archiveOnly := DecodeUserVersion(tc.userVersion)
			assert.Equal(t, tc.wantVersion, version, "repair preserves source-version provenance")
			assert.Equal(t, archiveOnly, only)

			session := requireSessionExists(t, d, "legacy-session")
			assert.Equal(t, "project-a", session.Project)
			require.NotNil(t, session.FirstMessage)
			assert.Equal(t, "archived prompt", *session.FirstMessage)

			messages, err := d.GetMessages(
				t.Context(), "legacy-session", 0, 10, true,
			)
			require.NoError(t, err)
			require.Len(t, messages, 1)
			require.Len(t, messages[0].ToolCalls, 1)
			assert.Equal(t, "Read", messages[0].ToolCalls[0].ToolName)

			if tc.wantInsightDate != "" {
				var dateFrom, dateTo string
				err = d.getReader().QueryRow(t.Context(), `
					SELECT date_from, date_to FROM insights WHERE id = 1
				`).Scan(&dateFrom, &dateTo)
				require.NoError(t, err)
				assert.Equal(t, tc.wantInsightDate, dateFrom)
				assert.Equal(t, tc.wantInsightDate, dateTo)

				id, err := d.InsertInsight(t.Context(), Insight{
					Type:     "daily",
					DateFrom: "2026-07-14",
					DateTo:   "2026-07-14",
					Agent:    "claude",
					Content:  "new insight",
				})
				require.NoError(t, err)
				inserted, err := d.GetInsight(t.Context(), id)
				require.NoError(t, err)
				require.NotNil(t, inserted)
				assert.Equal(t, "2026-07-14", inserted.DateFrom)
				assert.Equal(t, "2026-07-14", inserted.DateTo)
				assert.Equal(t, "new insight", inserted.Content)

				requireIndexColumns(t, d, "idx_insights_lookup", []string{
					"type", "date_from", "date_to", "project",
				})
			}

			requireLegacyRepairIndexes(t, d)
			require.NoError(t, d.Close())

			reopened, err := Open(t.Context(), path)
			require.NoError(t, err)
			defer reopened.Close()
			require.True(t, reopened.NeedsResync())
		})
	}
	for _, tc := range []struct {
		version     int
		archiveOnly bool
	}{
		{usageCounterFillVersionBase + dataVersion, false},
		{usageCounterFillVersionBase + archiveOnlyVersionBase + dataVersion, true},
	} {
		decoded, archiveOnly := DecodeUserVersion(tc.version)
		assert.Equal(t, dataVersion, decoded)
		assert.Equal(t, tc.archiveOnly, archiveOnly)
	}
	d := testDB(t)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if err := setUsageCounterFillVersion(t.Context(), tx, true); err != nil {
			return err
		}
		return writeUserVersion(t.Context(), tx, 168)
	}))
	var version int
	require.NoError(t, d.Reader().QueryRow(t.Context(), `PRAGMA user_version`).Scan(&version))
	assert.Equal(t, usageCounterFillVersionBase+168, version)
}

func TestParserParentSessionIDMigrationBackfillsCurrentParent(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "legacy.db")
	conn, err := sql.Open("sqlite3", makeDSN(path, false))
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)

	_, err = conn.ExecContext(t.Context(), v06LegacySchema)
	require.NoError(t, err, "create legacy schema")
	_, err = conn.ExecContext(t.Context(), `
		INSERT INTO sessions (
			id, project, machine, agent, parent_session_id
		) VALUES (
			'kid', 'project-a', 'local', 'claude', 'parsed-parent'
		)`)
	require.NoError(t, err, "insert legacy child")
	_, err = conn.ExecContext(t.Context(), fmt.Sprintf(
		"PRAGMA user_version = %d", dataVersion,
	))
	require.NoError(t, err, "set current data version")
	require.NoError(t, conn.Close(), "close legacy database")

	d, err := Open(t.Context(), path)
	require.NoError(t, err, "open migrated database")
	defer d.Close()

	var got sql.NullString
	err = d.getReader().QueryRow(t.Context(), `
		SELECT parser_parent_session_id FROM sessions WHERE id = 'kid'
	`).Scan(&got)
	require.NoError(t, err, "query migrated parser parent")
	require.True(t, got.Valid, "migrated parser parent must be set")
	assert.Equal(t, "parsed-parent", got.String, "migrated parser parent")
}

func TestParserParentSessionIDMigrationRollsBackWhenBackfillFails(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "legacy.db")
	conn, err := sql.Open("sqlite3", makeDSN(path, false))
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)

	_, err = conn.ExecContext(t.Context(), v06LegacySchema)
	require.NoError(t, err, "create legacy schema")
	_, err = conn.ExecContext(t.Context(), `
		INSERT INTO sessions (
			id, project, machine, agent, parent_session_id
		) VALUES (
			'kid', 'project-a', 'local', 'claude', 'parsed-parent'
		);
		CREATE TRIGGER fail_parser_parent_backfill
		BEFORE UPDATE OF parser_parent_session_id ON sessions BEGIN
			SELECT RAISE(ABORT, 'injected parser parent backfill failure');
		END;`)
	require.NoError(t, err, "prepare failing legacy migration")
	_, err = conn.ExecContext(t.Context(), fmt.Sprintf(
		"PRAGMA user_version = %d", dataVersion,
	))
	require.NoError(t, err, "set current data version")
	require.NoError(t, conn.Close(), "close legacy database")

	d, err := Open(t.Context(), path)
	require.ErrorContains(t, err, "injected parser parent backfill failure")
	require.Nil(t, d)

	conn, err = sql.Open("sqlite3", makeDSN(path, false))
	require.NoError(t, err, "reopen failed migration")
	conn.SetMaxOpenConns(1)
	var columnCount int
	err = conn.QueryRowContext(t.Context(), `
		SELECT count(*) FROM pragma_table_info('sessions')
		WHERE name = 'parser_parent_session_id'
	`).Scan(&columnCount)
	require.NoError(t, err, "inspect schema after failed migration")
	assert.Zero(t, columnCount, "failed migration must roll back added column")
	_, err = conn.ExecContext(t.Context(), `DROP TRIGGER fail_parser_parent_backfill`)
	require.NoError(t, err, "remove injected migration failure")
	require.NoError(t, conn.Close(), "close failed migration database")

	d, err = Open(t.Context(), path)
	require.NoError(t, err, "retry migration")
	defer d.Close()

	var got sql.NullString
	err = d.getReader().QueryRow(t.Context(), `
		SELECT parser_parent_session_id FROM sessions WHERE id = 'kid'
	`).Scan(&got)
	require.NoError(t, err, "query retried parser parent")
	require.True(t, got.Valid, "retried parser parent must be set")
	assert.Equal(t, "parsed-parent", got.String, "retried parser parent")
}

func TestLegacySchemaAddsArtifactImportAuthorityNonDestructively(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "legacy.db")
	conn, err := sql.Open("sqlite3", makeDSN(path, false))
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	_, err = conn.ExecContext(t.Context(), preParentLegacySchema)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), legacyArchiveRows)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", dataVersion))
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	database, err := Open(t.Context(), path)
	require.NoError(t, err)
	defer database.Close()
	requireSessionExists(t, database, "legacy-session")

	for _, table := range []string{
		"artifact_import_queue",
		"artifact_import_attempt_generations",
		"artifact_peer_checkpoint_heads",
	} {
		var count int
		err := database.getReader().QueryRow(t.Context(), `
			SELECT count(*) FROM sqlite_master
			WHERE type = 'table' AND name = ?
		`, table).Scan(&count)
		require.NoError(t, err)
		assert.Equal(t, 1, count, "table %s", table)
	}
}

func requireIndexColumns(
	t *testing.T, d *DB, index string, want []string,
) {
	t.Helper()

	rows, err := d.getReader().Query(t.Context(), `
		SELECT name FROM pragma_index_info(?) WHERE name IS NOT NULL ORDER BY seqno
	`, index)
	require.NoError(t, err)
	defer rows.Close()

	var got []string
	for rows.Next() {
		var column string
		require.NoError(t, rows.Scan(&column))
		got = append(got, column)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, want, got)
}

func requireLegacyRepairIndexes(t *testing.T, d *DB) {
	t.Helper()
	for _, name := range []string{
		"idx_sessions_parent",
		"idx_sessions_user_message_count",
		"idx_tool_calls_skill",
		"idx_tool_calls_subagent",
		"idx_insights_lookup",
	} {
		var count int
		err := d.getReader().QueryRow(t.Context(), `
			SELECT count(*) FROM sqlite_master
			WHERE type = 'index' AND name = ?
		`, name).Scan(&count)
		require.NoError(t, err)
		assert.Equal(t, 1, count, "index %s", name)
	}
}

func TestToolResultMetadataMigrationPreservesArchivedEvents(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "legacy.db")
	conn, err := sql.Open("sqlite3", makeDSN(path, false))
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), preParentLegacySchema+`
 CREATE TABLE tool_result_events (
 id INTEGER PRIMARY KEY, session_id TEXT NOT NULL,
 tool_call_message_ordinal INTEGER NOT NULL, call_index INTEGER NOT NULL DEFAULT 0,
 tool_use_id TEXT, agent_id TEXT, subagent_session_id TEXT, source TEXT NOT NULL,
 status TEXT NOT NULL, content TEXT NOT NULL, content_length INTEGER NOT NULL DEFAULT 0,
 timestamp TEXT, event_index INTEGER NOT NULL DEFAULT 0);
 INSERT INTO sessions(id,project) VALUES ('s1','project-a');
 INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,source,status,content,content_length)
 VALUES ('s1',0,'function_call_output','','archived',8);`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	for range 2 {
		d, err := Open(t.Context(), path)
		require.NoError(t, err)
		var content string
		var digest []byte
		var participates *bool
		require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT content, raw_content_digest, summary_participates FROM tool_result_events WHERE session_id='s1'`).Scan(&content, &digest, &participates))
		assert.Equal(t, "archived", content)
		assert.Nil(t, digest, "migration cannot recover the original bytes")
		assert.Nil(t, participates, "missing raw metadata remains explicit")
		require.NoError(t, d.Close())
	}
}
