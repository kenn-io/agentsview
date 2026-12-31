package sync

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// Cancel inside the transaction, after SQLite has inserted a message but
// before the writer can commit the file's new size and modification time.
func cancelOnMessage(t *testing.T, database *archivedb.DB, n int, cancel context.CancelFunc) {
	t.Helper()
	conn, err := database.Writer().Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).RegisterUpdateHook(func(op int, schema, table string, _ int64) {
			if op == sqlite3.SQLITE_INSERT && schema == "main" && table == "messages" {
				n--
				if n == 0 {
					cancel()
				}
			}
		})
		return nil
	}))
}

func pendingBatchResults(root string, ids []string) <-chan FileResult {
	results := make(chan FileResult, len(ids))
	for _, id := range ids {
		path := filepath.Join(root, id+".jsonl")
		results <- FileResult{
			agent: parser.AgentZencoder, Path: path, machine: "local",
			CacheAfterWrite: true, Mtime: 1,
			Results: []parser.ParseResult{{
				Session: parser.ParsedSession{
					ID: id, Project: "project", Machine: "local", Agent: parser.AgentZencoder,
					File: parser.FileInfo{Path: path, Size: 1, Mtime: 1},
				},
				Messages: []parser.ParsedMessage{{Role: "user", Content: id}},
			}},
		}
	}
	close(results)
	return results
}

func TestCancelPendingBatch(t *testing.T) {
	t.Parallel()
	for name, mode := range map[string]sessionwrite.Mode{"default": sessionwrite.ModeDefault, "batched": sessionwrite.ModeBatched} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			database := openTestDB(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			root := t.TempDir()
			ids := []string{"first", "second"}
			cfg := EngineConfig{Machine: "local"}
			if mode == sessionwrite.ModeDefault {
				cfg.ArchiveSessionPolicy = func(_ context.Context, s *db.Session, _ string) (bool, error) {
					if s.ID == "second" && ctx.Err() == nil {
						first, err := database.GetSession(t.Context(), "first")
						require.NoError(t, err)
						require.NotNil(t, first)
						cancel()
					}
					return true, nil
				}
			}
			engine := NewEngine(t.Context(), database, cfg)
			defer engine.Close()
			run := func(ctx context.Context) {
				results := pendingBatchResults(root, ids)
				tracker := newReconciliationBaselineTracker()
				ctx = context.WithValue(ctx, reconciliationBaselineContextKey{}, tracker)
				stats := engine.collectAndBatchWithOptions(ctx, results, len(ids), len(ids), nil, mode, collectAndBatchOptions{})
				if ctx.Err() != nil {
					assert.True(t, stats.Aborted)
					assert.Zero(t, stats.Failed)
					assert.NotContains(t, tracker.cacheWrites, filepath.Join(root, "second.jsonl"))
				} else {
					assert.Contains(t, tracker.cacheWrites, filepath.Join(root, "second.jsonl"))
				}
			}
			if mode == sessionwrite.ModeBatched {
				cancelOnMessage(t, database, 2, cancel)
			}
			run(ctx)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			for _, id := range ids {
				stored, err := database.GetSession(t.Context(), id)
				require.NoError(t, err)
				assert.Equal(t, mode == sessionwrite.ModeDefault && id == "first", stored != nil, id)
			}
			run(t.Context())
			for _, id := range ids {
				stored, err := database.GetSession(t.Context(), id)
				require.NoError(t, err)
				assert.NotNil(t, stored, id)
			}
		})
	}
}

func TestCancelChangedCodexSave(t *testing.T) {
	t.Parallel()
	for name, threshold := range map[string]int64{"collecting": 0, "staged": 1} {
		for point, n := range map[string]int{"late": 3, "single": 2} {
			t.Run(name+"/"+point, func(t *testing.T) {
				t.Parallel()
				const id = "019eb791-cf7d-75c1-8439-9ed74c122b13"
				const ts = "2024-01-01T10:00:00Z"
				meta := testjsonl.CodexSessionMetaJSON(id, "/project", "codex_cli_rs", ts)
				root := syncfixture.WriteCodexTranscriptRoot(t, id, testjsonl.JoinJSONL(meta, testjsonl.CodexMsgJSON("user", "old", ts)))
				database := openTestDB(t)
				run := func(ctx context.Context, single bool) {
					engine := NewEngine(t.Context(), database, EngineConfig{
						AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
						Machine:   "local", StagedCodexParseMinBytes: threshold,
					})
					defer engine.Close()
					if single {
						require.ErrorIs(t, engine.SyncSingleSessionContext(ctx, "codex:"+id), context.Canceled)
						return
					}
					stats := engine.SyncAll(ctx, nil)
					if ctx.Err() == nil {
						assert.Zero(t, stats.Failed)
					}
				}
				run(t.Context(), false)
				messages := func() []string {
					rows, err := database.GetAllMessages(t.Context(), "codex:"+id)
					require.NoError(t, err)
					var contents []string
					for _, row := range rows {
						contents = append(contents, row.Content)
					}
					return contents
				}
				require.Equal(t, []string{"old"}, messages())
				path := filepath.Join(root, "2024", "01", "01", "rollout-2024-01-01T10-00-00-"+id+".jsonl")
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(meta,
					testjsonl.CodexMsgJSON("user", "changed", ts),
					testjsonl.CodexMsgJSON("assistant", "answer", ts),
					testjsonl.CodexMsgJSON("user", "follow-up", ts),
					testjsonl.CodexMsgJSON("assistant", "done", ts),
				)), 0o600))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				cancelOnMessage(t, database, n, cancel)
				run(ctx, point == "single")
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				assert.Equal(t, []string{"old"}, messages())
				run(t.Context(), false)
				assert.Equal(t, []string{"changed", "answer", "follow-up", "done"}, messages())
			})
		}
	}
}

func TestStagedCodexSkipCachesTrashedSession(t *testing.T) {
	t.Parallel()
	const id = "019eb791-cf7d-75c1-8439-9ed74c122b13"
	root := syncfixture.WriteCodexParityRoot(t, id)
	database := openTestDB(t)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "codex:" + id, Project: "project", Machine: "local", Agent: "codex"}))
	require.NoError(t, database.SoftDeleteSession(t.Context(), "codex:"+id))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
		Machine:   "local", StagedCodexParseMinBytes: 1,
	})
	defer engine.Close()
	stats := engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	path := filepath.Join(root, "2024", "01", "01", "rollout-2024-01-01T10-00-00-"+id+".jsonl")
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, info.ModTime().UnixNano(), engine.SnapshotSkipCache()[path])
}

func TestCancelDBBackedSave(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	syncfixture.WriteForgeDB(t, root)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentForge: {root}},
		Machine:   "local",
	})
	defer engine.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancelOnMessage(t, database, 1, cancel)
	var stats SyncStats
	aborted := engine.syncProviderDBBackedAgent(ctx, parser.AgentForge, "forge", sessionwrite.ModeDefault, false, nil, &stats, func(int, int) {}, nil)
	require.True(t, aborted)
	// Discovery also receives the stop from its visit callback. The interrupted
	// write must not add a session failure to any provider failures.
	assert.Equal(t, stats.providerFailures, stats.Failed)
	assert.Zero(t, stats.Synced)
	stored, err := database.GetSession(t.Context(), "forge:conv-001")
	require.NoError(t, err)
	assert.Nil(t, stored)

	engine.SyncAll(t.Context(), nil)
	stored, err = database.GetSession(t.Context(), "forge:conv-001")
	require.NoError(t, err)
	require.NotNil(t, stored)
}

func TestCancelAtCommitKeepsSourceUncached(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn, err := database.Writer().Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		c := raw.(*sqlite3.SQLiteConn)
		inserted := false
		c.RegisterUpdateHook(func(op int, _, table string, _ int64) {
			inserted = inserted || (op == sqlite3.SQLITE_INSERT && table == "messages")
		})
		c.RegisterCommitHook(func() int {
			if inserted {
				cancel()
			}
			return 0
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	defer engine.Close()
	results := pendingBatchResults(root, []string{"one"})
	stats := engine.collectAndBatchWithOptions(ctx, results, 1, 1, nil, sessionwrite.ModeDefault, collectAndBatchOptions{})
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Equal(t, 1, stats.Synced)
	assert.Equal(t, 1, stats.Failed, "the source baseline did not commit")
	assert.NotContains(t, engine.SnapshotSkipCache(), filepath.Join(root, "one.jsonl"))
}
