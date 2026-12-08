package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestSyncAntigravityCLIImplicitEmptyPlaceholderSkippedAndRecovered(t *testing.T) {
	t.Parallel()
	const id = "aaaa1111-bbbb-2222-cccc-333344445555"
	root := t.TempDir()
	implPath := filepath.Join(root, "implicit", id+".pb")
	require.NoError(t, os.MkdirAll(filepath.Dir(implPath), 0o755))
	require.NoError(t, os.WriteFile(implPath, []byte("opaque-encrypted-pb"), 0o600))

	database, err := db.OpenIsolated(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, database.Close()) })

	cfg := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
		Machine:   "local",
	}
	engine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Synced)

	sessionID := "antigravity-cli:implicit-" + id
	sess, err := database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	assert.Nil(t, sess, "empty implicit placeholder must not be stored")

	skips, err := database.LoadSkippedFiles(t.Context())
	require.NoError(t, err)
	assert.NotEmpty(t, skips, "empty implicit placeholder should be cached in skipped_files")

	// When history.jsonl later records a prompt for this implicit UUID, the
	// composite fingerprint changes and the next sync imports the session.
	historyLine := `{"conversationId":"` + id + `","workspace":"/tmp/demo-project","display":"follow up","timestamp":1785232800000}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, "history.jsonl"), []byte(historyLine), 0o600))

	recovered := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, recovered.Synced)

	sess, err = database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, 1, sess.MessageCount)
	assert.Equal(t, "demo_project", sess.Project)
}

func TestAntigravityCLIImplicitPlaceholderUpgradeDeletesEmptyRowsInPlace(t *testing.T) {
	t.Parallel()
	require.ElementsMatch(t, []parser.AgentType{parser.AgentAntigravityCLI},
		db.ScopedDataVersionProviders(211, 212))

	const (
		emptyID = "1111aaaa-2222-3333-4444-555566667777"
		realID  = "2222bbbb-3333-4444-5555-666677778888"
		convID  = "3333cccc-4444-5555-6666-777788889999"
	)
	root := t.TempDir()
	emptyPath := filepath.Join(root, "implicit", emptyID+".pb")
	realPath := filepath.Join(root, "implicit", realID+".pb")
	convPath := filepath.Join(root, "conversations", convID+".pb")
	require.NoError(t, os.MkdirAll(filepath.Dir(emptyPath), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(convPath), 0o755))
	require.NoError(t, os.WriteFile(emptyPath, []byte("opaque-encrypted-pb"), 0o600))
	require.NoError(t, os.WriteFile(realPath, []byte("opaque-encrypted-pb"), 0o600))
	require.NoError(t, os.WriteFile(convPath, []byte("opaque-encrypted-pb"), 0o600))
	history := `{"conversationId":"` + realID + `","workspace":"/tmp/proj-a","display":"real implicit","timestamp":1785232800000}` + "\n" +
		`{"conversationId":"` + convID + `","workspace":"/tmp/proj-b","display":"real conv","timestamp":1785233100000}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, "history.jsonl"), []byte(history), 0o600))

	archivePath := filepath.Join(t.TempDir(), "archive.db")
	database, err := db.OpenIsolated(t.Context(), archivePath)
	require.NoError(t, err)
	cfg := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
		Machine:   "local",
	}
	engine := sync.NewEngine(t.Context(), database, cfg)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()
	require.NoError(t, database.Close())

	emptySessionID := "antigravity-cli:implicit-" + emptyID
	realSessionID := "antigravity-cli:implicit-" + realID
	convSessionID := "antigravity-cli:" + convID

	// Reproduce a v211 archive holding a 0-message empty-project implicit
	// placeholder row alongside real Antigravity CLI and Codex rows.
	archive, err := sql.Open("sqlite3", archivePath)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(), `
		INSERT INTO sessions(id, project, machine, agent, message_count, started_at, ended_at, file_path, data_version)
		VALUES
			(?, '', 'local', 'antigravity-cli', 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, 211),
			('codex:unrelated', 'proj-c', 'local', 'codex', 1, '2026-07-28T09:00:00Z', '2026-07-28T09:01:00Z', NULL, 211)`,
		emptySessionID, emptyPath)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(), `UPDATE sessions SET data_version = 211`)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(), `DELETE FROM skipped_files`)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(), `PRAGMA user_version = 211`)
	require.NoError(t, err)
	require.NoError(t, archive.Close())

	_, fullRebuild, _, err := db.ArchiveResyncState(t.Context(), archivePath)
	require.NoError(t, err)
	assert.False(t, fullRebuild, "version 212 must clean empty implicit rows in place")

	reopened, err := db.OpenIsolated(t.Context(), archivePath)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reopened.Close()) })

	// Scoped session condition leaves only the 0-message implicit placeholder
	// stale at version 211; non-empty implicit, conversations, and codex rows
	// advance immediately.
	assert.Equal(t, 211, reopened.GetSessionDataVersion(t.Context(), emptySessionID))
	assert.Equal(t, db.CurrentDataVersion(), reopened.GetSessionDataVersion(t.Context(), realSessionID))
	assert.Equal(t, db.CurrentDataVersion(), reopened.GetSessionDataVersion(t.Context(), convSessionID))
	assert.Equal(t, db.CurrentDataVersion(), reopened.GetSessionDataVersion(t.Context(), "codex:unrelated"))

	upgraded := sync.NewEngine(t.Context(), reopened, cfg)
	t.Cleanup(upgraded.Close)
	upgraded.SyncAll(t.Context(), nil)

	gone, err := reopened.GetSession(t.Context(), emptySessionID)
	require.NoError(t, err)
	assert.Nil(t, gone, "empty implicit placeholder row should be deleted on upgrade sync")

	assert.False(t, reopened.IsSessionExcluded(t.Context(), emptySessionID),
		"parser cleanup must not permanently exclude the session ID")

	for _, keptID := range []string{realSessionID, convSessionID, "codex:unrelated"} {
		kept, getErr := reopened.GetSession(t.Context(), keptID)
		require.NoError(t, getErr)
		assert.NotNil(t, kept, "non-placeholder session %s must remain", keptID)
	}
}
