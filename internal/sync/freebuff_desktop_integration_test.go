package sync

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/freebuff"
	"go.kenn.io/agentsview/internal/parser/providers"
)

const freebuffDesktopSyncSchema = `
	CREATE TABLE projects (id TEXT PRIMARY KEY, root_path TEXT NOT NULL, created_at INTEGER NOT NULL);
	CREATE TABLE threads (
		id TEXT PRIMARY KEY, project_id TEXT NOT NULL, project_path TEXT NOT NULL,
		title TEXT NOT NULL DEFAULT 'New thread', status TEXT NOT NULL DEFAULT 'open',
		model TEXT, branch TEXT, last_turn_finished_at INTEGER, last_turn_outcome TEXT,
		created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, harness_state TEXT
	);
	CREATE TABLE messages (
		seq INTEGER PRIMARY KEY AUTOINCREMENT, thread_id TEXT NOT NULL, role TEXT NOT NULL,
		parts_json TEXT NOT NULL DEFAULT '[]', attachments_json TEXT NOT NULL DEFAULT '[]',
		metrics_json TEXT NOT NULL DEFAULT '{}', ts INTEGER NOT NULL
	);
`

const freebuffDesktopSyncTS = int64(1_789_093_626_487)

func seedFreebuffDesktopStore(t *testing.T, projectsRoot, slug, threadID, rootPath string) string {
	t.Helper()
	dir := filepath.Join(projectsRoot, slug)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	dbPath := filepath.Join(dir, freebuff.FreebuffDesktopDBName)
	store, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	mustExecProcessProviderSQL(t, store, freebuffDesktopSyncSchema)
	mustExecProcessProviderSQL(t, store,
		`INSERT INTO projects (id, root_path, created_at) VALUES ('p1', ?, ?)`,
		rootPath, freebuffDesktopSyncTS)
	mustExecProcessProviderSQL(t, store, `
		INSERT INTO threads (id, project_id, project_path, title, status, model, branch, last_turn_outcome, created_at, updated_at)
		VALUES (?, 'p1', ?, 'Desktop thread', 'closed', 'z-ai/glm-5.3-flash', 'main', 'completed', ?, ?)
	`, threadID, rootPath, freebuffDesktopSyncTS, freebuffDesktopSyncTS)
	mustExecProcessProviderSQL(t, store, `
		INSERT INTO messages (thread_id, role, parts_json, metrics_json, ts) VALUES
		(?, 'user', '[{"kind":"text","text":"Inspect auth."}]', '{}', ?),
		(?, 'assistant', '[{"kind":"text","text":"Checked."}]',
		 '{"context":{"usedTokens":64799},"usage":{"inputTokens":4000,"cachedInputTokens":3000,"outputTokens":120},"costUsd":0,"usageIncomplete":0}', ?)
	`, threadID, freebuffDesktopSyncTS, threadID, freebuffDesktopSyncTS+1)
	return dbPath
}

func TestSyncFreebuffDesktopLifecycle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := seedFreebuffDesktopStore(t, root, "demo-a", "thread-001", "/workspace/demo")
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentFreebuffDesktop: {root}},
		Machine:   "devbox",
	})
	t.Cleanup(engine.Close)

	// Dedicated DB pass imports session, per-message tokens, and rolled-up totals.
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})
	sess, err := archive.GetSession(t.Context(), "freebuff-desktop:thread-001")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, dbPath+"#thread-001", archive.GetSessionFilePath(t.Context(), "freebuff-desktop:thread-001"))
	assert.Equal(t, 120, sess.TotalOutputTokens)
	assert.Equal(t, 4000, sess.PeakContextTokens)
	require.NotNil(t, sess.TranscriptRevision)
	initialRev := *sess.TranscriptRevision

	// Warm sync is a no-op.
	runSyncAndAssert(t, engine, SyncStats{})

	// Bookkeeping updated_at restamp alone does not reparse or bump TranscriptRevision.
	store, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	mustExecProcessProviderSQL(t, store, `UPDATE threads SET updated_at = updated_at + 600000 WHERE id = 'thread-001'`)
	assert.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
	afterRestamp, err := archive.GetSession(t.Context(), "freebuff-desktop:thread-001")
	require.NoError(t, err)
	assert.Equal(t, initialRev, *afterRestamp.TranscriptRevision)

	// In-place metrics_json edit with unchanged timestamp triggers reparse.
	mustExecProcessProviderSQL(t, store, `UPDATE messages SET metrics_json = '{"usage":{"inputTokens":8000,"cachedInputTokens":3000,"outputTokens":450},"costUsd":0,"usageIncomplete":0}' WHERE thread_id = 'thread-001' AND role = 'assistant'`)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})
	updated, err := archive.GetSession(t.Context(), "freebuff-desktop:thread-001")
	require.NoError(t, err)
	assert.Equal(t, 450, updated.TotalOutputTokens)
	assert.Equal(t, 8000, updated.PeakContextTokens)

	// When the project moves, the app rewrites threads.project_path, and the
	// next sync picks up the new Cwd.
	mustExecProcessProviderSQL(t, store, `UPDATE threads SET project_path = '/workspace/renamed' WHERE id = 'thread-001'`)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})
	renamed, err := archive.GetSession(t.Context(), "freebuff-desktop:thread-001")
	require.NoError(t, err)
	assert.Equal(t, "/workspace/renamed", renamed.Cwd)

	// Deleting the thread from desktop-v2.db keeps the archived session (ExplicitDeletionOnly).
	mustExecProcessProviderSQL(t, store, `DELETE FROM messages WHERE thread_id = 'thread-001'; DELETE FROM threads WHERE id = 'thread-001'`)
	runSyncAndAssert(t, engine, SyncStats{})
	preserved, err := archive.GetSession(t.Context(), "freebuff-desktop:thread-001")
	require.NoError(t, err)
	require.NotNil(t, preserved)
	assert.Nil(t, preserved.DeletedAt)
}

// Each project has its own desktop-v2.db whose messages.seq restarts at 1, so
// two projects' turns share seq values. Usage reports dedupe on agent plus
// source ID across sessions, so both turns count only when the ID names its
// thread.
func TestSyncFreebuffDesktopUsageCountsTurnsAcrossProjects(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	seedFreebuffDesktopStore(t, root, "proj-a", "thread-a", "/workspace/a")
	seedFreebuffDesktopStore(t, root, "proj-b", "thread-b", "/workspace/b")
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentFreebuffDesktop: {root}},
		Machine:   "devbox",
	})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 2, Synced: 2})

	day := time.UnixMilli(freebuffDesktopSyncTS).UTC().Format("2006-01-02")
	daily, err := archive.GetDailyUsage(t.Context(), usagedb.UsageFilter{
		From: day, To: day, Agent: string(parser.AgentFreebuffDesktop), Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 240, daily.Totals.OutputTokens)
}

// Thread-row updates without a new message, such as a standalone outcome
// change, reach the archive only through scheduled checks. A desktop-v2.db
// root must cover the <db>#<thread> sessions inside it.
func TestFreebuffDesktopDatabaseFileReconcileScopeCoversThreads(t *testing.T) {
	// A '#' in a parent folder name must not be read as a session separator.
	for _, slug := range []string{"proj-a", "team#1"} {
		t.Run(slug, func(t *testing.T) {
			dbPath := seedFreebuffDesktopStore(t, t.TempDir(), slug, "thread-a", "/workspace/a")
			provider, ok := providers.New(parser.AgentFreebuffDesktop, parser.ProviderConfig{Roots: []string{dbPath}})
			require.True(t, ok)

			plan, err := provider.ResolveReconciliationScopes(t.Context(), parser.ReconciliationScopeRequest{Roots: []string{dbPath}})
			require.NoError(t, err)
			require.Len(t, plan.Scopes, 1)
			scope := plan.Scopes[0]
			assert.Equal(t, []string{dbPath}, scope.TraversalRoots)
			proofs := make([]db.StoredSourcePathHintScope, 0, len(scope.PhysicalProofScopes))
			for _, proof := range scope.PhysicalProofScopes {
				proofs = append(proofs, db.StoredSourcePathHintScope{
					Path: proof.Path, IncludeVirtualMembers: proof.IncludeVirtualMembers,
				})
			}
			assert.True(t, db.StoredSourcePathHintScopesContain(dbPath+"#thread-a", proofs))
		})
	}
}
