package sync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

type storageFingerprintCounter struct {
	parser.Provider
	calls *atomic.Int64
}

func (p storageFingerprintCounter) Fingerprint(ctx context.Context, source parser.SourceRef) (parser.SourceFingerprint, error) {
	p.calls.Add(1)
	return p.Provider.Fingerprint(ctx, source)
}

type storageCountingFactory struct {
	parser.ProviderFactory
	calls *atomic.Int64
}

func (f storageCountingFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return storageFingerprintCounter{f.ProviderFactory.NewProvider(cfg), f.calls}
}

func TestOpenCodeStorageStatTrustAfterRestart(t *testing.T) {
	root := t.TempDir()
	session := filepath.Join(root, "storage", "session", "global", "ses.json")
	message := filepath.Join(root, "storage", "message", "ses", "msg.json")
	part := filepath.Join(root, "storage", "part", "msg", "part.json")
	for path, contents := range map[string]string{
		session: `{"id":"ses","directory":"/workspace/app","title":"poll","time":{"created":1704067200000,"updated":1704067205000}}`,
		message: `{"id":"msg","sessionID":"ses","role":"assistant","time":{"created":1704067201000}}`,
		part:    `{"id":"part","sessionID":"ses","messageID":"msg","type":"text","text":"original","time":{"created":1704067201000}}`,
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	}
	archive := openTestDB(t)
	cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}, Machine: "local"}
	first := NewEngine(t.Context(), archive, cfg)
	t.Cleanup(first.Close)
	require.Equal(t, 1, first.SyncAll(t.Context(), nil).Synced)
	state := first.trustedStorageSessions[session]
	require.NotEmpty(t, state)
	first.Close()
	engine := NewEngine(t.Context(), archive, cfg)
	t.Cleanup(engine.Close)
	calls := &atomic.Int64{}
	factories := engine.sources().providerFactories
	factories[parser.AgentOpenCode] = storageCountingFactory{factories[parser.AgentOpenCode], calls}
	engine.SyncAll(t.Context(), nil)
	require.EqualValues(t, 1, calls.Load())
	current, ok := parser.StatOpenCodeStorageSessionState(session)
	require.True(t, ok)
	require.Equal(t, current, engine.trustedStorageSessions[session])
	engine.SyncAll(t.Context(), nil)
	require.EqualValues(t, 1, calls.Load())
	for _, path := range []string{part, message} {
		renamed := filepath.Join(filepath.Dir(path), "renamed.json")
		require.NoError(t, os.Rename(path, renamed))
		require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
		require.NotEmpty(t, engine.trustedStorageSessions[session])
		engine.SyncAll(t.Context(), nil)
		require.NoError(t, os.Rename(renamed, path))
		engine.SyncAll(t.Context(), nil)
	}
	require.EqualValues(t, 5, calls.Load())
	require.NoError(t, archive.SetSessionDataVersion(t.Context(), "opencode:ses", db.CurrentDataVersion()-1))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	require.Greater(t, calls.Load(), int64(5))
	// Metadata-preserving rewrites need a watcher event or resync on unwatched roots.
	engine.clearTrustedOpenCodeStorageSessions()
	engine.SyncAll(t.Context(), nil)
	info, err := os.Stat(part)
	require.NoError(t, err)
	raw, err := os.ReadFile(part)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(part, []byte(strings.Replace(string(raw), "original", "changed!", 1)), 0o600))
	require.NoError(t, os.Chtimes(part, info.ModTime(), info.ModTime()))
	require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
	engine.invalidateOpenCodeStorageSession(session)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	rows, err := archive.GetMessages(t.Context(), "opencode:ses", 0, 10, true)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "changed!", rows[0].Content)
	require.NotEmpty(t, engine.trustedStorageSessions[session])
	engine.clearTrustedOpenCodeStorageSessions()
	engine.SyncAll(t.Context(), nil)
	stored, err := archive.GetSessionFull(t.Context(), "opencode:ses")
	require.NoError(t, err)
	require.NotNil(t, stored)
	stored.Project = "_tmp_workspace"
	require.NoError(t, archive.UpsertSession(t.Context(), *stored))
	beforeProjectReparse := calls.Load()
	engine.SyncAll(t.Context(), nil)
	require.Greater(t, calls.Load(), beforeProjectReparse)
	engine.clearTrustedOpenCodeStorageSessions()
	engine.SyncAll(t.Context(), nil)
}

func TestOpenCodeStorageRestartSkipsUnchangedPeers(t *testing.T) {
	root := t.TempDir()
	var changedPart string
	for _, id := range []string{"one", "two", "three"} {
		part := filepath.Join(root, "storage", "part", id, "part.json")
		for path, contents := range map[string]string{
			filepath.Join(root, "storage", "session", "global", id+".json"): `{"id":"` + id + `","directory":"/workspace/app","time":{"created":1704067200000}}`,
			filepath.Join(root, "storage", "message", id, id+".json"):       `{"id":"` + id + `","sessionID":"` + id + `","role":"assistant","time":{"created":1704067201000}}`,
			part: `{"id":"part","sessionID":"` + id + `","messageID":"` + id + `","type":"text","text":"original","time":{"created":1704067201000}}`,
		} {
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
		}
		if id == "one" {
			changedPart = part
		}
	}
	archive := openTestDB(t)
	cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}, Machine: "local"}
	first := NewEngine(t.Context(), archive, cfg)
	t.Cleanup(first.Close)
	require.Equal(t, 3, first.SyncAll(t.Context(), nil).Synced)
	first.Close()
	engine := NewEngine(t.Context(), archive, cfg)
	t.Cleanup(engine.Close)
	calls := &atomic.Int64{}
	factories := engine.sources().providerFactories
	factories[parser.AgentOpenCode] = storageCountingFactory{factories[parser.AgentOpenCode], calls}
	require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
	require.EqualValues(t, 3, calls.Load())
	require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
	require.EqualValues(t, 3, calls.Load())
	raw, err := os.ReadFile(changedPart)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(changedPart, []byte(strings.Replace(string(raw), "original", "longer changed text", 1)), 0o600))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	require.EqualValues(t, 4, calls.Load())
	require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
	require.EqualValues(t, 4, calls.Load())
}
