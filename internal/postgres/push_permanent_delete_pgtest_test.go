//go:build pgtest

package postgres

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/storage"
	"go.kenn.io/agentsview/internal/sync"
)

func TestIncrementalPushRemovesPermanentlyDeletedSessions(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, pgPushTestSchema)
	ctx := t.Context()
	local := testDB(t)
	for id, project := range map[string]string{
		"deleted": "alpha", "other-project": "beta", "parser-dropped": "alpha", "kept": "alpha",
		"foreign": "alpha",
	} {
		require.NoError(t, local.UpsertSession(ctx, db.Session{
			ID: id, Project: project, Machine: "laptop", Agent: "claude",
		}))
	}
	newSync := func(opts storage.PusherOptions) *Sync {
		syncer, err := New(ctx, pgURL, pgPushTestSchema, local, "laptop", true, opts)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, syncer.Close()) })
		return syncer
	}
	all := newSync(storage.PusherOptions{})
	alpha := newSync(storage.PusherOptions{Projects: []string{"alpha"}})
	push := func(syncer *Sync) int {
		result, err := syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		require.Zero(t, result.Errors)
		return result.DeletedStale
	}
	published := func() []string {
		rows, err := all.pg.QueryContext(ctx, "SELECT id FROM sessions ORDER BY id")
		require.NoError(t, err)
		defer rows.Close()
		var found []string
		for rows.Next() {
			var id string
			require.NoError(t, rows.Scan(&id))
			found = append(found, id)
		}
		require.NoError(t, rows.Err())
		return found
	}
	push(all)
	push(alpha)
	_, err := all.pg.ExecContext(ctx,
		"UPDATE sessions SET owner_marker = 'another-archive' WHERE id = 'foreign'")
	require.NoError(t, err)

	require.NoError(t, local.DeleteSession(ctx, "foreign"))
	require.NoError(t, local.DeleteSession(ctx, "deleted"))
	require.NoError(t, local.DeleteSession(ctx, "other-project"))
	// A parser drop is not a user deletion.
	_, err = local.DeleteParserExcludedSessions(ctx, []string{"parser-dropped"})
	require.NoError(t, err)

	assert.Equal(t, 1, push(alpha))
	assert.Equal(t, []string{"foreign", "kept", "other-project", "parser-dropped"}, published(),
		"a filtered push removes only deletions in its projects")
	assert.Equal(t, 1, push(all))
	assert.Equal(t, []string{"foreign", "kept", "parser-dropped"}, published(),
		"another archive's row survives this archive's deletion")

	// Another machine holding the same session can still publish its copy.
	other := testDB(t)
	require.NoError(t, other.UpsertSession(ctx, db.Session{
		ID: "deleted", Project: "alpha", Machine: "desktop", Agent: "claude",
	}))
	desktop, err := New(ctx, pgURL, pgPushTestSchema, other, "desktop", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, desktop.Close()) })
	push(desktop)
	assert.Equal(t, []string{"deleted", "foreign", "kept", "parser-dropped"}, published())
}

func TestIncrementalPushRemovesDeletedLegacyCodexThread(t *testing.T) {
	t.Parallel()
	local, syncer, store := newCodexTrashMirror(t)
	ctx := t.Context()
	deleted, err := local.EmptyTrash(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, deleted)

	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, result.DeletedStale)
	for _, id := range []string{codexTrashThread, codexTrashPage, codexTrashSibling} {
		session, err := store.GetSessionFull(ctx, id)
		require.NoError(t, err)
		assert.Nil(t, session, "%s was deleted forever", id)
	}
}

func TestPushRemovesDeletedSessionPublishedBeforeOwnershipTracking(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, pgPushTestSchema)
	ctx := t.Context()
	local := testDB(t)
	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: "deleted", Project: "alpha", Machine: "laptop", Agent: "claude",
	}))
	syncer, err := New(ctx, pgURL, pgPushTestSchema, local, "laptop", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	// Rows pushed by older versions carry no owner marker until a later push.
	_, err = syncer.pg.ExecContext(ctx, "UPDATE sessions SET owner_marker = '' WHERE id = 'deleted'")
	require.NoError(t, err)

	require.NoError(t, local.DeleteSession(ctx, "deleted"))
	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, result.DeletedStale)
}

// writeVibeSession writes a Vibe transcript. With no session ID it has no
// meta.json yet, so the session is stored under its folder name.
func writeVibeSession(t *testing.T, root, folder, sessionID string) string {
	t.Helper()
	dir := filepath.Join(root, folder)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	messages := filepath.Join(dir, "messages.jsonl")
	require.NoError(t, os.WriteFile(messages, []byte(`{"role":"user","content":"hello vibe"}`+"\n"), 0o644))
	if sessionID != "" {
		meta := filepath.Join(dir, "meta.json")
		require.NoError(t, os.WriteFile(meta, []byte(`{"session_id":"`+sessionID+`"}`+"\n"), 0o644))
		later := time.Now().Add(time.Hour)
		require.NoError(t, os.Chtimes(meta, later, later))
	}
	return messages
}

func vibeEngine(t *testing.T, local *archivedb.DB, root string) *sync.Engine {
	t.Helper()
	return sync.NewEngine(t.Context(), local, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentVibe: {root}},
		Machine:   "machine",
	})
}

func TestPushRemovesDeletedLegacyCodexThreadAfterRebuild(t *testing.T) {
	t.Parallel()
	local, syncer, store := newCodexTrashMirror(t)
	ctx := t.Context()
	root := t.TempDir()
	writeVibeSession(t, root, "session_20260101_000000_kept", "kept")
	engine := vibeEngine(t, local, root)
	engine.SyncAll(ctx, nil)
	deleted, err := local.EmptyTrash(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, deleted)
	stats := engine.ResyncAll(ctx, nil)
	require.False(t, stats.Aborted, "%v", stats.Warnings)

	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	for _, id := range []string{codexTrashThread, codexTrashPage, codexTrashSibling} {
		session, err := store.GetSessionFull(ctx, id)
		require.NoError(t, err)
		assert.Nil(t, session, "%s was deleted forever", id)
	}
}

func TestPushRemovesDeletedSessionPublishedUnderAnotherID(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, pgPushTestSchema)
	ctx := t.Context()
	local := testDB(t)
	root := t.TempDir()
	const folder = "session_20260616_083518_abc123"
	const renamed = "abc123de-0000-0000-0000-000000000000"
	engine := vibeEngine(t, local, root)
	syncer, err := New(ctx, pgURL, pgPushTestSchema, local, "machine", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	push := func() {
		_, err := syncer.Push(ctx, false, nil)
		require.NoError(t, err)
	}
	published := func(id string) bool {
		var found bool
		require.NoError(t, syncer.pg.QueryRowContext(ctx,
			"SELECT EXISTS (SELECT 1 FROM sessions WHERE id = $1)", id).Scan(&found))
		return found
	}

	engine.SyncPaths([]string{writeVibeSession(t, root, folder, "")})
	push()
	require.True(t, published("vibe:"+folder))
	engine.SyncPaths([]string{writeVibeSession(t, root, folder, renamed)})
	push()
	require.True(t, published("vibe:"+renamed))
	require.NoError(t, local.DeleteSession(ctx, "vibe:"+renamed))
	push()
	assert.False(t, published("vibe:"+renamed))
	assert.False(t, published("vibe:"+folder), "the old ID holds the same deleted transcript")

	// A lost meta.json moves the session back to its folder name.
	const lostFolder = "session_20260617_083518_def456"
	const lost = "def456ab-0000-0000-0000-000000000000"
	messages := writeVibeSession(t, root, lostFolder, lost)
	engine.SyncPaths([]string{messages})
	push()
	require.True(t, published("vibe:"+lost))
	require.NoError(t, os.Remove(filepath.Join(filepath.Dir(messages), "meta.json")))
	later := time.Now().Add(2 * time.Hour)
	require.NoError(t, os.Chtimes(messages, later, later))
	engine.SyncPaths([]string{messages})
	push()
	require.True(t, published("vibe:"+lostFolder))
	require.NoError(t, local.DeleteSession(ctx, "vibe:"+lostFolder))
	push()
	assert.False(t, published("vibe:"+lostFolder))
	assert.False(t, published("vibe:"+lost), "the new ID holds the same deleted transcript")
}
