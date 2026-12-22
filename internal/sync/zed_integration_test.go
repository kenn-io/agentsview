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

	zedDB, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = zedDB.ExecContext(t.Context(), "DELETE FROM threads WHERE id = ?", "deleted-thread")
	require.NoError(t, err)
	require.NoError(t, zedDB.Close())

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

func TestResyncAllDisabledZedStillAbortsOnMissingClaudeFiles(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	claudeDir := t.TempDir()
	claudePath := filepath.Join(claudeDir, "project", "missing.jsonl")
	zedPath := filepath.Join(t.TempDir(), "threads", "threads.db#archived")
	// Counting the disabled Zed thread twice would hide the missing Claude file.
	for _, session := range []dbpkg.Session{
		{ID: "zed:archived", Agent: string(parser.AgentZed), Machine: "local", Project: "project", FilePath: &zedPath},
		{ID: "missing", Agent: string(parser.AgentClaude), Machine: "local", Project: "project", FilePath: &claudePath},
	} {
		session.MessageCount = 1
		require.NoError(t, database.UpsertSession(t.Context(), session))
	}
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs:      map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
		DisabledAgents: []parser.AgentType{parser.AgentZed},
		Machine:        "local",
	})
	t.Cleanup(engine.Close)
	require.True(t, engine.ResyncAll(t.Context(), nil).Aborted)
}

func TestZedEmptyDBPreservesSessions(t *testing.T) {
	t.Parallel()
	thread := func(id string) zedThreadFixture {
		return zedThreadFixture{
			id: id, summary: id, updatedAt: "2026-06-09T02:30:00Z",
			dataType: "json", data: []byte(`{"messages":[{"User":{"content":[{"Text":"hello"}]}}]}`),
		}
	}
	for _, reset := range []string{"cleared", "recreated", "removed"} {
		for _, method := range []string{"SyncAll", "SyncPaths", "ResyncAll"} {
			t.Run(reset+"/"+method, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				path := filepath.Join(dir, "threads", "threads.db")
				createZedThreadsDB(t, path, []zedThreadFixture{thread("first"), thread("last")})
				database := dbtest.OpenTestDB(t)
				engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentZed: {dir}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)

				switch reset {
				case "removed":
					require.NoError(t, os.Remove(path))
				case "recreated":
					require.NoError(t, os.Remove(path))
					createZedThreadsDB(t, path, nil)
				case "cleared":
					zedDB, err := sql.Open("sqlite3", path)
					require.NoError(t, err)
					_, err = zedDB.ExecContext(t.Context(), "DELETE FROM threads")
					require.NoError(t, zedDB.Close())
					require.NoError(t, err)
				}
				switch method {
				case "SyncAll":
					require.False(t, engine.SyncAll(t.Context(), nil).Aborted)
				case "SyncPaths":
					engine.SyncPaths([]string{path})
				case "ResyncAll":
					require.False(t, engine.ResyncAll(t.Context(), nil).Aborted)
				}

				want := []string{"zed:first", "zed:last"}
				for _, id := range want {
					assertSessionMessageCount(t, database, id, 1)
					messages, err := database.GetMessages(t.Context(), id, 0, 1, true)
					require.NoError(t, err)
					require.Len(t, messages, 1)
					assert.Equal(t, "hello", messages[0].Content)
				}
				page, err := database.Search(t.Context(), dbpkg.SearchFilter{Query: "hello"})
				require.NoError(t, err)
				var ids []string
				for _, result := range page.Results {
					ids = append(ids, result.SessionID)
				}
				assert.ElementsMatch(t, want, ids)
			})
		}
	}
}

func TestZedMentionUpgrade(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "threads", "threads.db")
	createZedThreadsDB(t, path, []zedThreadFixture{{
		id: "mention", summary: "Review", updatedAt: "2026-06-09T02:30:00Z", dataType: "json",
		data: []byte(`{"messages":[{"User":{"content":[{"Mention":{"uri":{"File":{"abs_path":"/src/auth.go"}},"content":"private body"}}]}}]}`),
	}})
	require.Contains(t, dbpkg.ScopedDataVersionProviders(243, 244), parser.AgentZed)
	archive := filepath.Join(t.TempDir(), "archive.db")
	database, err := dbpkg.OpenIsolated(ctx, archive)
	require.NoError(t, err)
	cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentZed: {root}}, Machine: "local"}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	engine.Close()
	// Preserve the source fingerprint while restoring the old empty prompt.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE messages SET content='', content_length=0; UPDATE sessions SET first_message='', data_version=243; PRAGMA user_version=243`)
		return err
	}))
	require.NoError(t, database.Close())
	reopened, err := dbpkg.OpenIsolated(ctx, archive)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	upgraded := sync.NewEngine(ctx, reopened, cfg)
	t.Cleanup(upgraded.Close)
	require.Equal(t, 1, upgraded.SyncAll(ctx, nil).Synced)
	session, err := reopened.GetSession(ctx, "zed:mention")
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NotNil(t, session.FirstMessage)
	assert.Equal(t, "@auth.go", *session.FirstMessage)
	messages, err := reopened.GetAllMessages(ctx, "zed:mention")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "@auth.go", messages[0].Content)
	assert.Equal(t, path+"#mention", reopened.GetSessionFilePath(ctx, "zed:mention"))
	page, err := reopened.Search(ctx, dbpkg.SearchFilter{Query: `"auth.go"`})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.Equal(t, "zed:mention", page.Results[0].SessionID)
}
