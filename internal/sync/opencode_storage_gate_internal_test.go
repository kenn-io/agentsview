package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"

	"github.com/stretchr/testify/assert"
)

// TestOpenCodeStorageInvalidationVetoesStalePromotion pins the gate's
// snapshot invariant: an invalidation landing between a pass's pre-parse
// capture and its post-write promotion must win. Watcher changed-path
// classification runs outside syncMu, so it can invalidate a session while
// a full sync is mid-pass; without the veto the pass's promotion would
// restore the pre-event signature and a same-size, same-mtime rewrite —
// the exact case the event invalidation exists to catch — would be skipped
// on every later pass.
func TestOpenCodeStorageInvalidationVetoesStalePromotion(t *testing.T) {
	t.Parallel()
	const path = "/data/storage/session/proj/ses_1.json"
	const state = "sig-before-event"

	t.Run("invalidation after capture blocks promotion", func(t *testing.T) {
		t.Parallel()
		e := &Engine{}
		snap := e.storageTrustSnapshotFor(path)
		e.invalidateOpenCodeStorageSession(path)
		e.promoteOpenCodeStorageSession(path, state, snap)
		assert.False(t, e.openCodeStorageSessionFresh(path, state),
			"a promotion captured before the invalidation must be discarded")
	})

	t.Run("clear after capture blocks promotion", func(t *testing.T) {
		t.Parallel()
		e := &Engine{}
		snap := e.storageTrustSnapshotFor(path)
		e.clearTrustedOpenCodeStorageSessions()
		e.promoteOpenCodeStorageSession(path, state, snap)
		assert.False(t, e.openCodeStorageSessionFresh(path, state),
			"a promotion captured before a resync clear must be discarded")
	})

	t.Run("undisturbed capture promotes", func(t *testing.T) {
		t.Parallel()
		e := &Engine{}
		snap := e.storageTrustSnapshotFor(path)
		e.promoteOpenCodeStorageSession(path, state, snap)
		assert.True(t, e.openCodeStorageSessionFresh(path, state),
			"a promotion with no intervening invalidation must land")
	})

	t.Run("own pass's in-flight drop does not veto", func(t *testing.T) {
		t.Parallel()
		e := &Engine{}
		snap := e.storageTrustSnapshotFor(path)
		// stageOpenCodeStorageTrust drops trust while staged results are
		// in flight to the write batch; that drop belongs to the same
		// pass and must not block the pass's own promotion.
		e.dropOpenCodeStorageTrust(path)
		e.promoteOpenCodeStorageSession(path, state, snap)
		assert.True(t, e.openCodeStorageSessionFresh(path, state),
			"the staging drop must not veto the same pass's promotion")
	})

	t.Run("invalidation bumps only its own session", func(t *testing.T) {
		t.Parallel()
		e := &Engine{}
		const other = "/data/storage/session/proj/ses_2.json"
		snap := e.storageTrustSnapshotFor(path)
		e.invalidateOpenCodeStorageSession(other)
		e.promoteOpenCodeStorageSession(path, state, snap)
		assert.True(t, e.openCodeStorageSessionFresh(path, state),
			"an unrelated session's invalidation must not veto this promotion")
	})
}

func TestOpenCodeStorageWatcherInvalidatesBothTrustKinds(t *testing.T) {
	for _, state := range []string{"stat-signature", "content:digest"} {
		t.Run(state, func(t *testing.T) {
			e := &Engine{}
			const path = "/data/storage/session/proj/ses_1.json"
			snap := e.storageTrustSnapshotFor(path)
			e.promoteOpenCodeStorageSession(path, state, snap)
			assert.True(t, e.openCodeStorageSessionFresh(path, state))
			e.invalidateOpenCodeStorageSession(path)
			assert.False(t, e.openCodeStorageSessionFresh(path, state))
			e.promoteOpenCodeStorageSession(path, state, snap)
			assert.False(t, e.openCodeStorageSessionFresh(path, state))
		})
	}
}

func TestOpenCodeStorageWatcherEventRevokesContentTrust(t *testing.T) {
	root := t.TempDir()
	session := filepath.Join(root, "storage", "session", "global", "session-id.json")
	message := filepath.Join(root, "storage", "message", "session-id", "message-id.json")
	part := filepath.Join(root, "storage", "part", "message-id", "part-id.json")
	for path, contents := range map[string]string{
		session: `{"id":"session-id","directory":"/workspace/app","title":"watch","time":{"created":1704067200000,"updated":1704067205000}}`,
		message: `{"id":"message-id","sessionID":"session-id","role":"assistant","time":{"created":1704067201000}}`,
		part:    `{"id":"part-id","sessionID":"session-id","messageID":"message-id","type":"text","text":"original","time":{"created":1704067201000}}`,
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0644))
	}
	archive := openTestDB(t)
	config := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}, Machine: "local"}
	first := NewEngine(t.Context(), archive, config)
	require.Equal(t, 1, first.SyncAll(t.Context(), nil).Synced)
	first.Close()
	engine := NewEngine(t.Context(), archive, config)
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	require.True(t, strings.HasPrefix(engine.trustedStorageSessions[session], "content:"))
	before := engine.storageTrustSnapshotFor(session)
	events := make(chan error, 1)
	watcher, err := NewWatcherWithInterval(10*time.Millisecond, 0, func(batch WatchBatch) {
		err := engine.SyncPathsContext(t.Context(), batch.Paths)
		select {
		case events <- err:
		default:
		}
	}, nil)
	require.NoError(t, err)
	_, _, err = watcher.WatchRecursive(root)
	require.NoError(t, err)
	watcher.Start()
	t.Cleanup(watcher.Stop)
	data, err := os.ReadFile(part)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(part, data, 0644))
	select {
	case err := <-events:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("watcher did not deliver event")
	}
	watcher.Stop()
	after := engine.storageTrustSnapshotFor(session)
	require.Greater(t, after.gen, before.gen, "changed-path event must revoke content trust")
}

func TestOpenCodeStorageConsecutiveUnwatchedEdits(t *testing.T) {
	root := t.TempDir()
	session := filepath.Join(root, "storage", "session", "global", "session-id.json")
	message := filepath.Join(root, "storage", "message", "session-id", "message-id.json")
	part := filepath.Join(root, "storage", "part", "message-id", "part-id.json")
	for path, contents := range map[string]string{
		session: `{"id":"session-id","directory":"/workspace/app","title":"watch","time":{"created":1704067200000,"updated":1704067205000}}`,
		message: `{"id":"message-id","sessionID":"session-id","role":"assistant","time":{"created":1704067201000}}`,
		part:    `{"id":"part-id","sessionID":"session-id","messageID":"message-id","type":"text","text":"original","time":{"created":1704067201000}}`,
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0644))
	}
	archive := openTestDB(t)
	config := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}, Machine: "local"}
	first := NewEngine(t.Context(), archive, config)
	require.Equal(t, 1, first.SyncAll(t.Context(), nil).Synced)
	first.Close()
	engine := NewEngine(t.Context(), archive, config)
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	require.True(t, strings.HasPrefix(engine.trustedStorageSessions[session], "content:"))
	data, err := os.ReadFile(part)
	require.NoError(t, err)
	info, err := os.Stat(part)
	require.NoError(t, err)
	for _, text := range []string{"change01", "change02"} {
		rewritten := strings.Replace(string(data), "original", text, 1)
		require.NoError(t, os.WriteFile(part, []byte(rewritten), 0644))
		require.NoError(t, os.Chtimes(part, info.ModTime(), info.ModTime()))
		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
		messages, err := archive.GetMessages(t.Context(), "opencode:session-id", 0, 10, true)
		require.NoError(t, err)
		require.Len(t, messages, 1)
		assert.Equal(t, text, messages[0].Content)
		require.True(t, strings.HasPrefix(engine.trustedStorageSessions[session], "content:"))
	}
}
