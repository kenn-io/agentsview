package sync_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/copilot"
	agentsync "go.kenn.io/agentsview/internal/sync"
)

func TestCopilotStoreChangesPassIncrementalCutoff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sessionPath, journal, change string
		wantOutput                         int
	}{
		{"flat database", "session-state/usage.jsonl", "DELETE", "write", 11},
		{"directory WAL", "session-state/usage/events.jsonl", "WAL", "write", 11},
		{"deleted store", "session-state/usage.jsonl", "DELETE", "delete", 3},
		{"older replacement", "session-state/usage/events.jsonl", "DELETE", "replace", 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := filepath.Join(root, tc.sessionPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(`{"type":"session.start","timestamp":"2026-09-08T12:00:00Z","data":{"sessionId":"usage"}}
{"type":"assistant.message","timestamp":"2026-09-08T12:00:01Z","data":{"content":"Hello","model":"gpt-5.4","outputTokens":3}}
`), 0o644))
			old := time.Now().Add(-2 * time.Hour)
			require.NoError(t, os.Chtimes(path, old, old))
			storePath := filepath.Join(root, "session-store.db")
			store, err := sql.Open("sqlite3", storePath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=`+tc.journal+`;
CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY, session_id TEXT,
model TEXT,input_tokens INTEGER,output_tokens INTEGER,cache_read_tokens INTEGER,
cache_write_tokens INTEGER,reasoning_tokens INTEGER,created_at TEXT);
INSERT INTO assistant_usage_events VALUES(1,'usage','gpt-5.4',100,7,0,0,0,'2026-09-08T12:00:02Z');`)
			require.NoError(t, err)
			archive := dbtest.OpenTestDB(t)
			engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}, Machine: "local",
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			before, err := archive.GetSession(t.Context(), "copilot:usage")
			require.NoError(t, err)
			require.NotNil(t, before)
			require.NoError(t, os.Chtimes(storePath, old, old))
			if tc.journal == "WAL" {
				require.NoError(t, os.Chtimes(storePath+"-wal", old, old))
			}

			if tc.change == "delete" {
				require.NoError(t, store.Close())
				require.NoError(t, os.Remove(storePath))
			} else {
				_, err = store.ExecContext(t.Context(), `UPDATE assistant_usage_events SET output_tokens=11 WHERE id=1`)
				require.NoError(t, err)
				if tc.change == "replace" {
					require.NoError(t, store.Close())
					data, err := os.ReadFile(storePath)
					require.NoError(t, err)
					replacement := filepath.Join(t.TempDir(), "session-store.db")
					require.NoError(t, os.WriteFile(replacement, data, 0o644))
					require.NoError(t, os.Chtimes(replacement, old, old))
					require.NoError(t, os.Rename(replacement, storePath))
				}
			}
			stats := engine.SyncAllSince(t.Context(), old.Add(time.Hour), nil)
			assert.Equal(t, 1, stats.Synced, "a store-only change must survive the transcript cutoff")
			usage, err := archive.GetSessionUsage(t.Context(), "copilot:usage", true)
			require.NoError(t, err)
			require.NotNil(t, usage)
			assert.Equal(t, tc.wantOutput, usage.TotalOutputTokens)
			after, err := archive.GetSession(t.Context(), "copilot:usage")
			require.NoError(t, err)
			require.NotNil(t, after)
			assert.Equal(t, before.FileMtime, after.FileMtime)
			assert.Equal(t, before.EndedAt, after.EndedAt)
		})
	}
}

func TestCopilotStoreStatErrorsSurviveIncrementalCutoff(t *testing.T) {
	t.Parallel()
	for _, suffix := range []string{"", "-wal"} {
		t.Run("session-store.db"+suffix, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := filepath.Join(root, "session-state", "stat-error.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(`{"type":"session.start","timestamp":"2026-09-08T12:00:00Z","data":{"sessionId":"stat-error"}}
{"type":"assistant.message","timestamp":"2026-09-08T12:00:01Z","data":{"content":"Hello","model":"gpt-5.4","outputTokens":3}}
`), 0o644))
			storePath := filepath.Join(root, "session-store.db")
			store, err := sql.Open("sqlite3", storePath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			_, err = store.ExecContext(t.Context(), `CREATE TABLE sessions(id TEXT PRIMARY KEY)`)
			require.NoError(t, err)
			require.NoError(t, store.Close())
			archive := dbtest.OpenTestDB(t)
			engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}, Machine: "local",
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			if suffix == "" {
				require.NoError(t, os.Remove(storePath))
			}
			badPath := storePath + suffix
			if err := os.Symlink(filepath.Base(badPath), badPath); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			// All timestamps, including parent mtime and ctime, predate this
			// cutoff. Only the stat error may retain the source for verification.
			stats := engine.SyncAllSince(t.Context(), time.Now().Add(time.Hour), nil)
			assert.Equal(t, 1, stats.Failed, "an unreadable store must report an error instead of being filtered out")
		})
	}
}

func TestCopilotStoreReadFailurePreservesUsageAndRetries(t *testing.T) {
	t.Cleanup(parser.SetLiveStoreBusyTimeoutForTest(20))
	root := t.TempDir()
	path := filepath.Join(root, "session-state", "locked.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(`{"type":"session.start","timestamp":"2026-09-08T12:00:00Z","data":{"sessionId":"locked"}}
{"type":"assistant.message","timestamp":"2026-09-08T12:00:01Z","data":{"content":"Hello","model":"gpt-5.4","outputTokens":3}}
`), 0o644))
	storePath := filepath.Join(root, "session-store.db")
	store, err := sql.Open("sqlite3", storePath)
	require.NoError(t, err)
	store.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=DELETE;
CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY, session_id TEXT,
model TEXT,input_tokens INTEGER,output_tokens INTEGER,cache_read_tokens INTEGER,
cache_write_tokens INTEGER,reasoning_tokens INTEGER,created_at TEXT);
INSERT INTO assistant_usage_events VALUES(1,'locked','gpt-5.4',100,7,0,0,0,'2026-09-08T12:00:02Z');`)
	require.NoError(t, err)
	archive := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	_, err = store.ExecContext(t.Context(), `UPDATE assistant_usage_events SET output_tokens=11 WHERE id=1;
BEGIN EXCLUSIVE`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = store.ExecContext(context.WithoutCancel(t.Context()), "ROLLBACK") })

	require.Error(t, engine.SyncPathsContext(t.Context(), []string{storePath}))
	usage, err := archive.GetSessionUsage(t.Context(), "copilot:locked", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 7, usage.TotalOutputTokens, "a failed read must preserve the stored usage")
	_, err = store.ExecContext(t.Context(), "ROLLBACK")
	require.NoError(t, err)

	// Releasing the lock changes no store bytes or fingerprint. A retry must
	// still import the row instead of treating the failed read as current.
	assert.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	usage, err = archive.GetSessionUsage(t.Context(), "copilot:locked", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 11, usage.TotalOutputTokens)
}

func TestCopilotStoreGapAndRecoveryDoNotDoubleCount(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "session-state", "gap", "events.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(`{"type":"session.start","timestamp":"2026-09-08T12:00:00Z","data":{"sessionId":"gap"}}
{"type":"assistant.message","timestamp":"2026-09-08T12:00:01Z","data":{"content":"First","model":"gpt-5.4","outputTokens":3}}
{"type":"assistant.message","timestamp":"2026-09-08T12:00:02Z","data":{"content":"Later","model":"gpt-5.4","outputTokens":7}}
`), 0o644))
	storePath := filepath.Join(root, "session-store.db")
	store, err := sql.Open("sqlite3", storePath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
CREATE TABLE sessions(id TEXT PRIMARY KEY);
INSERT INTO sessions VALUES('gap');
CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY AUTOINCREMENT,
session_id TEXT,model TEXT,input_tokens INTEGER,output_tokens INTEGER,
cache_read_tokens INTEGER,cache_write_tokens INTEGER,reasoning_tokens INTEGER,created_at TEXT);
CREATE INDEX idx_assistant_usage_events_session ON assistant_usage_events(session_id,id);
INSERT INTO assistant_usage_events VALUES(1,'gap','gpt-5.4',100,7,0,0,0,'2026-09-08T12:00:03Z');`)
	require.NoError(t, err)
	archive := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	usage, err := archive.GetSessionUsage(t.Context(), "copilot:gap", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 10, usage.TotalOutputTokens)
	require.Len(t, usage.Breakdown, 2)
	total := 0
	for _, entry := range usage.Breakdown {
		total += entry.OutputTokens
	}
	assert.Equal(t, 10, total, "usage reports include the remainder exactly once")
	_, err = store.ExecContext(t.Context(), `INSERT INTO assistant_usage_events VALUES(2,'gap','gpt-5.4',100,3,0,0,0,'2026-09-08T12:00:01Z')`)
	require.NoError(t, err)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{storePath + "-wal"}))
	usage, err = archive.GetSessionUsage(t.Context(), "copilot:gap", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 10, usage.TotalOutputTokens)
	require.Len(t, usage.Breakdown, 2)
	for _, entry := range usage.Breakdown {
		assert.Equal(t, "session-store", entry.Source)
	}
}

func TestCopilotStoreUpdateOnlySyncsChangedSession(t *testing.T) {
	for _, count := range []int{8, 80} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			root := t.TempDir()
			storePath := filepath.Join(root, "session-store.db")
			store, err := sql.Open("sqlite3", storePath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
CREATE TABLE sessions (id TEXT PRIMARY KEY);
CREATE TABLE assistant_usage_events (
id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT, model TEXT,
input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER,
cache_write_tokens INTEGER, reasoning_tokens INTEGER, created_at TEXT);
CREATE INDEX idx_assistant_usage_events_session ON assistant_usage_events(session_id,id);`)
			require.NoError(t, err)
			tx, err := store.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			for i := range count {
				id := fmt.Sprintf("session-%04d", i)
				_, err = tx.ExecContext(t.Context(), `INSERT INTO sessions VALUES (?);
INSERT INTO assistant_usage_events(session_id,model,input_tokens,output_tokens,created_at)
VALUES (?,'gpt-5.4',100,3,'2026-09-04T17:00:02Z')`, id, id)
				require.NoError(t, err)
				path := filepath.Join(root, "session-state", id, "events.jsonl")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				transcript := fmt.Sprintf(`{"type":"session.start","timestamp":"2026-09-04T17:00:00Z","data":{"sessionId":%q}}
{"type":"user.message","timestamp":"2026-09-04T17:00:01Z","data":{"content":"Question"}}
{"type":"assistant.message","timestamp":"2026-09-04T17:00:02Z","data":{"content":"Answer","outputTokens":3}}
`, id)
				require.NoError(t, os.WriteFile(path, []byte(transcript), 0o644))
			}
			require.NoError(t, tx.Commit())
			archive := dbtest.OpenTestDB(t)
			cfg := agentsync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}, Machine: "local"}
			engine := agentsync.NewEngine(t.Context(), archive, cfg)
			t.Cleanup(engine.Close)
			require.Equal(t, count, engine.SyncAll(t.Context(), nil).Synced)
			_, err = store.ExecContext(t.Context(), `INSERT INTO assistant_usage_events(session_id,model,input_tokens,output_tokens,created_at)
VALUES ('session-0000','gpt-5.4',100,7,'2026-09-04T17:00:03Z')`)
			require.NoError(t, err)
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{storePath + "-wal"}))
			stats := engine.LastSyncStats()
			assert.Equal(t, 1, stats.Synced)
			assert.Equal(t, count-1, stats.Skipped)
			usage, err := archive.GetUsageEvents(t.Context(), "copilot:session-0000")
			require.NoError(t, err)
			require.Len(t, usage, 2)
			assert.Equal(t, 3, usage[0].OutputTokens)
			assert.Equal(t, 7, usage[1].OutputTokens)
			other, err := archive.GetUsageEvents(t.Context(), "copilot:session-0001")
			require.NoError(t, err)
			require.Len(t, other, 1)
			assert.Equal(t, 3, other[0].OutputTokens)

			// Rebuilding the transient producer cache must still honor archive fingerprints.
			engine.Close()
			restarted := agentsync.NewEngine(t.Context(), archive, cfg)
			t.Cleanup(restarted.Close)
			bytesBefore := copilot.CopilotTranscriptBytesRead()
			stats = restarted.SyncAll(t.Context(), nil)
			assert.Zero(t, copilot.CopilotTranscriptBytesRead()-bytesBefore, "cold engines reuse verified transcript fingerprints")
			assert.Zero(t, stats.Synced)
			assert.Equal(t, count, stats.Skipped)

			_, err = store.ExecContext(t.Context(), `DELETE FROM assistant_usage_events WHERE id=(SELECT MAX(id) FROM assistant_usage_events)`)
			require.NoError(t, err)
			require.NoError(t, restarted.SyncPathsContext(t.Context(), []string{storePath + "-wal"}))
			assert.Equal(t, 1, restarted.LastSyncStats().Synced)
			usage, err = archive.GetUsageEvents(t.Context(), "copilot:session-0000")
			require.NoError(t, err)
			require.Len(t, usage, 1)
			assert.Equal(t, 3, usage[0].OutputTokens)

			missing := filepath.Join(root, "session-state", "session-0001", "events.jsonl")
			require.NoError(t, os.Remove(missing))
			require.NoError(t, restarted.ReconcileWatchRoots(t.Context(), []string{root}, false))
			saved, err := archive.GetSessionFull(t.Context(), "copilot:session-0001")
			require.NoError(t, err)
			require.NotNil(t, saved, "missing transcripts remain archived")
			assert.NotNil(t, saved.SourceMissingAt)
			assert.Nil(t, saved.DeletedAt)
			other, err = archive.GetUsageEvents(t.Context(), "copilot:session-0001")
			require.NoError(t, err)
			require.Len(t, other, 1, "source removal preserves archived usage")
		})
	}
}

func TestCopilotStoreWithoutUsageSchemaSkipsUnchangedSessions(t *testing.T) {
	t.Parallel()
	for _, incomplete := range []bool{false, true} {
		for _, count := range []int{8, 80} {
			t.Run(fmt.Sprintf("incomplete=%t/sessions=%d", incomplete, count), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				storePath := filepath.Join(root, "session-store.db")
				store, err := sql.Open("sqlite3", storePath)
				require.NoError(t, err)
				store.SetMaxOpenConns(1)
				t.Cleanup(func() { require.NoError(t, store.Close()) })
				_, err = store.ExecContext(t.Context(), `CREATE TABLE sessions(id TEXT PRIMARY KEY, summary TEXT)`)
				require.NoError(t, err)
				if incomplete {
					_, err = store.ExecContext(t.Context(), `CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY, session_id TEXT, model TEXT)`)
					require.NoError(t, err)
				}
				for i := range count {
					id := fmt.Sprintf("session-%04d", i)
					_, err = store.ExecContext(t.Context(), `INSERT INTO sessions VALUES (?, 'before')`, id)
					require.NoError(t, err)
					path := filepath.Join(root, "session-state", id, "events.jsonl")
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
					transcript := fmt.Sprintf(`{"type":"session.start","timestamp":"2026-09-08T12:00:00Z","data":{"sessionId":%q}}
{"type":"assistant.message","timestamp":"2026-09-08T12:00:01Z","data":{"content":"Hello","model":"gpt-5.4","outputTokens":3}}
`, id)
					require.NoError(t, os.WriteFile(path, []byte(transcript), 0o644))
				}
				archive := dbtest.OpenTestDB(t)
				engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}, Machine: "local",
				})
				t.Cleanup(engine.Close)
				require.Equal(t, count, engine.SyncAll(t.Context(), nil).Synced)

				_, err = store.ExecContext(t.Context(), `UPDATE sessions SET summary='after' WHERE id='session-0000'`)
				require.NoError(t, err)
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{storePath}))
				stats := engine.LastSyncStats()
				require.Zero(t, stats.Synced, "metadata-only writes must not reparse transcripts")
				assert.Equal(t, count, stats.Skipped)

				// Taking a lock without writing leaves the SQLite state unchanged.
				// Reusing the cached no-usage result must not query the locked store.
				_, err = store.ExecContext(t.Context(), `BEGIN EXCLUSIVE`)
				require.NoError(t, err)
				t.Cleanup(func() { _, _ = store.ExecContext(context.WithoutCancel(t.Context()), "ROLLBACK") })
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{storePath}))
				assert.Equal(t, count, engine.LastSyncStats().Skipped)
				_, err = store.ExecContext(t.Context(), `ROLLBACK`)
				require.NoError(t, err)

				if !incomplete {
					_, err = store.ExecContext(t.Context(), `CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY, session_id TEXT, model TEXT)`)
					require.NoError(t, err)
				}
				_, err = store.ExecContext(t.Context(), `ALTER TABLE assistant_usage_events ADD COLUMN input_tokens INTEGER;
ALTER TABLE assistant_usage_events ADD COLUMN output_tokens INTEGER;
ALTER TABLE assistant_usage_events ADD COLUMN cache_read_tokens INTEGER;
ALTER TABLE assistant_usage_events ADD COLUMN cache_write_tokens INTEGER;
ALTER TABLE assistant_usage_events ADD COLUMN reasoning_tokens INTEGER;
ALTER TABLE assistant_usage_events ADD COLUMN created_at TEXT;
CREATE INDEX idx_assistant_usage_events_session ON assistant_usage_events(session_id,id);
INSERT INTO assistant_usage_events VALUES(1,'session-0000','gpt-5.4',100,7,0,0,0,'2026-09-08T12:00:01Z')`)
				require.NoError(t, err)
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{storePath}))
				stats = engine.LastSyncStats()
				assert.Equal(t, 1, stats.Synced)
				assert.Equal(t, count-1, stats.Skipped)
				usage, err := archive.GetSessionUsage(t.Context(), "copilot:session-0000", true)
				require.NoError(t, err)
				require.NotNil(t, usage)
				assert.Equal(t, 7, usage.TotalOutputTokens)
			})
		}
	}
}

func syncCopilotTranscript(t *testing.T, body []byte) (*archivedb.DB, *agentsync.Engine, string) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "session-state", "usage.jsonl")
	dbtest.WriteTestFile(t, path, body)
	archive := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	return archive, engine, path
}

func TestCopilotResumeKeepsModelCost(t *testing.T) {
	t.Parallel()
	body := []byte(`{"type":"session.start","timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"usage"}}
{"type":"user.message","timestamp":"2026-09-01T10:00:01Z","data":{"content":"Hello"}}
{"type":"session.shutdown","timestamp":"2026-09-01T10:01:00Z","data":{"totalNanoAiu":100000000000,"modelMetrics":{"claude-opus-4.6":{"usage":{"outputTokens":100000}},"claude-haiku-4.5":{"usage":{"inputTokens":1000000}}}}}
`)
	archive, engine, path := syncCopilotTranscript(t, body)
	check := func() {
		t.Helper()
		daily, err := archive.GetDailyUsage(t.Context(), usagedb.UsageFilter{From: "2026-09-01", To: "2026-09-01"})
		require.NoError(t, err)
		require.Len(t, daily.Daily, 1)
		costs := make(map[string]int64)
		for _, model := range daily.Daily[0].ModelBreakdowns {
			costs[model.ModelName] = model.Cost.Microdollars
		}
		assert.Equal(t, map[string]int64{"claude-opus-4-6": 714286, "claude-haiku-4-5": 285714}, costs)
	}
	check()
	body = append(body, `{"type":"assistant.message","timestamp":"2026-09-02T10:00:00Z","data":{"model":"claude-opus-4.6","content":"Hi","outputTokens":10}}
`...)
	require.NoError(t, os.WriteFile(path, body, 0o644))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	check()
}

func TestCopilotResumedCost(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile("../parser/testdata/data-version-corpus/copilot/session-state/resumed.jsonl")
	require.NoError(t, err)
	archive, engine, path := syncCopilotTranscript(t, body)
	check := func(from string, output int, cost int64, credits float64) {
		t.Helper()
		daily, err := archive.GetDailyUsage(t.Context(), usagedb.UsageFilter{From: from, To: "2026-09-02", Agent: "copilot"})
		require.NoError(t, err)
		assert.Equal(t, output, daily.Totals.OutputTokens)
		assert.Equal(t, cost, daily.Totals.TotalCost.Microdollars)
		assert.InDelta(t, credits, daily.Totals.CopilotAICredits, 0.000001)
	}
	check("2026-09-02", 10000, 150000, 15)
	check("2026-09-01", 10100, 151500, 15.15)
	session, err := archive.GetSessionUsage(t.Context(), "copilot:resumed", true)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "mixed", string(session.CostSource))
	assert.Equal(t, int64(151500), session.Cost.Microdollars)
	body = append(body, `{"type":"session.shutdown","timestamp":"2026-09-02T10:00:02Z","data":{"totalNanoAiu":12000000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"outputTokens":10000}}}}}
`...)
	require.NoError(t, os.WriteFile(path, body, 0o644))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	check("2026-09-01", 10100, 120000, 12)
	session, err = archive.GetSessionUsage(t.Context(), "copilot:resumed", true)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "reported", string(session.CostSource))
}

func TestCopilotShutdownOutputAcrossReports(t *testing.T) {
	t.Parallel()
	archive, _, _ := syncCopilotTranscript(t, []byte(`{"type":"session.start","timestamp":"2026-06-15T10:00:00Z","data":{"sessionId":"usage"}}
{"type":"user.message","timestamp":"2026-06-15T10:00:01Z","data":{"content":"Hello"}}
{"type":"assistant.message","timestamp":"2026-06-15T10:00:02Z","data":{"content":"Hi"}}
{"type":"session.shutdown","timestamp":"2026-06-15T10:01:00Z","data":{"modelMetrics":{"claude-sonnet-4.6":{"usage":{"outputTokens":7150}}}}}
`))
	filter := db.AnalyticsFilter{From: "2026-06-15", To: "2026-06-15", Timezone: "UTC"}
	daily, err := archive.GetDailyUsage(t.Context(), usagedb.UsageFilter{From: filter.From, To: filter.To})
	require.NoError(t, err)
	assert.Equal(t, 7150, daily.Totals.OutputTokens)
	session, err := archive.GetSessionUsage(t.Context(), "copilot:usage", true)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 7150, session.TotalOutputTokens)
	summary, err := archive.GetAnalyticsSummary(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, 7150, summary.TotalOutputTokens)
	top, err := archive.GetAnalyticsTopSessions(t.Context(), filter, "output_tokens")
	require.NoError(t, err)
	require.Len(t, top.Sessions, 1)
	assert.Equal(t, 7150, top.Sessions[0].OutputTokens)
}
