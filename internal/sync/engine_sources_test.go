package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	sessionsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func writeGeminiSession(t *testing.T, root, id string) {
	t.Helper()
	path := filepath.Join(root, "tmp", "project", "chats", "session-"+id+".json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.GeminiSessionJSON(
		id, "project", "2026-08-09T10:00:00Z", "2026-08-09T10:01:00Z",
		[]map[string]any{testjsonl.GeminiUserMsg(
			"user", "2026-08-09T10:00:00Z", "hello from "+id,
		)},
	)), 0o644))
}

func requireSessionState(
	t *testing.T, database *archivedb.DB, id string, wantLive bool,
) {
	t.Helper()
	stored, err := database.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	if !wantLive {
		assert.Nil(t, stored, "session %s should not be imported", id)
		return
	}
	require.NotNil(t, stored, "session %s should be imported", id)
	assert.Nil(t, stored.DeletedAt, "session %s should stay live", id)
}

func TestReconfigureSourcesAppliesWithoutNewEngine(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	base := t.TempDir()
	primary := filepath.Join(base, "gemini")
	alternate := filepath.Join(base, "gemini-work")
	writeGeminiSession(t, primary, "primary")
	writeGeminiSession(t, alternate, "alternate")

	engine := sessionsync.NewEngine(t.Context(), database, sessionsync.EngineConfig{
		AgentDirs:      map[parser.AgentType][]string{parser.AgentGemini: {primary}},
		DisabledAgents: []parser.AgentType{parser.AgentGemini},
		Machine:        "test-machine",
	})
	t.Cleanup(engine.Close)

	engine.SyncAll(t.Context(), nil)
	requireSessionState(t, database, "gemini:primary", false)

	// Enabling the provider takes effect on the same engine.
	engine.ReconfigureSources(sessionwrite.SourceConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {primary}},
	})
	engine.SyncAll(t.Context(), nil)
	requireSessionState(t, database, "gemini:primary", true)
	requireSessionState(t, database, "gemini:alternate", false)

	// Adding a root makes its sessions discoverable.
	engine.ReconfigureSources(sessionwrite.SourceConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentGemini: {primary, alternate},
		},
	})
	require.NoError(t, engine.ReconcileProviderRootsGrouped(
		t.Context(), []sessionsync.ProviderRootsGroup{{
			Agent: parser.AgentGemini, Roots: []string{alternate},
		}},
	))
	requireSessionState(t, database, "gemini:alternate", true)
	assert.Equal(t, []string{primary, alternate},
		engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))

	// Disabling it again stops imports but keeps archived sessions.
	engine.ReconfigureSources(sessionwrite.SourceConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentGemini: {primary, alternate},
		},
		DisabledAgents: []parser.AgentType{parser.AgentGemini},
	})
	writeGeminiSession(t, primary, "after-disable")
	engine.SyncAll(t.Context(), nil)
	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), nil, true))
	requireSessionState(t, database, "gemini:after-disable", false)
	requireSessionState(t, database, "gemini:primary", true)
	requireSessionState(t, database, "gemini:alternate", true)
}

func TestStartupSessionRefreshPreservesArchiveAndFreshness(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentCursorIDE, parser.AgentGemini} {
		t.Run(string(agent), func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "source")
			cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db"), AgentDirs: map[parser.AgentType][]string{agent: {root}}}
			var sessionID string
			var cursorDB *sql.DB
			if agent == parser.AgentCursorIDE {
				require.NoError(t, os.MkdirAll(root, 0o755))
				var err error
				cursorDB, err = sql.Open("sqlite3", filepath.Join(root, "state.vscdb"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, cursorDB.Close()) })
				_, err = cursorDB.ExecContext(t.Context(), `CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value BLOB)`)
				require.NoError(t, err)
				_, err = cursorDB.ExecContext(t.Context(), `INSERT INTO cursorDiskKV VALUES (?, ?), (?, ?), (?, ?)`,
					"composerData:chat", `{"name":"chat","createdAt":1782026756842,"lastUpdatedAt":1782026791522,"fullConversationHeadersOnly":[{"bubbleId":"b1","type":1},{"bubbleId":"b2","type":2}]}`,
					"bubbleId:chat:b1", `{"type":1,"text":"question","createdAt":"2026-06-21T07:27:29.606Z"}`,
					"bubbleId:chat:b2", `{"type":2,"text":"answer","createdAt":"2026-06-21T07:27:31.522Z"}`)
				require.NoError(t, err)
				sessionID = "cursor-ide:chat"
			} else {
				writeGeminiSession(t, root, "aaa")
				sessionID = "gemini:aaa"
			}
			database := dbtest.OpenTestDBAt(t, cfg.DBPath)
			emitter := &syncfixture.Emitter{}
			engine := sessionsync.NewEngine(t.Context(), database, sessionsync.EngineConfig{AgentDirs: cfg.AgentDirs, Emitter: emitter})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			before, err := database.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			require.NotNil(t, before)
			if cursorDB != nil {
				_, err = cursorDB.ExecContext(t.Context(), `DELETE FROM cursorDiskKV WHERE key = ?`, "bubbleId:chat:b2")
				require.NoError(t, err)
			}
			conn, err := sql.Open("sqlite3", cfg.DBPath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			const markerBefore = "2000-01-01T00:00:00.000Z"
			_, err = conn.ExecContext(t.Context(), `UPDATE sessions SET sync_marker = ? WHERE id = ?`, markerBefore, sessionID)
			require.NoError(t, err)
			eventsBefore := len(emitter.Scopes())
			require.NoError(t, engine.RefreshSessionWithSubagentsContext(t.Context(), sessionID))
			after, err := database.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			require.NotNil(t, after)
			if cursorDB != nil {
				messages, err := database.GetMessages(t.Context(), sessionID, 0, 10, true)
				require.NoError(t, err)
				require.Len(t, messages, 2)
				assert.Equal(t, "answer", messages[1].Content)
			} else {
				var markerAfter string
				require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT sync_marker FROM sessions WHERE id = ?`, sessionID).Scan(&markerAfter))
				assert.Equal(t, markerBefore, markerAfter, "unchanged reads must not rewrite the session")
				assert.Len(t, emitter.Scopes(), eventsBefore, "unchanged reads must not notify clients")
				require.NoError(t, engine.SyncSessionWithSubagentsContext(t.Context(), sessionID))
				require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT sync_marker FROM sessions WHERE id = ?`, sessionID).Scan(&markerAfter))
				assert.NotEqual(t, markerBefore, markerAfter, "explicit refresh must still reparse the session")
				assert.Equal(t, before.MessageCount, after.MessageCount)
			}
		})
	}
}
