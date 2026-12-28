package sync

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
	"go.kenn.io/agentsview/internal/testjsonl"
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
	t.Parallel()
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
	first.Close()
	engine := NewEngine(t.Context(), archive, cfg)
	t.Cleanup(engine.Close)
	calls := &atomic.Int64{}
	factories := engine.writer.Sources().ProviderFactories
	factories[parser.AgentOpenCode] = storageCountingFactory{factories[parser.AgentOpenCode], calls}
	require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
	require.EqualValues(t, 1, calls.Load())
	require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
	require.EqualValues(t, 1, calls.Load())
	for _, path := range []string{part} {
		beforeRename := calls.Load()
		renamed := filepath.Join(filepath.Dir(path), "renamed.json")
		require.NoError(t, os.Rename(path, renamed))
		require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
		require.Equal(t, beforeRename+1, calls.Load())
		require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
		require.Equal(t, beforeRename+1, calls.Load())
		require.NoError(t, os.Rename(renamed, path))
		require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
		require.Equal(t, beforeRename+2, calls.Load())
	}
	require.EqualValues(t, 3, calls.Load())
	require.NoError(t, archive.SetSessionDataVersion(t.Context(), "opencode:ses", db.CurrentDataVersion()-1))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	require.Greater(t, calls.Load(), int64(3))
	// Metadata-preserving rewrites need a watcher event or resync on unwatched roots.
	engine.files.ClearTrustedOpenCodeStorageSessions()
	beforeClear := calls.Load()
	require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
	require.Equal(t, beforeClear+1, calls.Load())
	info, err := os.Stat(part)
	require.NoError(t, err)
	raw, err := os.ReadFile(part)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(part, []byte(strings.Replace(string(raw), "original", "changed!", 1)), 0o600))
	require.NoError(t, os.Chtimes(part, info.ModTime(), info.ModTime()))
	require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
	engine.files.InvalidateOpenCodeStorageSession(session)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	rows, err := archive.GetMessages(t.Context(), "opencode:ses", 0, 10, true)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "changed!", rows[0].Content)
	stored, err := archive.GetSessionFull(t.Context(), "opencode:ses")
	require.NoError(t, err)
	require.NotNil(t, stored)
	stored.Project = "_tmp_workspace"
	require.NoError(t, archive.UpsertSession(t.Context(), *stored))
	beforeProjectReparse := calls.Load()
	require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
	require.Greater(t, calls.Load(), beforeProjectReparse)
}

func TestOpenCodeStorageRestartSkipsUnchangedPeers(t *testing.T) {
	t.Parallel()
	three := checkOpenCodeStorageRestartSkipsUnchangedPeers(t, 3)
	six := checkOpenCodeStorageRestartSkipsUnchangedPeers(t, 6)
	require.Equal(t, three, six, "snapshot reads must not grow with the number of sessions")
}

func checkOpenCodeStorageRestartSkipsUnchangedPeers(t *testing.T, count int) int32 {
	t.Helper()
	root := t.TempDir()
	var changedPart string
	for i := range count {
		id := fmt.Sprintf("session-%d", i)
		part := filepath.Join(root, "storage", "part", id, "part.json")
		for path, contents := range map[string]string{
			filepath.Join(root, "storage", "session", "global", id+".json"): `{"id":"` + id + `","directory":"/workspace/app","time":{"created":1704067200000}}`,
			filepath.Join(root, "storage", "message", id, id+".json"):       `{"id":"` + id + `","sessionID":"` + id + `","role":"assistant","time":{"created":1704067201000}}`,
			part: `{"id":"part","sessionID":"` + id + `","messageID":"` + id + `","type":"text","text":"original","time":{"created":1704067201000}}`,
		} {
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
		}
		if i == 0 {
			changedPart = part
		}
	}
	// OpenCode has no stat hasher; another provider supplies the snapshot.
	claudeRoot := t.TempDir()
	claudePath := filepath.Join(claudeRoot, "project", "session.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(claudePath), 0o755))
	claude := testjsonl.NewSessionBuilder().AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "start", "a", "").AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "ok", "b", "a")
	require.NoError(t, os.WriteFile(claudePath, []byte(claude.String()), 0o600))
	archive := openTestDB(t)
	cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}, parser.AgentClaude: {claudeRoot}}, Machine: "local"}
	first := NewEngine(t.Context(), archive, cfg)
	t.Cleanup(first.Close)
	require.Equal(t, count+1, first.SyncAll(t.Context(), nil).Synced)
	first.Close()
	engine := NewEngine(t.Context(), archive, cfg)
	t.Cleanup(engine.Close)
	engine.SetSoleArchiveWriter(true)
	calls := &atomic.Int64{}
	factories := engine.writer.Sources().ProviderFactories
	factories[parser.AgentOpenCode] = storageCountingFactory{factories[parser.AgentOpenCode], calls}
	require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
	require.EqualValues(t, count, calls.Load())
	require.NoError(t, archive.CloseConnections(t.Context()))
	require.NoError(t, archive.Reopen())
	var reads atomic.Int32
	reader := archive.Reader().(interface {
		Conn(context.Context) (*sql.Conn, error)
	})
	var conns []*sql.Conn
	for range 4 {
		conn, err := reader.Conn(t.Context())
		require.NoError(t, err)
		conns = append(conns, conn)
		require.NoError(t, conn.Raw(func(raw any) error {
			raw.(interface {
				RegisterAuthorizer(func(int, string, string, string) int)
			}).RegisterAuthorizer(func(op int, table, column, _ string) int {
				if op == sqlite3.SQLITE_READ && table == "sessions" && column == "file_size" {
					reads.Add(1)
				}
				return sqlite3.SQLITE_OK
			})
			return nil
		}))
	}
	for _, conn := range conns {
		require.NoError(t, conn.Close())
	}
	require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
	require.EqualValues(t, count, calls.Load())
	readCount := reads.Load()
	require.Positive(t, readCount)
	if count != 6 {
		return readCount
	}
	raw, err := os.ReadFile(changedPart)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(changedPart, []byte(strings.Replace(string(raw), "original", "longer changed text", 1)), 0o600))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	require.EqualValues(t, count+1, calls.Load())
	require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
	require.EqualValues(t, count+1, calls.Load())
	return readCount
}

func TestOpenCodeStorageRestartDetectsChangesWithMismatchedIDs(t *testing.T) {
	for _, tc := range []struct {
		name, sessionFile, messageFile string
	}{
		{"message", "ses.json", "renamed.json"},
		{"session", "renamed.json", "msg.json"},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restart=%t", tc.name, restart), func(t *testing.T) {
				root := t.TempDir()
				part := filepath.Join(root, "storage", "part", "msg", "part.json")
				for path, contents := range map[string]string{
					filepath.Join(root, "storage", "session", "global", tc.sessionFile): `{"id":"ses","directory":"/workspace/app","time":{"created":1704067200000}}`,
					filepath.Join(root, "storage", "message", "ses", tc.messageFile):    `{"id":"msg","sessionID":"ses","role":"assistant","time":{"created":1704067201000}}`,
					part: `{"id":"part","sessionID":"ses","messageID":"msg","type":"text","text":"original","time":{"created":1704067201000}}`,
				} {
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
					require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
				}
				archive := openTestDB(t)
				cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}, Machine: "local"}
				first := NewEngine(t.Context(), archive, cfg)
				t.Cleanup(first.Close)
				require.Equal(t, 1, first.SyncAll(t.Context(), nil).Synced)
				engine := first
				if restart {
					first.Close()
					engine = NewEngine(t.Context(), archive, cfg)
					t.Cleanup(engine.Close)
					require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
				}
				raw, err := os.ReadFile(part)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(part, []byte(strings.Replace(string(raw), "original", "changed content", 1)), 0o600))
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
				rows, err := archive.GetMessages(t.Context(), "opencode:ses", 0, 10, true)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, "changed content", rows[0].Content)
			})
		}
	}
}

func TestOpenCodeStorageTrashedStaleRow(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for path, contents := range map[string]string{
		filepath.Join(root, "storage", "session", "global", "ses.json"): `{"id":"ses","directory":"/workspace/app","time":{"created":1704067200000}}`,
		filepath.Join(root, "storage", "message", "ses", "msg.json"):    `{"id":"msg","sessionID":"ses","role":"assistant","time":{"created":1704067201000}}`,
		filepath.Join(root, "storage", "part", "msg", "part.json"):      `{"id":"part","sessionID":"ses","messageID":"msg","type":"text","text":"original","time":{"created":1704067201000}}`,
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	}
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	calls := &atomic.Int64{}
	factories := engine.writer.Sources().ProviderFactories
	factories[parser.AgentOpenCode] = storageCountingFactory{factories[parser.AgentOpenCode], calls}
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, archive.SoftDeleteSession(t.Context(), "opencode:ses"))
	require.NoError(t, archive.SetSessionDataVersion(t.Context(), "opencode:ses", db.CurrentDataVersion()-1))
	before := calls.Load()
	require.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
	require.Equal(t, before, calls.Load())
	path := filepath.Join(root, "storage", "session", "global", "ses.json")
	snapshot, err := archive.LoadSourceFreshnessSnapshot(t.Context(), []parser.AgentType{parser.AgentOpenCode}, []string{path})
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), sourcefile.StorageGateSnapshotKey{}, snapshot)
	// A restore can land after the sync pass takes its snapshot.
	restored, err := archive.RestoreSession(t.Context(), "opencode:ses")
	require.NoError(t, err)
	require.EqualValues(t, 1, restored)
	require.False(t, engine.files.ProviderFreshDigestSourceCurrentInDB(ctx, parser.AgentOpenCode, path))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	require.Greater(t, calls.Load(), before)
}
