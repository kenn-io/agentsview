package sync_test

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
	syncengine "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
)

func seedOpenCodeLayoutSQLite(tb testing.TB, dbPath, layout string, count int, walMode bool) *sql.DB {
	tb.Helper()
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = conn.Close() })
	if walMode {
		_, err = conn.ExecContext(tb.Context(), "PRAGMA journal_mode=WAL")
		require.NoError(tb, err)
	}
	_, err = conn.ExecContext(tb.Context(), syncenv.OpenCodeLikeSchema)
	require.NoError(tb, err)
	tx, err := conn.BeginTx(tb.Context(), nil)
	require.NoError(tb, err)
	_, err = tx.ExecContext(tb.Context(), `INSERT INTO project (id, worktree) VALUES ('project-a', '/workspace/project-a')`)
	require.NoError(tb, err)
	for i := range count {
		sid := fmt.Sprintf("ses%05d", i)
		userID := sid + "-msg-user"
		asstID := sid + "-msg-assistant"
		_, err = tx.ExecContext(tb.Context(), `INSERT INTO session (id, project_id, title, time_created, time_updated) VALUES (?, 'project-a', '', 1779012000000, 1779012030000)`, sid)
		require.NoError(tb, err)
		_, err = tx.ExecContext(tb.Context(), `INSERT INTO message (id, session_id, data, time_created) VALUES (?, ?, '{"role":"user"}', 1779012000000), (?, ?, '{"role":"assistant"}', 1779012000001)`, userID, sid, asstID, sid)
		require.NoError(tb, err)
		_, err = tx.ExecContext(tb.Context(), `INSERT INTO part (id, session_id, message_id, data, time_created) VALUES (?, ?, ?, '{"type":"text","text":"prompt"}', 1779012000000), (?, ?, ?, '{"type":"text","text":"answer"}', 1779012000001)`, userID+"-part", sid, userID, asstID+"-part", sid, asstID)
		require.NoError(tb, err)
	}
	require.NoError(tb, tx.Commit())

	if layout != "v1" {
		// The current beta has session_v2 and no v1 child tables.
		metadataDDL := "DROP TABLE part; DROP TABLE message; ALTER TABLE session RENAME TO session_v2;"
		if layout == "mixed" {
			metadataDDL = `CREATE TABLE session_v2 AS SELECT * FROM session WHERE id != 'ses00001';
				CREATE UNIQUE INDEX session_v2_id_idx ON session_v2(id);`
		}
		_, err = conn.ExecContext(tb.Context(), metadataDDL+`CREATE TABLE session_message (
 id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session_v2(id) ON DELETE CASCADE,
 type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL,
 time_updated INTEGER NOT NULL, data TEXT NOT NULL);
 CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message(session_id, seq);
 CREATE INDEX session_message_session_type_seq_idx ON session_message(session_id, type, seq);
 CREATE INDEX session_message_session_time_created_id_idx ON session_message(session_id, time_created, id);
 CREATE INDEX session_message_time_created_idx ON session_message(time_created);
 INSERT INTO session_message SELECT id || '-msg-user', id, 'user', 1, time_created, time_updated,
 '{"text":"prompt"}' FROM session_v2;
 INSERT INTO session_message SELECT id || '-msg-assistant', id, 'assistant', 2, time_created, time_updated,
 '{"content":[{"type":"text","id":"text-a","text":"answer"}]}' FROM session_v2;`)
		require.NoError(tb, err)
	}
	return conn
}

func TestOpenCodeVirtualEventReconcilesRemovedMember(t *testing.T) {
	t.Parallel()
	const count = 4
	for _, layout := range []string{"v1", "v2", "mixed"} {
		t.Run(layout, func(t *testing.T) {
			t.Parallel()
			v2 := layout != "v1"
			dir := t.TempDir()
			ocPath := filepath.Join(dir, "opencode.db")
			ocDB := seedOpenCodeLayoutSQLite(t, ocPath, layout, count, false)
			database := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), database, syncengine.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			require.Equal(t, count, engine.SyncAll(t.Context(), nil).Synced)
			path := opencode.OpenCodeSQLiteVirtualPath(ocPath, "ses00000")
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
			assertMessageContent(t, database, "opencode:ses00000", "prompt", "answer")

			// A genuinely removed virtual member still needs source-missing
			// reconciliation, and the persistent archive must retain its content.
			table := "session"
			if v2 {
				table = "session_v2"
			}
			_, err := ocDB.ExecContext(t.Context(), "DELETE FROM "+table+" WHERE id = 'ses00000'")
			require.NoError(t, err)
			if layout == "mixed" {
				_, err = ocDB.ExecContext(t.Context(), "DELETE FROM session WHERE id = 'ses00000'")
				require.NoError(t, err)
			}
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
			stored, err := database.GetSessionFull(t.Context(), "opencode:ses00000")
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.NotNil(t, stored.SourceMissingAt)
			assertMessageContent(t, database, "opencode:ses00000", "prompt", "answer")
			other, err := database.GetSessionFull(t.Context(), "opencode:ses00001")
			require.NoError(t, err)
			require.NotNil(t, other)
			assert.Nil(t, other.SourceMissingAt)
		})
	}
}

func BenchmarkOpenCodeVirtualEventSyncPath(b *testing.B) {
	origOut := log.Writer()
	log.SetOutput(b.Output())
	b.Cleanup(func() { log.SetOutput(origOut) })

	for _, layout := range []string{"v1", "v2", "mixed"} {
		for _, count := range []int{8, 80} {
			b.Run(layout+"/"+strconv.Itoa(count), func(b *testing.B) {
				dir := b.TempDir()
				ocPath := filepath.Join(dir, "opencode.db")
				_ = seedOpenCodeLayoutSQLite(b, ocPath, layout, count, false)
				database := dbtest.OpenTestDB(b)
				engine := syncengine.NewEngine(b.Context(), database, syncengine.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
					Machine:   "local",
				})
				b.Cleanup(engine.Close)
				require.Equal(b, count, engine.SyncAll(b.Context(), nil).Synced)
				paths := []string{opencode.OpenCodeSQLiteVirtualPath(ocPath, "ses00000")}

				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					require.NoError(b, engine.SyncPathsContext(b.Context(), paths))
				}
			})
		}
	}
}

func TestOpenCodeMissingSidecarEventSucceeds(t *testing.T) {
	t.Parallel()
	const count = 4
	dir := t.TempDir()
	ocPath := filepath.Join(dir, "opencode.db")
	ocDB := seedOpenCodeLayoutSQLite(t, ocPath, "v1", count, true)
	database := dbtest.OpenTestDB(t)
	engine := syncengine.NewEngine(t.Context(), database, syncengine.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, count, engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, ocDB.Close())

	for _, suffix := range []string{"-wal", "-shm"} {
		writer, err := sql.Open("sqlite3", ocPath)
		require.NoError(t, err)
		_, err = writer.ExecContext(t.Context(), "PRAGMA wal_checkpoint(TRUNCATE)")
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		require.NoFileExists(t, ocPath+suffix)
		require.NoError(t, engine.SyncPathsContext(t.Context(), []string{ocPath + suffix}))
		stored, err := database.GetSessionFull(t.Context(), "opencode:ses00000")
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Nil(t, stored.SourceMissingAt)
		assertMessageContent(t, database, "opencode:ses00000", "prompt", "answer")
	}
}

func BenchmarkOpenCodeMissingSidecarSyncPath(b *testing.B) {
	origOut := log.Writer()
	log.SetOutput(b.Output())
	b.Cleanup(func() { log.SetOutput(origOut) })

	for _, count := range []int{8, 80} {
		for _, suffix := range []string{"-wal", "-shm"} {
			b.Run(strconv.Itoa(count)+"/"+suffix[1:], func(b *testing.B) {
				dir := b.TempDir()
				ocPath := filepath.Join(dir, "opencode.db")
				ocDB := seedOpenCodeLayoutSQLite(b, ocPath, "v1", count, true)
				database := dbtest.OpenTestDB(b)
				engine := syncengine.NewEngine(b.Context(), database, syncengine.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {dir}},
					Machine:   "local",
				})
				b.Cleanup(engine.Close)
				require.Equal(b, count, engine.SyncAll(b.Context(), nil).Synced)
				require.NoError(b, ocDB.Close())
				paths := []string{ocPath + suffix}

				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					b.StopTimer()
					writer, err := sql.Open("sqlite3", ocPath)
					require.NoError(b, err)
					_, err = writer.ExecContext(b.Context(), "PRAGMA wal_checkpoint(TRUNCATE)")
					require.NoError(b, err)
					require.NoError(b, writer.Close())
					require.NoFileExists(b, ocPath+suffix)
					b.StartTimer()
					require.NoError(b, engine.SyncPathsContext(b.Context(), paths))
				}
			})
		}
	}
}

func TestOpenCodeFamilySidecarDeletionReconciliation(t *testing.T) {
	t.Parallel()
	for _, provider := range []struct {
		agent    parser.AgentType
		filename string
	}{
		{parser.AgentOpenCode, "opencode.db"},
		{parser.AgentKilo, "kilo.db"},
		{parser.AgentMiMoCode, "mimocode.db"},
		{parser.AgentIcodemate, "icodemate.db"},
	} {
		t.Run(string(provider.agent), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			archive := dbtest.OpenTestDB(t)
			engine := syncengine.NewEngine(t.Context(), archive, syncengine.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{provider.agent: {root}}, Machine: "local",
			})
			t.Cleanup(engine.Close)
			oc := syncenv.CreateOpenCodeLikeDB(t, filepath.Join(root, provider.filename), string(provider.agent))
			_, err := oc.DB.ExecContext(t.Context(), "PRAGMA journal_mode=WAL")
			require.NoError(t, err)
			oc.AddProject(t, "project-a", "/workspace/project-a")
			for i := range 2 {
				seedOpenCodeSQLiteTextSession(t, oc, "project-a", fmt.Sprintf("ses%05d", i),
					1779012000000, 1779012030000, "prompt", "answer")
			}
			require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
			// Deleting a member then checkpointing the writer does not make the
			// surviving container disappear. The authoritative pass detects it.
			_, err = oc.DB.ExecContext(t.Context(), "DELETE FROM session WHERE id = 'ses00000'")
			require.NoError(t, err)
			require.NoError(t, oc.DB.Close())
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{oc.Path, oc.Path + "-wal", oc.Path + "-shm"}))
			id := string(provider.agent) + ":ses00000"
			stored, err := archive.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.Nil(t, stored.SourceMissingAt)
			_, _, err = engine.ReconcileWatchRootsWithStats(t.Context(), []string{root}, true, nil)
			require.NoError(t, err)
			stored, err = archive.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.NotNil(t, stored.SourceMissingAt)
			assertMessageContent(t, archive, id, "prompt", "answer")
			// Container removal still marks the surviving member missing, without
			// removing its archived messages.
			require.NoError(t, os.Rename(oc.Path, oc.Path+".removed"))
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{oc.Path, oc.Path + "-wal", oc.Path + "-shm"}))
			other := string(provider.agent) + ":ses00001"
			stored, err = archive.GetSessionFull(t.Context(), other)
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.NotNil(t, stored.SourceMissingAt)
			assertMessageContent(t, archive, other, "prompt", "answer")
		})
	}
}
