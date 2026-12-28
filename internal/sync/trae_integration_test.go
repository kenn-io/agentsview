package sync

import (
	"database/sql"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func writeTraeSyncDB(t *testing.T, path, reply string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.PingContext(t.Context()))
	_, err = db.ExecContext(t.Context(), `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)
	value, err := json.Marshal(map[string]any{"list": []any{traeSyncSession("rewrite", reply)}}, json.Deterministic(true))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO ItemTable(key, value) VALUES (?, ?)`, "memento/icube-ai-agent-storage", value)
	require.NoError(t, err)
}

func writeTraeSyncDBWithoutStorageKey(t *testing.T, path string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.PingContext(t.Context()))
	_, err = db.ExecContext(t.Context(), `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO ItemTable(key, value) VALUES (?, ?)`, "memento/unrelated-chat-storage", `{"list":[{"sessionId":"ignored","messages":[{"role":"user","content":"wrong"}]}]}`)
	require.NoError(t, err)
}

func writeTraeSyncModularData(t *testing.T, root string) {
	t.Helper()
	path := filepath.Join(filepath.Dir(root), "ModularData", "ai-agent", "database.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("encrypted header"), 0o644))
}

func rewriteTraeSyncDB(t *testing.T, path, reply string, mtime time.Time) {
	t.Helper()

	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	value, err := json.Marshal(map[string]any{"list": []any{traeSyncSession("rewrite", reply)}}, json.Deterministic(true))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE ItemTable SET value = ? WHERE key = ?`, value, "memento/icube-ai-agent-storage")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.NoError(t, os.Chtimes(path, mtime, mtime))
}

func setTraeSyncDBSessions(t *testing.T, path string, sessions []any, mtime time.Time) {
	t.Helper()

	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	value, err := json.Marshal(map[string]any{"list": sessions}, json.Deterministic(true))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE ItemTable SET value = ? WHERE key = ?`, value, "memento/icube-ai-agent-storage")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.NoError(t, os.Chtimes(path, mtime, mtime))
}

func seedTraeSyncWALDB(t *testing.T, path string, sessions []any) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, db.PingContext(t.Context()))
	var journalMode string
	require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA journal_mode=WAL").Scan(&journalMode))
	require.Equal(t, "wal", journalMode)
	_, err = db.ExecContext(t.Context(), "PRAGMA wal_autocheckpoint=0")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)
	value, err := json.Marshal(map[string]any{"list": sessions}, json.Deterministic(true))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO ItemTable(key, value) VALUES (?, ?)`,
		"memento/icube-ai-agent-storage", value,
	)
	require.NoError(t, err)
}

func traeSyncSession(id, reply string) map[string]any {
	return map[string]any{
		"sessionId": id, "createdAt": 1715340600000, "updatedAt": 1715340900000,
		"messages": []any{
			map[string]any{"role": "user", "content": "same prompt"},
			map[string]any{"role": "assistant", "content": reply},
		},
	}
}

func TestTraeEncryptedLayoutReportsUnsupportedSource(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(t *testing.T, path string)
	}{
		{
			name: "empty stub",
			setup: func(t *testing.T, path string) {
				t.Helper()

				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				db, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				defer db.Close()
				_, err = db.ExecContext(t.Context(), `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`)
				require.NoError(t, err)
				value, err := json.Marshal(map[string]any{"list": []any{map[string]any{
					"sessionId": "stub",
					"messages":  []any{},
				}}}, json.Deterministic(true))
				require.NoError(t, err)
				_, err = db.ExecContext(t.Context(), `INSERT INTO ItemTable(key, value) VALUES (?, ?)`, "memento/icube-ai-agent-storage", value)
				require.NoError(t, err)
			},
		},
		{
			name: "missing storage key",
			setup: func(t *testing.T, path string) {
				t.Helper()

				writeTraeSyncDBWithoutStorageKey(t, path)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root := filepath.Join(t.TempDir(), "Trae", "User")
			path := filepath.Join(root, "globalStorage", "state.vscdb")
			test.setup(t, path)
			writeTraeSyncModularData(t, root)

			database := dbtest.OpenTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}},
				Machine:   "devbox",
			})
			res := engine.processFile(t.Context(), parser.DiscoveredFile{
				Path:  path,
				Agent: parser.AgentTrae,
			})
			require.NoError(t, res.err)
			assert.True(t, res.skip)
			assert.False(t, res.forceReplace)
			assert.True(t, res.suppressPresenceSweep)
			assert.Zero(t, res.providerFailureCount)
			assert.Zero(t, res.providerWideFailureCount)
			assert.Empty(t, res.results)

			var stats SyncStats
			engine.writer.Anomalies.MergeInto(&stats.Anomalies)
			assert.Equal(t, 1, stats.Anomalies.UnsupportedSourceLayoutsTotal)
			assert.Equal(t, 1, stats.Anomalies.UnsupportedSourceLayoutsByAgent[string(parser.AgentTrae)])
		})
	}
}

func TestReconcileTraeUnsupportedSiblingPreservesArchiveAuthority(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "Trae", "User")
	globalPath := filepath.Join(root, "globalStorage", "state.vscdb")
	unsupportedPath := filepath.Join(root, "workspaceStorage", "unsupported", "state.vscdb")
	writeTraeSyncDB(t, globalPath, "supported reply")
	writeTraeSyncDB(t, unsupportedPath, "unsupported reply")
	workspaceInfo, err := os.Stat(unsupportedPath)
	require.NoError(t, err)
	setTraeSyncDBSessions(t, unsupportedPath, []any{
		traeSyncSession("unsupported", "unsupported reply"),
	}, workspaceInfo.ModTime())
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}},
		Machine:   "devbox",
	})
	t.Cleanup(engine.Close)

	initial := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 2, initial.Synced, "both siblings must be discovered and synced")
	assert.Zero(t, initial.Failed)
	supported, err := database.GetSession(t.Context(), "trae:rewrite")
	require.NoError(t, err)
	assert.NotNil(t, supported, "supported sibling must be seeded")
	unsupported, err := database.GetSession(t.Context(), "trae:unsupported")
	require.NoError(t, err)
	assert.NotNil(t, unsupported, "unsupported sibling must be seeded")

	require.NoError(t, os.Remove(unsupportedPath))
	writeTraeSyncDBWithoutStorageKey(t, unsupportedPath)
	writeTraeSyncModularData(t, root)

	stats, _, err := engine.ReconcileWatchRootsWithStats(
		t.Context(), nil, true, nil,
	)
	require.NoError(t, err)
	assert.Zero(t, stats.Failed)
	assert.Zero(t, engine.LastReconciliationResult().ProviderFailures)
	assert.Equal(t, 1, stats.Anomalies.UnsupportedSourceLayoutsTotal)
	unsupported, err = database.GetSession(t.Context(), "trae:unsupported")
	require.NoError(t, err)
	assert.NotNil(t, unsupported, "unsupported container member must remain active")

	globalInfo, err := os.Stat(globalPath)
	require.NoError(t, err)
	setTraeSyncDBSessions(t, globalPath, []any{}, globalInfo.ModTime().Add(time.Second))

	stats, _, err = engine.ReconcileWatchRootsWithStats(
		t.Context(), nil, true, nil,
	)
	require.NoError(t, err)
	assert.Zero(t, stats.Failed)
	assert.Zero(t, engine.LastReconciliationResult().ProviderFailures)

	supported, err = database.GetSession(t.Context(), "trae:rewrite")
	require.NoError(t, err)
	assert.NotNil(t, supported, "supported sibling removal remains browsable")
	unsupported, err = database.GetSession(t.Context(), "trae:unsupported")
	require.NoError(t, err)
	assert.NotNil(t, unsupported, "unsupported container member must remain active")
}

func TestReconcileTraeUnsupportedContainerRemovalPreservesArchive(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "Trae", "User")
	globalPath := filepath.Join(root, "globalStorage", "state.vscdb")
	unsupportedPath := filepath.Join(root, "workspaceStorage", "unsupported", "state.vscdb")
	writeTraeSyncDB(t, globalPath, "supported reply")
	writeTraeSyncDB(t, unsupportedPath, "unsupported reply")
	workspaceInfo, err := os.Stat(unsupportedPath)
	require.NoError(t, err)
	setTraeSyncDBSessions(t, unsupportedPath, []any{
		traeSyncSession("unsupported", "unsupported reply"),
	}, workspaceInfo.ModTime())
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}},
		Machine:   "devbox",
	})
	t.Cleanup(engine.Close)

	initial := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 2, initial.Synced)
	assert.Zero(t, initial.Failed)
	seeded, err := database.GetSession(t.Context(), "trae:unsupported")
	require.NoError(t, err)
	assert.NotNil(t, seeded)

	require.NoError(t, os.Remove(unsupportedPath))
	stats, _, err := engine.ReconcileWatchRootsWithStats(
		t.Context(), nil, true, nil,
	)
	require.NoError(t, err)
	assert.Zero(t, stats.Failed)
	assert.Zero(t, engine.LastReconciliationResult().ProviderFailures)

	preserved, err := database.GetSession(t.Context(), "trae:unsupported")
	require.NoError(t, err)
	assert.NotNil(t, preserved, "vanished unsupported container must preserve its archive member")
}

func TestWatchBatchTraeMissingContainerPreservesArchive(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "Trae", "User")
	path := filepath.Join(root, "globalStorage", "state.vscdb")
	writeTraeSyncDB(t, path, "archived reply")
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}},
		Machine:   "devbox",
	})
	t.Cleanup(engine.Close)

	initial := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, initial.Synced)
	require.Zero(t, initial.Failed)
	require.NoError(t, os.Remove(path))

	err := ApplyWatchBatch(t.Context(), engine, filewatch.WatchBatch{
		Paths: []string{path, path + "-wal"},
	}, nil)
	require.NoError(t, err)
	assert.Zero(t, engine.LastSyncStats().Failed)

	active, err := database.GetSession(t.Context(), "trae:rewrite")
	require.NoError(t, err)
	assert.NotNil(t, active,
		"a vanished persistent container cannot prove member deletion")
	archived, err := database.GetSessionFull(t.Context(), "trae:rewrite")
	require.NoError(t, err)
	require.NotNil(t, archived)
	assert.Nil(t, archived.DeletionCause)
}

func TestReconcileTraeCompleteContainerTombstonesRemovedMember(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "Trae", "User")
	path := filepath.Join(root, "globalStorage", "state.vscdb")
	writeTraeSyncDB(t, path, "first reply")
	info, err := os.Stat(path)
	require.NoError(t, err)
	setTraeSyncDBSessions(t, path, []any{
		traeSyncSession("removed", "first reply"),
		traeSyncSession("kept", "second reply"),
	}, info.ModTime())
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}},
		Machine:   "devbox",
	})
	t.Cleanup(engine.Close)

	initial := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 2, initial.Synced)
	assert.Zero(t, initial.Failed)

	info, err = os.Stat(path)
	require.NoError(t, err)
	setTraeSyncDBSessions(t, path, []any{
		traeSyncSession("kept", "second reply"),
	}, info.ModTime().Add(time.Second))
	stats, _, err := engine.ReconcileWatchRootsWithStats(
		t.Context(), nil, true, nil,
	)
	require.NoError(t, err)
	assert.Zero(t, stats.Failed)

	kept, err := database.GetSession(t.Context(), "trae:kept")
	require.NoError(t, err)
	assert.NotNil(t, kept, "remaining container member must stay active")
	removed, err := database.GetSession(t.Context(), "trae:removed")
	require.NoError(t, err)
	assert.NotNil(t, removed, "removed container member must remain browsable")
	archived, err := database.GetSessionFull(t.Context(), "trae:removed")
	require.NoError(t, err)
	assertSourceMissingState(t, archived)
}

// Legacy Trae workspace stores keep title-only drafts with no messages next to
// real sessions, and some stores hold nothing but drafts. Every pass must read
// those stores without a failure, and a session removed from a store that
// still lists drafts is reconciled like any other removed member.
func TestSyncTraeLegacyDraftsDoNotFailPasses(t *testing.T) {
	t.Parallel()
	draft := func(id string) map[string]any {
		return map[string]any{
			"sessionId": id, "title": "draft",
			"createdAt": 1715340600000, "updatedAt": 1715340900000,
			"messages": []any{},
		}
	}
	root := filepath.Join(t.TempDir(), "Trae", "User")
	mixedPath := filepath.Join(root, "workspaceStorage", "mixed", "state.vscdb")
	draftsPath := filepath.Join(root, "workspaceStorage", "drafts", "state.vscdb")
	writeTraeSyncDB(t, mixedPath, "seed reply")
	writeTraeSyncDB(t, draftsPath, "seed reply")
	mixedInfo, err := os.Stat(mixedPath)
	require.NoError(t, err)
	setTraeSyncDBSessions(t, mixedPath, []any{
		traeSyncSession("kept", "kept reply"),
		traeSyncSession("removed", "removed reply"),
		draft("draft-beside"),
	}, mixedInfo.ModTime())
	draftsInfo, err := os.Stat(draftsPath)
	require.NoError(t, err)
	setTraeSyncDBSessions(t, draftsPath, []any{
		draft("draft-alone"),
	}, draftsInfo.ModTime())
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}},
		Machine:   "devbox",
	})
	t.Cleanup(engine.Close)

	initial := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, initial.Failed)
	for _, id := range []string{"trae:kept", "trae:removed"} {
		stored, err := database.GetSession(t.Context(), id)
		require.NoError(t, err)
		assert.NotNil(t, stored, "%s must be archived", id)
	}
	for _, id := range []string{"trae:draft-beside", "trae:draft-alone"} {
		stored, err := database.GetSession(t.Context(), id)
		require.NoError(t, err)
		assert.Nil(t, stored, "%s holds no messages to archive", id)
	}

	setTraeSyncDBSessions(t, mixedPath, []any{
		traeSyncSession("kept", "kept reply"),
		draft("draft-beside"),
	}, mixedInfo.ModTime().Add(time.Second))
	stats, _, err := engine.ReconcileWatchRootsWithStats(
		t.Context(), nil, true, nil,
	)
	require.NoError(t, err)
	assert.Zero(t, stats.Failed)
	assert.Zero(t, engine.LastReconciliationResult().ProviderFailures)

	kept, err := database.GetSessionFull(t.Context(), "trae:kept")
	require.NoError(t, err)
	require.NotNil(t, kept)
	assert.Nil(t, kept.SourceMissingAt)
	removed, err := database.GetSessionFull(t.Context(), "trae:removed")
	require.NoError(t, err)
	assertSourceMissingState(t, removed)
}

func TestReconcileTraeEmptyContainerTombstonesLastMember(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "Trae", "User")
	path := filepath.Join(root, "globalStorage", "state.vscdb")
	writeTraeSyncDB(t, path, "last reply")
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}},
		Machine:   "devbox",
	})
	t.Cleanup(engine.Close)

	initial := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, initial.Synced)
	assert.Zero(t, initial.Failed)

	info, err := os.Stat(path)
	require.NoError(t, err)
	setTraeSyncDBSessions(t, path, []any{}, info.ModTime().Add(time.Second))
	stats, _, err := engine.ReconcileWatchRootsWithStats(
		t.Context(), nil, true, nil,
	)
	require.NoError(t, err)
	assert.Zero(t, stats.Failed)

	active, err := database.GetSession(t.Context(), "trae:rewrite")
	require.NoError(t, err)
	assert.NotNil(t, active, "last removed member must remain browsable")
	archived, err := database.GetSessionFull(t.Context(), "trae:rewrite")
	require.NoError(t, err)
	assertSourceMissingState(t, archived)
}

func TestProcessFileProviderTraeSameSizeSameMtimeRewriteReparses(t *testing.T) {
	t.Parallel()
	for _, seedCache := range []bool{true, false} {
		t.Run(map[bool]string{true: "skip cache", false: "fresh engine"}[seedCache], func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := filepath.Join(root, "globalStorage", "state.vscdb")
			writeTraeSyncDB(t, path, "initial reply")
			database := dbtest.OpenTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}}, Machine: "devbox"})
			first := engine.processFile(t.Context(), parser.DiscoveredFile{Path: path, Agent: parser.AgentTrae})
			require.NoError(t, first.err)
			require.Len(t, first.results, 1)
			initialHash := first.results[0].Session.File.Hash
			written, _, failed, _ := engine.writer.WriteBatch([]sessionwrite.PendingWrite{{Sess: first.results[0].Session, Msgs: first.results[0].Messages, ForceReplace: first.forceReplace}}, sessionwrite.ModeDefault, false)
			require.Equal(t, 1, written)
			require.Equal(t, 0, failed)
			info, err := os.Stat(path)
			require.NoError(t, err)
			rewriteTraeSyncDB(t, path, "changed reply", info.ModTime())
			if seedCache {
				engine.writer.CacheSkip(first.cacheKey, first.results[0].Session.File.Mtime)
			} else {
				engine = NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}}, Machine: "devbox"})
			}
			second := engine.processFile(t.Context(), parser.DiscoveredFile{Path: path, Agent: parser.AgentTrae})
			require.NoError(t, second.err)
			assert.False(t, second.skip)
			require.Len(t, second.results, 1)
			assert.Equal(t, "changed reply", second.results[0].Messages[1].Content)
			assert.NotEqual(t, initialHash, second.results[0].Session.File.Hash)
		})
	}
}

func TestProcessFileProviderTraeUnchangedSecondSyncDropsStoredVirtualResults(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "globalStorage", "state.vscdb")
	writeTraeSyncDB(t, path, "steady reply")
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}},
		Machine:   "devbox",
	})

	first := engine.processFile(t.Context(), parser.DiscoveredFile{
		Path:  path,
		Agent: parser.AgentTrae,
	})
	require.NoError(t, first.err)
	require.Len(t, first.results, 1)

	written, _, failed, _ := engine.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         first.results[0].Session,
		Msgs:         first.results[0].Messages,
		ForceReplace: first.forceReplace,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	second := engine.processFile(t.Context(), parser.DiscoveredFile{
		Path:  path,
		Agent: parser.AgentTrae,
	})
	require.NoError(t, second.err)
	assert.False(t, second.skip)
	assert.Empty(t, second.results)
}

func TestProcessFileProviderTraeChangedContainerDropsUnchangedSibling(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "globalStorage", "state.vscdb")
	writeTraeSyncDB(t, path, "alpha reply")
	info, err := os.Stat(path)
	require.NoError(t, err)
	setTraeSyncDBSessions(t, path, []any{
		traeSyncSession("rewrite", "alpha reply"),
		traeSyncSession("steady", "steady reply"),
	}, info.ModTime())

	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}},
		Machine:   "devbox",
	})
	first := engine.processFile(t.Context(), parser.DiscoveredFile{
		Path:  path,
		Agent: parser.AgentTrae,
	})
	require.NoError(t, first.err)
	require.Len(t, first.results, 2)

	writes := make([]sessionwrite.PendingWrite, 0, len(first.results))
	for _, result := range first.results {
		writes = append(writes, sessionwrite.PendingWrite{
			Sess:         result.Session,
			Msgs:         result.Messages,
			ForceReplace: first.forceReplace,
		})
	}
	written, _, failed, _ := engine.writer.WriteBatch(writes, sessionwrite.ModeDefault, false)
	require.Equal(t, 2, written)
	require.Equal(t, 0, failed)

	info, err = os.Stat(path)
	require.NoError(t, err)
	setTraeSyncDBSessions(t, path, []any{
		traeSyncSession("rewrite", "bravo reply"),
		traeSyncSession("steady", "steady reply"),
	}, info.ModTime())

	second := engine.processFile(t.Context(), parser.DiscoveredFile{
		Path:  path,
		Agent: parser.AgentTrae,
	})
	require.NoError(t, second.err)
	require.Len(t, second.results, 1)
	assert.Equal(t, "trae:rewrite", second.results[0].Session.ID)
	assert.Equal(t, "bravo reply", second.results[0].Messages[1].Content)
}

func TestProcessFileProviderTraeWALWatcherEventDropsUnchangedSibling(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "globalStorage", "state.vscdb")
	seedTraeSyncWALDB(t, path, []any{
		traeSyncSession("rewrite", "alpha reply"),
		traeSyncSession("steady", "steady reply"),
	})

	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}},
		Machine:   "devbox",
	})
	first := engine.processFile(t.Context(), parser.DiscoveredFile{
		Path:  path,
		Agent: parser.AgentTrae,
	})
	require.NoError(t, first.err)
	require.Len(t, first.results, 2)

	writes := make([]sessionwrite.PendingWrite, 0, len(first.results))
	for _, result := range first.results {
		writes = append(writes, sessionwrite.PendingWrite{
			Sess:         result.Session,
			Msgs:         result.Messages,
			ForceReplace: first.forceReplace,
		})
	}
	written, _, failed, _ := engine.writer.WriteBatch(writes, sessionwrite.ModeDefault, false)
	require.Equal(t, 2, written)
	require.Equal(t, 0, failed)

	info, err := os.Stat(path)
	require.NoError(t, err)
	setTraeSyncDBSessions(t, path, []any{
		traeSyncSession("rewrite", "bravo reply"),
		traeSyncSession("steady", "steady reply"),
	}, info.ModTime())

	classified, err := engine.classifyPaths(
		t.Context(), []string{path + "-wal"},
	)
	require.NoError(t, err)
	require.Len(t, classified, 1)
	assert.Equal(t, path, classified[0].Path)
	assert.Equal(t, parser.AgentTrae, classified[0].Agent)
	assert.False(t, classified[0].ForceParse)

	second := engine.processFile(t.Context(), classified[0])
	require.NoError(t, second.err)
	require.Len(t, second.results, 1)
	assert.Equal(t, "trae:rewrite", second.results[0].Session.ID)
	assert.Equal(t, "bravo reply", second.results[0].Messages[1].Content)
}

func TestProcessFileProviderTraeRemovedWALSidecarDoesNotForceParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "globalStorage", "state.vscdb")
	writeTraeSyncDB(t, path, "steady reply")

	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}},
		Machine:   "devbox",
	})
	first := engine.processFile(t.Context(), parser.DiscoveredFile{
		Path:  path,
		Agent: parser.AgentTrae,
	})
	require.NoError(t, first.err)
	require.Len(t, first.results, 1)

	written, _, failed, _ := engine.writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         first.results[0].Session,
		Msgs:         first.results[0].Messages,
		ForceReplace: first.forceReplace,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	classified, err := engine.classifyPaths(
		t.Context(), []string{path + "-wal"},
	)
	require.NoError(t, err)
	require.Len(t, classified, 1)
	assert.Equal(t, path, classified[0].Path)
	assert.False(t, classified[0].ForceParse)

	engine.SyncPathsContext(t.Context(), []string{path + "-wal"})
	stats := engine.LastSyncStats()
	assert.Equal(t, 0, stats.Synced)
	assert.Equal(t, 0, stats.Failed)
}
