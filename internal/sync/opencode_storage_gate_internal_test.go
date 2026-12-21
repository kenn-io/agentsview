package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"

	"github.com/stretchr/testify/assert"
)

type changingOpenCodeProvider struct {
	parser.Provider
	change func()
}

func (p *changingOpenCodeProvider) Fingerprint(ctx context.Context, source parser.SourceRef) (parser.SourceFingerprint, error) {
	fingerprint, err := p.Provider.Fingerprint(ctx, source)
	if err == nil && p.change != nil {
		p.change()
		p.change = nil
	}
	return fingerprint, err
}

type changingOpenCodeFactory struct {
	parser.ProviderFactory
	change func()
}

func (f changingOpenCodeFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return &changingOpenCodeProvider{Provider: f.ProviderFactory.NewProvider(cfg), change: f.change}
}

func TestOpenCodeStorageChangedDuringParse(t *testing.T) {
	root := t.TempDir()
	session := filepath.Join(root, "storage", "session", "global", "session-id.json")
	message := filepath.Join(root, "storage", "message", "session-id", "message-id.json")
	part := filepath.Join(root, "storage", "part", "message-id", "part-id.json")
	original := `{"id":"part-id","sessionID":"session-id","messageID":"message-id","type":"text","text":"original","time":{"created":1704067201000}}`
	for path, contents := range map[string]string{
		session: `{"id":"session-id","directory":"/workspace/app","title":"watch","time":{"created":1704067200000,"updated":1704067205000}}`,
		message: `{"id":"message-id","sessionID":"session-id","role":"assistant","time":{"created":1704067201000}}`,
		part:    original,
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
	}
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	base := engine.sources().providerFactories[parser.AgentOpenCode]
	var writeErr error
	engine.sources().providerFactories[parser.AgentOpenCode] = changingOpenCodeFactory{ProviderFactory: base, change: func() {
		writeErr = os.WriteFile(part, []byte(strings.Replace(original, "original", "changed!", 1)), 0o644)
	}}
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, writeErr)
	before, err := archive.GetMessages(t.Context(), "opencode:session-id", 0, 10, true)
	require.NoError(t, err)
	require.Len(t, before, 1)
	assert.Equal(t, "changed!", before[0].Content)
	engine.sources().providerFactories[parser.AgentOpenCode] = base
	require.NoError(t, os.WriteFile(part, []byte(original), 0o644))
	engine.SyncAll(t.Context(), nil)
	messages, err := archive.GetMessages(t.Context(), "opencode:session-id", 0, 10, true)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "original", messages[0].Content)
}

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
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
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
		require.NoError(t, os.WriteFile(part, []byte(rewritten), 0o644))
		require.NoError(t, os.Chtimes(part, info.ModTime(), info.ModTime()))
		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
		messages, err := archive.GetMessages(t.Context(), "opencode:session-id", 0, 10, true)
		require.NoError(t, err)
		require.Len(t, messages, 1)
		assert.Equal(t, text, messages[0].Content)
		require.True(t, strings.HasPrefix(engine.trustedStorageSessions[session], "content:"))
	}
}
