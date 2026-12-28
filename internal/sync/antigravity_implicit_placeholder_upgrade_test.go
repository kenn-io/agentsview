package sync_test

import (
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync"
)

func TestSyncAntigravityCLIImplicitEmptyPlaceholderSkippedAndRecovered(t *testing.T) {
	t.Parallel()
	const id = "aaaa1111-bbbb-2222-cccc-333344445555"
	root := t.TempDir()
	implPath := filepath.Join(root, "implicit", id+".pb")
	require.NoError(t, os.MkdirAll(filepath.Dir(implPath), 0o755))
	require.NoError(t, os.WriteFile(implPath, []byte("opaque-encrypted-pb"), 0o600))

	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, database.Close()) })

	baseFactory, ok := providers.FactoryByType(parser.AgentAntigravityCLI)
	require.True(t, ok)
	counting := &parseCountingProvider{
		Provider: baseFactory.NewProvider(parser.ProviderConfig{
			Roots:   []string{root},
			Machine: "local",
		}),
	}
	cfg := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			parseCountingFactory{provider: counting},
		},
	}
	engine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Synced)
	assert.Equal(t, int64(1), counting.parseCalls.Load(), "initial sync should parse the empty implicit file once")

	sessionID := "antigravity-cli:implicit-" + id
	sess, err := database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	assert.Nil(t, sess, "empty implicit placeholder must not be stored")

	skips, err := database.LoadSkippedFiles(t.Context())
	require.NoError(t, err)
	assert.NotEmpty(t, skips, "empty implicit placeholder should be cached in skipped_files")

	// Unchanged syncs (both warm and reloaded from skipped_files) must reuse
	// the skip cache without reparsing the empty file.
	unchanged := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, unchanged.Synced)
	assert.Equal(t, 1, unchanged.Skipped)
	assert.Equal(t, int64(1), counting.parseCalls.Load(), "unchanged warm sync must hit skipped_files without reparsing")

	reloaded := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(reloaded.Close)
	unchangedCold := reloaded.SyncAll(t.Context(), nil)
	assert.Zero(t, unchangedCold.Synced)
	assert.Equal(t, 1, unchangedCold.Skipped)
	assert.Equal(t, int64(1), counting.parseCalls.Load(), "unchanged cold sync must reuse persisted skipped_files without reparsing")

	// When history.jsonl later records a prompt for this implicit UUID, the
	// composite fingerprint changes and the next sync reparses and imports it.
	historyLine := `{"conversationId":"` + id + `","workspace":"/tmp/demo-project","display":"follow up","timestamp":1785232800000}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, "history.jsonl"), []byte(historyLine), 0o600))

	recovered := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, recovered.Synced)
	assert.Equal(t, int64(2), counting.parseCalls.Load(), "adding history.jsonl must invalidate the skip cache and reparse once")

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
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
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
	archive, err := sql.Open("agentsview_archive_sqlite3", archivePath)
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

	reopened, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reopened.Close()) })

	// The 0-message implicit placeholder stays stale for upgrade cleanup;
	// version 212's narrowing to zero-message rows is tested directly in
	// internal/db because later versions may also reparse antigravity-cli/codex.
	assert.Equal(t, 211, reopened.GetSessionDataVersion(t.Context(), emptySessionID))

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
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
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
	raw, err := sql.Open("agentsview_archive_sqlite3", archivePath)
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
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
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
	archive, err := sql.Open("agentsview_archive_sqlite3", archivePath)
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

	reopened, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reopened.Close()) })
	_, err = reopened.StarSession(t.Context(), curatedSessionID)
	require.NoError(t, err)

	assert.Equal(t, 211, reopened.GetSessionDataVersion(t.Context(), emptySessionID))
	assert.Equal(t, 211, reopened.GetSessionDataVersion(t.Context(), curatedSessionID))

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

func TestSyncAntigravityCLIImplicitPreservesRecallReferencedSessions(t *testing.T) {
	t.Parallel()
	const (
		recallEntryID = "1212aaaa-1111-2222-3333-444455556666"
		emptyID       = "5656cccc-1111-2222-3333-666677778888"
	)
	root := t.TempDir()
	implDir := filepath.Join(root, "implicit")
	require.NoError(t, os.MkdirAll(implDir, 0o755))

	entryPath := filepath.Join(implDir, recallEntryID+".pb")
	emptyPath := filepath.Join(implDir, emptyID+".pb")
	for _, p := range []string{entryPath, emptyPath} {
		require.NoError(t, os.WriteFile(p, []byte("opaque-encrypted-pb"), 0o600))
	}

	archivePath := filepath.Join(t.TempDir(), "archive.db")
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, database.Close()) })

	entrySessionID := "antigravity-cli:implicit-" + recallEntryID
	emptySessionID := "antigravity-cli:implicit-" + emptyID

	raw, err := sql.Open("agentsview_archive_sqlite3", archivePath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
		INSERT INTO sessions(id, project, machine, agent, message_count, started_at, ended_at, file_path, data_version)
		VALUES
			(?, '', 'local', 'antigravity-cli', 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, 211),
			(?, '', 'local', 'antigravity-cli', 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, 211)`,
		entrySessionID, entryPath,
		emptySessionID, emptyPath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
		INSERT INTO recall_entries(id, type, scope, status, review_state, title, body, source_session_id)
		VALUES ('recall-1', 'decision', 'project', 'accepted', 'reviewed_human', 'Keep decision', 'Reviewed body', ?)`,
		entrySessionID)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)

	// Session referenced by recall_entries survives with its recall row intact.
	kept, err := database.GetSession(t.Context(), entrySessionID)
	require.NoError(t, err)
	assert.NotNil(t, kept, "recall-referenced session %s must be preserved", entrySessionID)
	var recallCount int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT COUNT(*) FROM recall_entries WHERE id = 'recall-1'`).Scan(&recallCount))
	assert.Equal(t, 1, recallCount)

	// Unreferenced empty placeholder is deleted.
	gone, err := database.GetSession(t.Context(), emptySessionID)
	require.NoError(t, err)
	assert.Nil(t, gone)
}

func TestResyncAllAntigravityCLIImplicitPlaceholderCleanupAndZeroWriteGuard(t *testing.T) {
	t.Parallel()
	const (
		emptyID     = "7878aaaa-1111-2222-3333-444455556666"
		curatedID   = "8989bbbb-1111-2222-3333-555566667777"
		recallID    = "9090cccc-1111-2222-3333-666677778888"
		populatedID = "9191dddd-1111-2222-3333-777788889999"
	)
	root := t.TempDir()
	implDir := filepath.Join(root, "implicit")
	require.NoError(t, os.MkdirAll(implDir, 0o755))

	emptyPath := filepath.Join(implDir, emptyID+".pb")
	curatedPath := filepath.Join(implDir, curatedID+".pb")
	recallPath := filepath.Join(implDir, recallID+".pb")
	populatedPath := filepath.Join(implDir, populatedID+".pb")
	for _, p := range []string{emptyPath, curatedPath, recallPath, populatedPath} {
		require.NoError(t, os.WriteFile(p, []byte("opaque-encrypted-pb"), 0o600))
	}
	historyPath := filepath.Join(root, "history.jsonl")
	require.NoError(t, os.WriteFile(historyPath, []byte(
		`{"conversationId":"`+populatedID+`","workspace":"/tmp/proj-rebuild","display":"archived prompt","timestamp":1785232800000}`+"\n",
	), 0o600))

	archivePath := filepath.Join(t.TempDir(), "archive.db")
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, database.Close()) })

	cfg := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
		Machine:   "local",
	}
	engine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	emptySessionID := "antigravity-cli:implicit-" + emptyID
	curatedSessionID := "antigravity-cli:implicit-" + curatedID
	recallSessionID := "antigravity-cli:implicit-" + recallID
	populatedSessionID := "antigravity-cli:implicit-" + populatedID

	raw, err := sql.Open("agentsview_archive_sqlite3", archivePath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
		INSERT INTO sessions(id, project, machine, agent, display_name, message_count, started_at, ended_at, file_path, data_version)
		VALUES
			(?, '', 'local', 'antigravity-cli', NULL, 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, 211),
			(?, '', 'local', 'antigravity-cli', 'Keep on rebuild', 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, 211),
			(?, '', 'local', 'antigravity-cli', NULL, 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, 211)`,
		emptySessionID, emptyPath,
		curatedSessionID, curatedPath,
		recallSessionID, recallPath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
		INSERT INTO recall_entries(id, type, scope, status, review_state, title, body, source_session_id)
		VALUES ('rebuild-recall', 'decision', 'project', 'accepted', 'reviewed_human', 'Keep recall', 'Body', ?)`,
		recallSessionID)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	// Remove history.jsonl so every discovered file on disk is now an empty
	// implicit .pb. ResyncAll must complete without hitting the zero-write
	// abort guard, drop the uncurated empty placeholder, and preserve curated,
	// recall-linked, and previously populated sessions via orphan copying.
	require.NoError(t, os.Remove(historyPath))

	resyncStats := engine.ResyncAll(t.Context(), nil)
	require.False(t, resyncStats.Aborted, "warnings: %v", resyncStats.Warnings)
	assert.True(t, resyncStats.ArchiveRebuilt)

	gone, err := database.GetSession(t.Context(), emptySessionID)
	require.NoError(t, err)
	assert.Nil(t, gone, "uncurated empty placeholder must not survive ResyncAll")
	assert.False(t, database.IsSessionExcluded(t.Context(), emptySessionID))

	for _, keptID := range []string{curatedSessionID, recallSessionID, populatedSessionID} {
		kept, getErr := database.GetSession(t.Context(), keptID)
		require.NoError(t, getErr)
		require.NotNil(t, kept, "session %s must be preserved across ResyncAll", keptID)
	}
	msgs := fetchMessages(t, database, populatedSessionID)
	require.Len(t, msgs, 1)
	assert.Equal(t, "archived prompt", msgs[0].Content)
	var recallCount int
	require.NoError(t, database.Reader().QueryRow(t.Context(),
		`SELECT COUNT(*) FROM recall_entries WHERE id = 'rebuild-recall'`).Scan(&recallCount))
	assert.Equal(t, 1, recallCount)
}

func TestParseDiffAntigravityCLIImplicitPlaceholders(t *testing.T) {
	t.Parallel()
	const (
		emptyID     = "a1a1aaaa-1111-2222-3333-444455556666"
		curatedID   = "b2b2bbbb-1111-2222-3333-555566667777"
		populatedID = "c3c3cccc-1111-2222-3333-666677778888"
	)
	root := t.TempDir()
	implDir := filepath.Join(root, "implicit")
	require.NoError(t, os.MkdirAll(implDir, 0o755))

	emptyPath := filepath.Join(implDir, emptyID+".pb")
	curatedPath := filepath.Join(implDir, curatedID+".pb")
	populatedPath := filepath.Join(implDir, populatedID+".pb")
	for _, p := range []string{emptyPath, curatedPath, populatedPath} {
		require.NoError(t, os.WriteFile(p, []byte("opaque-encrypted-pb"), 0o600))
	}
	historyPath := filepath.Join(root, "history.jsonl")
	require.NoError(t, os.WriteFile(historyPath, []byte(
		`{"conversationId":"`+populatedID+`","workspace":"/tmp/proj-diff","display":"kept prompt","timestamp":1785232800000}`+"\n",
	), 0o600))

	archivePath := filepath.Join(t.TempDir(), "archive.db")
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, database.Close()) })

	cfg := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
		Machine:   "local",
	}
	engine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	emptySessionID := "antigravity-cli:implicit-" + emptyID
	curatedSessionID := "antigravity-cli:implicit-" + curatedID
	populatedSessionID := "antigravity-cli:implicit-" + populatedID

	raw, err := sql.Open("agentsview_archive_sqlite3", archivePath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
		INSERT INTO sessions(id, project, machine, agent, display_name, message_count, started_at, ended_at, file_path, data_version)
		VALUES
			(?, '', 'local', 'antigravity-cli', NULL, 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, ?),
			(?, '', 'local', 'antigravity-cli', 'Keep in diff', 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, ?)`,
		emptySessionID, emptyPath, db.CurrentDataVersion(),
		curatedSessionID, curatedPath, db.CurrentDataVersion())
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	require.NoError(t, os.Remove(historyPath))

	report, err := engine.ParseDiff(t.Context(), sync.ParseDiffOptions{})
	require.NoError(t, err)
	assert.Zero(t, report.Totals.Changed, "kept and eligible placeholders must not report parser drift")
	assert.Equal(t, 1, report.Totals.ExcludedByParser)
	assert.Equal(t, 2, report.Totals.Skipped)

	byID := make(map[string]sync.DiffClass, len(report.Sessions))
	for _, s := range report.Sessions {
		byID[s.SessionID] = s.Class
	}
	assert.Equal(t, sync.DiffExcluded, byID[emptySessionID])
	assert.Equal(t, sync.DiffSkipped, byID[curatedSessionID])
	assert.Equal(t, sync.DiffSkipped, byID[populatedSessionID])
}

func TestSyncAntigravityCLIImplicitCleanupOnlyEmitsSyncNotification(t *testing.T) {
	t.Parallel()
	const emptyID = "d4d4dddd-1111-2222-3333-444455556666"
	root := t.TempDir()
	implDir := filepath.Join(root, "implicit")
	require.NoError(t, os.MkdirAll(implDir, 0o755))
	emptyPath := filepath.Join(implDir, emptyID+".pb")
	require.NoError(t, os.WriteFile(emptyPath, []byte("opaque-encrypted-pb"), 0o600))

	archivePath := filepath.Join(t.TempDir(), "archive.db")
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, database.Close()) })

	emptySessionID := "antigravity-cli:implicit-" + emptyID
	raw, err := sql.Open("agentsview_archive_sqlite3", archivePath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
		INSERT INTO sessions(id, project, machine, agent, message_count, started_at, ended_at, file_path, data_version)
		VALUES (?, '', 'local', 'antigravity-cli', 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, 211)`,
		emptySessionID, emptyPath)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	emitter := &fakeEmitter{}
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
		Machine:   "local",
		Emitter:   emitter,
	})
	t.Cleanup(engine.Close)

	first := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, first.PlaceholdersDeleted())
	assert.True(t, first.ChangedArchive())
	assert.Equal(t, []string{"sessions"}, emitter.got())

	var merged sync.SyncStats
	merged.Merge(first)
	assert.Equal(t, 1, merged.PlaceholdersDeleted())
	assert.True(t, merged.ChangedArchive())

	// A follow-up pass with nothing left to delete emits nothing.
	second := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, second.PlaceholdersDeleted())
	assert.False(t, second.ChangedArchive())
	assert.Equal(t, []string{"sessions"}, emitter.got())
}

func TestSyncAntigravityCLIImplicitPlaceholderPreservesExternalParentLinks(t *testing.T) {
	t.Parallel()
	const (
		childLinkID  = "d1d1aaaa-1111-2222-3333-444455556666"
		parentLinkID = "d2d2bbbb-1111-2222-3333-555566667777"
		emptyID      = "d3d3cccc-1111-2222-3333-666677778888"
	)
	root := t.TempDir()
	implDir := filepath.Join(root, "implicit")
	require.NoError(t, os.MkdirAll(implDir, 0o755))

	childLinkPath := filepath.Join(implDir, childLinkID+".pb")
	parentLinkPath := filepath.Join(implDir, parentLinkID+".pb")
	emptyPath := filepath.Join(implDir, emptyID+".pb")
	for _, p := range []string{childLinkPath, parentLinkPath, emptyPath} {
		require.NoError(t, os.WriteFile(p, []byte("opaque-encrypted-pb"), 0o600))
	}

	archivePath := filepath.Join(t.TempDir(), "archive.db")
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, database.Close()) })

	childLinkSessionID := "antigravity-cli:implicit-" + childLinkID
	parentLinkSessionID := "antigravity-cli:implicit-" + parentLinkID
	emptySessionID := "antigravity-cli:implicit-" + emptyID

	raw, err := sql.Open("agentsview_archive_sqlite3", archivePath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
		INSERT INTO sessions(id, project, machine, agent, message_count, started_at, ended_at, file_path, data_version)
		VALUES
			(?, '', 'local', 'antigravity-cli', 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, 211),
			(?, '', 'local', 'antigravity-cli', 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, 211),
			(?, '', 'local', 'antigravity-cli', 0, '2026-07-28T09:00:00Z', '2026-07-28T09:00:00Z', ?, 211),
			('claude:parent-owner', 'proj', 'local', 'claude', 1, '2026-07-28T09:00:00Z', '2026-07-28T09:01:00Z', NULL, 212),
			('claude:populated-child', 'proj', 'local', 'claude', 1, '2026-07-28T09:02:00Z', '2026-07-28T09:03:00Z', NULL, 212)`,
		childLinkSessionID, childLinkPath,
		parentLinkSessionID, parentLinkPath,
		emptySessionID, emptyPath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
		INSERT INTO session_external_parents(session_id, parent_session_id)
		VALUES
			(?, 'claude:parent-owner'),
			('claude:populated-child', ?)`,
		childLinkSessionID, parentLinkSessionID)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	diffReport, err := engine.ParseDiff(t.Context(), sync.ParseDiffOptions{
		Agents: []parser.AgentType{parser.AgentAntigravityCLI},
	})
	require.NoError(t, err)
	diffByID := make(map[string]sync.SessionDiff, len(diffReport.Sessions))
	for _, s := range diffReport.Sessions {
		diffByID[s.SessionID] = s
	}
	assert.Equal(t, sync.DiffSkipped, diffByID[childLinkSessionID].Class)
	assert.Equal(t, sync.DiffSkipped, diffByID[parentLinkSessionID].Class)
	assert.Equal(t, sync.DiffExcluded, diffByID[emptySessionID].Class)

	stats := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, stats.PlaceholdersDeleted())

	for _, keptID := range []string{childLinkSessionID, parentLinkSessionID} {
		kept, getErr := database.GetSession(t.Context(), keptID)
		require.NoError(t, getErr)
		assert.NotNil(t, kept, "external-parent linked session %s must be preserved", keptID)
	}
	gone, err := database.GetSession(t.Context(), emptySessionID)
	require.NoError(t, err)
	assert.Nil(t, gone, "unannotated empty placeholder must be deleted")
}

func encryptSyntheticAntigravityPB(t *testing.T, key []byte, text string) []byte {
	t.Helper()
	require.Less(t, len(text), 128, "single-byte varint length for test fixture")
	plain := append([]byte{0x0a, byte(len(text))}, []byte(text)...)
	nonce := []byte("0123456789abcdef")
	block, err := aes.NewCipher(key)
	require.NoError(t, err)
	ciphertext := make([]byte, len(plain))
	cipher.NewCTR(block, nonce).XORKeyStream(ciphertext, plain)
	return append(append([]byte(nil), nonce...), ciphertext...)
}

func TestSyncAntigravityCLIImplicitEmptyPlaceholderRecoveredWhenKeyConfigured(t *testing.T) {
	const id = "e4e4dddd-1111-2222-3333-777788889999"
	const promptText = "Recovered encrypted implicit conversation prompt text for key reload test"
	key := []byte("0123456789abcdef")
	encodedKey := base64.StdEncoding.EncodeToString(key)

	t.Setenv("ANTIGRAVITY_KEY", "")

	root := t.TempDir()
	implPath := filepath.Join(root, "implicit", id+".pb")
	require.NoError(t, os.MkdirAll(filepath.Dir(implPath), 0o755))
	require.NoError(t, os.WriteFile(implPath, encryptSyntheticAntigravityPB(t, key, promptText), 0o600))

	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, database.Close()) })

	baseFactory, ok := providers.FactoryByType(parser.AgentAntigravityCLI)
	require.True(t, ok)
	counting := &parseCountingProvider{
		Provider: baseFactory.NewProvider(parser.ProviderConfig{
			Roots:   []string{root},
			Machine: "local",
		}),
	}
	cfg := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			parseCountingFactory{provider: counting},
		},
	}

	firstEngine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(firstEngine.Close)

	initial := firstEngine.SyncAll(t.Context(), nil)
	assert.Zero(t, initial.Synced)
	assert.Equal(t, int64(1), counting.parseCalls.Load())

	unchanged := firstEngine.SyncAll(t.Context(), nil)
	assert.Zero(t, unchanged.Synced)
	assert.Equal(t, 1, unchanged.Skipped)
	assert.Equal(t, int64(1), counting.parseCalls.Load(), "unchanged .pb stays cached while key is unset")

	sessionID := "antigravity-cli:implicit-" + id
	sess, err := database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	assert.Nil(t, sess)

	// Configure ANTIGRAVITY_KEY and build a fresh engine against the same
	// database (simulating restart) without modifying the .pb file on disk.
	t.Setenv("ANTIGRAVITY_KEY", encodedKey)
	restarted := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(restarted.Close)

	recovered := restarted.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, recovered.Synced)
	assert.Equal(t, int64(2), counting.parseCalls.Load(), "setting ANTIGRAVITY_KEY must invalidate the rowless .pb skip entry")

	sess, err = database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, 1, sess.MessageCount)
	msgs, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Contains(t, msgs[0].Content, promptText)
}

func TestSyncAntigravityCLIConversationPBPreservedOnKeylessRestart(t *testing.T) {
	const id = "f5f5eeee-1111-2222-3333-888899990000"
	const promptText = "Decrypted legacy conversation transcript that must survive keyless restarts"
	key := []byte("0123456789abcdef")
	encodedKey := base64.StdEncoding.EncodeToString(key)

	t.Setenv("ANTIGRAVITY_KEY", encodedKey)

	root := t.TempDir()
	convPath := filepath.Join(root, "conversations", id+".pb")
	require.NoError(t, os.MkdirAll(filepath.Dir(convPath), 0o755))
	require.NoError(t, os.WriteFile(convPath, encryptSyntheticAntigravityPB(t, key, promptText), 0o600))

	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, database.Close()) })

	baseFactory, ok := providers.FactoryByType(parser.AgentAntigravityCLI)
	require.True(t, ok)
	counting := &parseCountingProvider{
		Provider: baseFactory.NewProvider(parser.ProviderConfig{
			Roots:   []string{root},
			Machine: "local",
		}),
	}
	cfg := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			parseCountingFactory{provider: counting},
		},
	}

	keyedEngine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(keyedEngine.Close)

	initial := keyedEngine.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, initial.Synced)
	assert.Equal(t, int64(1), counting.parseCalls.Load())

	sessionID := "antigravity-cli:" + id
	msgs, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Contains(t, msgs[0].Content, promptText)

	// Restarting without ANTIGRAVITY_KEY must keep the stored file_hash fresh
	// so the archived decrypted transcript is neither reparsed nor wiped.
	t.Setenv("ANTIGRAVITY_KEY", "")
	keylessEngine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(keylessEngine.Close)

	afterRestart := keylessEngine.SyncAll(t.Context(), nil)
	assert.Zero(t, afterRestart.Synced)
	assert.Equal(t, int64(1), counting.parseCalls.Load(), "keyless restart must not reparse unchanged stored .pb session")

	sess, err := database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, 1, sess.MessageCount)
	msgs, err = database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Contains(t, msgs[0].Content, promptText)
}
