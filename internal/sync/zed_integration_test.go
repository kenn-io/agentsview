package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbpkg "go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestSyncSingleSessionZedUsesVirtualSourcePath(t *testing.T) {
	t.Parallel()
	zedDir := t.TempDir()
	dbPath := filepath.Join(zedDir, "threads", "threads.db")
	createZedThreadsDB(t, dbPath, []zedThreadFixture{
		{
			id:        "exists",
			summary:   "Existing thread",
			updatedAt: "2026-06-09T02:30:00Z",
			dataType:  "json",
			data:      []byte(`{"messages":[{"User":{"content":[{"Text":"hello"}]}}]}`),
		},
		{
			id:        "other",
			summary:   "Other thread",
			updatedAt: "2026-06-09T02:31:00Z",
			dataType:  "json",
			data:      []byte(`{"messages":[{"User":{"content":[{"Text":"skip"}]}}]}`),
		},
	})

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentZed: {zedDir},
		},
		Machine: "local",
	})

	source := engine.FindSourceFile(t.Context(), "zed:exists")
	assert.Equal(t, dbPath+"#exists", source)
	require.NoError(t, engine.SyncSingleSession("zed:exists"))

	exists, err := database.GetSession(t.Context(), "zed:exists")
	require.NoError(t, err)
	require.NotNil(t, exists)
	assert.Equal(t, 1, exists.MessageCount)
	filePath := database.GetSessionFilePath(t.Context(), "zed:exists")
	assert.Equal(t, dbPath+"#exists", filePath)

	other, err := database.GetSession(t.Context(), "zed:other")
	require.NoError(t, err)
	assert.Nil(t, other)
}

func TestSyncAllZedLegacySchemaPreservesOtherProviders(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	zedDir := filepath.Join(root, "zed")
	dbPath := filepath.Join(zedDir, "threads", "threads.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	artifact, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "zed-legacy-threads.sql"))
	require.NoError(t, err)
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), string(artifact))
	require.NoError(t, err)
	require.NoError(t, db.Close())
	provider, ok := parser.NewProvider(parser.AgentZed, parser.ProviderConfig{
		Roots: []string{zedDir}, Machine: "local",
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	parsed, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	assert.True(t, parsed.ResultSetComplete)
	assert.Equal(t, parser.SkipNoSession, parsed.SkipReason)
	assert.Empty(t, parsed.Results)

	aiderDir := filepath.Join(root, "aider", "repo")
	require.NoError(t, os.MkdirAll(aiderDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(aiderDir, parser.AiderHistoryFileName()),
		[]byte("# aider chat started at 2026-06-09 14:01:00\n#### prompt  \nanswer\n"), 0o644))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentZed: {zedDir}, parser.AgentAider: {filepath.Join(root, "aider")},
		},
		Machine: "local",
	})
	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Synced)
	zed, err := database.GetSession(t.Context(), "zed:legacy")
	require.NoError(t, err)
	assert.Nil(t, zed)
	page, err := database.ListSessions(t.Context(), dbpkg.SessionFilter{Agent: string(parser.AgentAider), Limit: 10})
	require.NoError(t, err)
	assert.Len(t, page.Sessions, 1)
}

func TestSyncSingleSessionZedForceRewritesUnchangedSession(t *testing.T) {
	t.Parallel()
	zedDir := t.TempDir()
	dbPath := filepath.Join(zedDir, "threads", "threads.db")
	createZedThreadsDB(t, dbPath, []zedThreadFixture{{
		id:        "exists",
		summary:   "Existing thread",
		updatedAt: "2026-06-09T02:30:00Z",
		dataType:  "json",
		data:      []byte(`{"messages":[{"User":{"content":[{"Text":"hello"}]}}]}`),
	}})

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentZed: {zedDir},
		},
		Machine: "local",
	})
	require.NoError(t, engine.SyncSingleSession("zed:exists"))
	sess, err := database.GetSession(t.Context(), "zed:exists")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Equal(t, 1, sess.MessageCount)

	sess.MessageCount = 0
	require.NoError(t, database.UpsertSession(t.Context(), *sess))

	require.NoError(t, engine.SyncSingleSession("zed:exists"))

	sess, err = database.GetSession(t.Context(), "zed:exists")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, 1, sess.MessageCount)
	assert.Equal(t, dbPath+"#exists", database.GetSessionFilePath(t.Context(), "zed:exists"))
}

func TestSyncPathsZedDeletedPhysicalDBPreservesSessions(t *testing.T) {
	t.Parallel()
	zedDir := t.TempDir()
	dbPath := filepath.Join(zedDir, "threads", "threads.db")
	createZedThreadsDB(t, dbPath, []zedThreadFixture{{
		id:        "exists",
		summary:   "Existing thread",
		updatedAt: "2026-06-09T02:30:00Z",
		dataType:  "json",
		data:      []byte(`{"messages":[{"User":{"content":[{"Text":"hello"}]}}]}`),
	}})

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentZed: {zedDir},
		},
		Machine: "local",
	})
	stats := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced)
	require.NoError(t, os.Remove(dbPath))

	engine.SyncPaths([]string{dbPath})

	// The SQLite store is a persistent archive: removing the backing DB file
	// must not delete the already-synced session.
	sess, err := database.GetSession(t.Context(), "zed:exists")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "zed:exists", sess.ID)
}

func TestReconcileWatchRootsZedDeletedPhysicalDBPreservesSessions(t *testing.T) {
	t.Parallel()
	zedDir := t.TempDir()
	dbPath := filepath.Join(zedDir, "threads", "threads.db")
	createZedThreadsDB(t, dbPath, []zedThreadFixture{{
		id:        "archived-thread",
		summary:   "Archived thread",
		updatedAt: "2026-06-09T02:30:00Z",
		dataType:  "json",
		data:      []byte(`{"messages":[{"User":{"content":[{"Text":"hello"}]}}]}`),
	}})
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentZed: {zedDir},
		},
		Machine: "local",
	})
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, os.Remove(dbPath))

	require.NoError(t, engine.ReconcileWatchRoots(
		t.Context(), []string{zedDir}, false,
	))

	sess, err := database.GetSession(t.Context(), "zed:archived-thread")
	require.NoError(t, err)
	assert.NotNil(t, sess,
		"reconciliation must preserve an archived Zed member when threads.db vanishes")
}

func TestReconcileWatchRootsZedDeletedMemberTombstonesSession(t *testing.T) {
	t.Parallel()
	zedDir := t.TempDir()
	dbPath := filepath.Join(zedDir, "threads", "threads.db")
	createZedThreadsDB(t, dbPath, []zedThreadFixture{
		{
			id: "deleted-thread", summary: "Deleted thread",
			updatedAt: "2026-06-09T02:30:00Z", dataType: "json",
			data: []byte(`{"messages":[{"User":{"content":[{"Text":"gone"}]}}]}`),
		},
		{
			id: "surviving-thread", summary: "Surviving thread",
			updatedAt: "2026-06-09T02:31:00Z", dataType: "json",
			data: []byte(`{"messages":[{"User":{"content":[{"Text":"kept"}]}}]}`),
		},
	})
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentZed: {zedDir}},
		Machine:   "local",
	})
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	beforeDelete, err := database.GetSessionFull(t.Context(), "zed:deleted-thread")
	require.NoError(t, err)
	require.NotNil(t, beforeDelete)

	deleteZedThread(t, dbPath, "deleted-thread")

	require.NoError(t, engine.ReconcileWatchRoots(
		t.Context(), []string{zedDir}, false,
	))

	deleted, err := database.GetSession(t.Context(), "zed:deleted-thread")
	require.NoError(t, err)
	assert.NotNil(t, deleted,
		"a missing source must leave the archived session browsable")
	archived, err := database.GetSessionFull(t.Context(), "zed:deleted-thread")
	require.NoError(t, err)
	assertSourceMissingState(t, archived)
	assert.Equal(t, beforeDelete.MessageCount, archived.MessageCount,
		"source loss must retain the archived transcript")
	surviving, err := database.GetSession(t.Context(), "zed:surviving-thread")
	require.NoError(t, err)
	assert.NotNil(t, surviving)
}

func TestSyncSingleSessionZedMissingThreadReturnsNotFound(t *testing.T) {
	t.Parallel()
	zedDir := t.TempDir()
	createZedThreadsDB(t, filepath.Join(zedDir, "threads", "threads.db"), []zedThreadFixture{{
		id:        "exists",
		summary:   "Existing thread",
		updatedAt: "2026-06-09T02:30:00Z",
		dataType:  "json",
		data:      []byte(`{"messages":[]}`),
	}})

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentZed: {zedDir},
		},
		Machine: "local",
	})

	assert.Empty(t, engine.FindSourceFile(t.Context(), "zed:missing"))
	err := engine.SyncSingleSession("zed:missing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

type zedThreadFixture struct {
	id        string
	summary   string
	updatedAt string
	dataType  string
	data      []byte
}

const zedThreadsTestSchema = `CREATE TABLE threads (
	id TEXT PRIMARY KEY,
	summary TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	data_type TEXT NOT NULL,
	data BLOB NOT NULL,
	parent_id TEXT,
	folder_paths TEXT,
	folder_paths_order TEXT,
	created_at TEXT
)`

func createZedThreadsDB(
	t *testing.T,
	dbPath string,
	threads []zedThreadFixture,
) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	copySQLiteSchemaTemplate(
		t, dbPath, "zed threads", &zedSchemaOnce,
		&zedSchemaBytes, &errZedSchema,
		zedThreadsTestSchema,
	)

	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()

	for _, thread := range threads {
		_, err = db.ExecContext(t.Context(), `INSERT INTO threads (
			id, summary, updated_at, data_type, data,
			parent_id, folder_paths, created_at
		) VALUES (?, ?, ?, ?, ?, NULL, '', '')`,
			thread.id,
			thread.summary,
			thread.updatedAt,
			thread.dataType,
			thread.data,
		)
		require.NoError(t, err)
	}
}

func deleteZedThread(t *testing.T, path, id string) {
	t.Helper()
	zedDB, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = zedDB.ExecContext(t.Context(), "DELETE FROM threads WHERE id = ?", id)
	require.NoError(t, err)
	require.NoError(t, zedDB.Close())
}

func zedTestThread(id string) zedThreadFixture {
	return zedThreadFixture{
		id: id, summary: id, updatedAt: "2026-06-09T02:30:00Z",
		dataType: "json", data: []byte(`{"messages":[{"User":{"content":[{"Text":"hello"}]}}]}`),
	}
}

func TestZedEmptyDBPreservesSessions(t *testing.T) {
	t.Parallel()
	testEmptyDBPreservesSessions(t, func(t *testing.T) emptyDBFixture {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "threads", "threads.db")
		createZedThreadsDB(t, path, []zedThreadFixture{zedTestThread("first"), zedTestThread("last")})
		liveDir := t.TempDir()
		createZedThreadsDB(t, filepath.Join(liveDir, "threads", "threads.db"), []zedThreadFixture{zedTestThread("live")})
		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentZed: {dir, liveDir}},
			Machine:   "local",
		})
		return emptyDBFixture{
			engine: engine, database: database, path: path,
			first: "zed:first", last: "zed:last", live: "zed:live", messages: 1,
			removeFirst: func() { deleteZedThread(t, path, "first") },
			removeLast:  func() { deleteZedThread(t, path, "last") },
			recreate:    func() { createZedThreadsDB(t, path, nil) },
		}
	})
}

func TestZedResyncAbortsWhenOnlyDBIsEmpty(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "threads", "threads.db")
	createZedThreadsDB(t, path, []zedThreadFixture{zedTestThread("first"), zedTestThread("last")})
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentZed: {dir}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	deleteZedThread(t, path, "first")
	deleteZedThread(t, path, "last")

	require.True(t, engine.ResyncAll(t.Context(), nil).Aborted)
	assertSessionMessageCount(t, database, "zed:first", 1)
	assertSessionMessageCount(t, database, "zed:last", 1)
	page, err := database.Search(t.Context(), dbpkg.SearchFilter{Query: "hello"})
	require.NoError(t, err)
	require.Len(t, page.Results, 2)
	assert.ElementsMatch(t, []string{"zed:first", "zed:last"}, []string{page.Results[0].SessionID, page.Results[1].SessionID})
}
