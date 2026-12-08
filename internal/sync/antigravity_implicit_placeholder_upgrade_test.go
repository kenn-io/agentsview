package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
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

func TestSyncAntigravityCLIImplicitPreservesPopulatedAndCuratedSessionsWhenCompanionsDisappear(t *testing.T) {
	t.Parallel()
	const (
		populatedID    = "4444aaaa-1111-2222-3333-555566667777"
		usageID        = "5555bbbb-1111-2222-3333-666677778888"
		curatedEmptyID = "6666cccc-1111-2222-3333-777788889999"
		emptyID        = "7777dddd-1111-2222-3333-888899990000"
	)
	root := t.TempDir()
	implDir := filepath.Join(root, "implicit")
	require.NoError(t, os.MkdirAll(implDir, 0o755))

	populatedPath := filepath.Join(implDir, populatedID+".pb")
	usagePath := filepath.Join(implDir, usageID+".pb")
	curatedEmptyPath := filepath.Join(implDir, curatedEmptyID+".pb")
	emptyPath := filepath.Join(implDir, emptyID+".pb")
	for _, p := range []string{populatedPath, usagePath, curatedEmptyPath, emptyPath} {
		require.NoError(t, os.WriteFile(p, []byte("opaque-encrypted-pb"), 0o600))
	}

	historyPath := filepath.Join(root, "history.jsonl")
	historyLine := `{"conversationId":"` + populatedID + `","workspace":"/tmp/proj-keep","display":"keep my work","timestamp":1785232800000}` + "\n"
	require.NoError(t, os.WriteFile(historyPath, []byte(historyLine), 0o600))

	sidecarPath := filepath.Join(implDir, usageID+".trajectory.json")
	require.NoError(t, os.WriteFile(sidecarPath, []byte(`{
		"trajectoryId": "traj",
		"cascadeId": "`+usageID+`",
		"steps": [],
		"generatorMetadata": [{
			"stepIndices": [0],
			"chatModel": {
				"model": "MODEL_PLACEHOLDER_M20",
				"usage": {"inputTokens": "500", "outputTokens": "40"}
			}
		}]
	}`), 0o600))

	archivePath := filepath.Join(t.TempDir(), "archive.db")
	database, err := db.OpenIsolated(t.Context(), archivePath)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, database.Close()) })

	cfg := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
		Machine:   "local",
	}
	engine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)

	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)

	populatedSessionID := "antigravity-cli:implicit-" + populatedID
	usageSessionID := "antigravity-cli:implicit-" + usageID
	curatedEmptySessionID := "antigravity-cli:implicit-" + curatedEmptyID
	emptySessionID := "antigravity-cli:implicit-" + emptyID

	keepName := "Keep this work"
	require.NoError(t, database.RenameSession(t.Context(), populatedSessionID, &keepName))
	_, err = database.StarSession(t.Context(), populatedSessionID)
	require.NoError(t, err)

	// Seed two legacy empty implicit rows: one curated (renamed + starred) and
	// one uncurated placeholder.
	raw, err := sql.Open("sqlite3", archivePath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
		INSERT INTO sessions(id, project, machine, agent, display_name, message_count, started_at, ended_at, file_path, data_version)
		VALUES
			(?, '', 'local', 'antigravity-cli', 'Curated empty', 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, ?),
			(?, '', 'local', 'antigravity-cli', NULL, 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, ?)`,
		curatedEmptySessionID, curatedEmptyPath, db.CurrentDataVersion()-1,
		emptySessionID, emptyPath, db.CurrentDataVersion()-1)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	_, err = database.StarSession(t.Context(), curatedEmptySessionID)
	require.NoError(t, err)

	// Companions disappear while the encrypted .pb files stay on disk.
	require.NoError(t, os.Remove(historyPath))
	require.NoError(t, os.Remove(sidecarPath))

	engine.SyncAll(t.Context(), nil)

	// Populated session keeps its messages, display_name, and star.
	pop, err := database.GetSession(t.Context(), populatedSessionID)
	require.NoError(t, err)
	require.NotNil(t, pop, "previously populated implicit session must survive companion loss")
	assert.Equal(t, 1, pop.MessageCount)
	require.NotNil(t, pop.DisplayName)
	assert.Equal(t, keepName, *pop.DisplayName)
	msgs := fetchMessages(t, database, populatedSessionID)
	require.Len(t, msgs, 1)
	assert.Equal(t, "keep my work", msgs[0].Content)

	var popStarred int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT COUNT(*) FROM starred_sessions WHERE session_id = ?`, populatedSessionID,
	).Scan(&popStarred))
	assert.Equal(t, 1, popStarred, "star on populated session must survive companion loss")

	// Metadata-only usage session keeps its saved usage events.
	usageSess, err := database.GetSession(t.Context(), usageSessionID)
	require.NoError(t, err)
	require.NotNil(t, usageSess, "implicit session with saved usage must survive sidecar loss")
	var usageRows int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT COUNT(*) FROM usage_events WHERE session_id = ?`, usageSessionID,
	).Scan(&usageRows))
	assert.Equal(t, 1, usageRows)

	// Curated empty row stays intact with its display_name and star.
	curated, err := database.GetSession(t.Context(), curatedEmptySessionID)
	require.NoError(t, err)
	require.NotNil(t, curated, "curated empty implicit session must survive")
	require.NotNil(t, curated.DisplayName)
	assert.Equal(t, "Curated empty", *curated.DisplayName)
	var curatedStarred int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT COUNT(*) FROM starred_sessions WHERE session_id = ?`, curatedEmptySessionID,
	).Scan(&curatedStarred))
	assert.Equal(t, 1, curatedStarred)

	// Uncurated empty placeholder is deleted without recording a permanent exclusion.
	gone, err := database.GetSession(t.Context(), emptySessionID)
	require.NoError(t, err)
	assert.Nil(t, gone, "uncurated empty placeholder should be deleted")
	assert.False(t, database.IsSessionExcluded(t.Context(), emptySessionID))
}

func TestAntigravityCLIImplicitPlaceholderRemoteUpgradeDeletesEmptyRowsInPlace(t *testing.T) {
	t.Parallel()
	const (
		emptyID   = "8888aaaa-1111-2222-3333-444455556666"
		curatedID = "9999bbbb-1111-2222-3333-555566667777"
		realID    = "0000cccc-1111-2222-3333-666677778888"
		prefix    = "remote-a~"
	)
	root := t.TempDir()
	implDir := filepath.Join(root, "implicit")
	require.NoError(t, os.MkdirAll(implDir, 0o755))

	emptyPath := filepath.Join(implDir, emptyID+".pb")
	curatedPath := filepath.Join(implDir, curatedID+".pb")
	realPath := filepath.Join(implDir, realID+".pb")
	for _, p := range []string{emptyPath, curatedPath, realPath} {
		require.NoError(t, os.WriteFile(p, []byte("opaque-encrypted-pb"), 0o600))
	}
	history := `{"conversationId":"` + realID + `","workspace":"/remote/proj-r","display":"remote prompt","timestamp":1785232800000}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, "history.jsonl"), []byte(history), 0o600))

	rewriter := func(p string) string {
		if after, ok := strings.CutPrefix(p, root); ok {
			return "/remote/antigravity" + filepath.ToSlash(after)
		}
		return p
	}

	archivePath := filepath.Join(t.TempDir(), "archive.db")
	database, err := db.OpenIsolated(t.Context(), archivePath)
	require.NoError(t, err)
	cfg := sync.EngineConfig{
		AgentDirs:    map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
		Machine:      "remote-a",
		IDPrefix:     prefix,
		PathRewriter: rewriter,
	}
	engine := sync.NewEngine(t.Context(), database, cfg)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()
	require.NoError(t, database.Close())

	emptySessionID := prefix + "antigravity-cli:implicit-" + emptyID
	curatedSessionID := prefix + "antigravity-cli:implicit-" + curatedID
	realSessionID := prefix + "antigravity-cli:implicit-" + realID

	// Reproduce a v211 archive holding remotely imported empty implicit rows
	// alongside a real remote implicit session.
	archive, err := sql.Open("sqlite3", archivePath)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(), `
		INSERT INTO sessions(id, project, machine, agent, display_name, message_count, started_at, ended_at, file_path, data_version)
		VALUES
			(?, '', 'remote-a', 'antigravity-cli', NULL, 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, 211),
			(?, '', 'remote-a', 'antigravity-cli', 'Keep remote', 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, 211)`,
		emptySessionID, rewriter(emptyPath),
		curatedSessionID, rewriter(curatedPath))
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(), `UPDATE sessions SET data_version = 211`)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(), `DELETE FROM skipped_files`)
	require.NoError(t, err)
	_, err = archive.ExecContext(t.Context(), `PRAGMA user_version = 211`)
	require.NoError(t, err)
	require.NoError(t, archive.Close())

	reopened, err := db.OpenIsolated(t.Context(), archivePath)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reopened.Close()) })
	_, err = reopened.StarSession(t.Context(), curatedSessionID)
	require.NoError(t, err)

	assert.Equal(t, 211, reopened.GetSessionDataVersion(t.Context(), emptySessionID))
	assert.Equal(t, 211, reopened.GetSessionDataVersion(t.Context(), curatedSessionID))
	assert.Equal(t, db.CurrentDataVersion(), reopened.GetSessionDataVersion(t.Context(), realSessionID))

	upgraded := sync.NewEngine(t.Context(), reopened, cfg)
	t.Cleanup(upgraded.Close)
	upgraded.SyncAll(t.Context(), nil)

	// Uncurated remote empty placeholder is removed instead of retained as source-missing.
	gone, err := reopened.GetSession(t.Context(), emptySessionID)
	require.NoError(t, err)
	assert.Nil(t, gone, "remote empty implicit placeholder must be deleted on v212 upgrade")
	assert.False(t, reopened.IsSessionExcluded(t.Context(), emptySessionID))

	// Curated remote row and real remote implicit row remain intact.
	curated, err := reopened.GetSession(t.Context(), curatedSessionID)
	require.NoError(t, err)
	require.NotNil(t, curated, "curated remote implicit row must be preserved")
	require.NotNil(t, curated.DisplayName)
	assert.Equal(t, "Keep remote", *curated.DisplayName)
	var curatedStarred int
	require.NoError(t, reopened.Reader().QueryRow(t.Context(),
		`SELECT COUNT(*) FROM starred_sessions WHERE session_id = ?`, curatedSessionID,
	).Scan(&curatedStarred))
	assert.Equal(t, 1, curatedStarred)

	kept, err := reopened.GetSession(t.Context(), realSessionID)
	require.NoError(t, err)
	assert.NotNil(t, kept)
}
