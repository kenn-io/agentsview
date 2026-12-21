package rawwatch

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawupload"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

func TestAntigravityCLIWorkerWALUpdatesOneSource(t *testing.T) {
	root := t.TempDir()
	primary := filepath.Join(root, "conversations", "11111111-2222-3333-4444-555555555551.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0700))
	writer, err := sql.Open("sqlite3", primary)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	_, err = writer.ExecContext(t.Context(), `PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE items(value TEXT); INSERT INTO items VALUES ('first');`)
	require.NoError(t, err)
	store, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "checkpoint.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.SetDevice(t.Context(), "device-a"))
	provider, ok := parser.NewProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	capturer := rawcapture.New(store)
	transport := newBackfillCustody(t)
	worker := NewWorker([]parser.Provider{provider}, capturer, NewAuditor(store, capturer, 16), rawupload.New(store, transport, "device-a"))
	require.NoError(t, worker.HandleBatch(t.Context(), syncpkg.WatchBatch{Paths: []string{primary + "-wal"}}))
	assert.Equal(t, 1, transport.commitCalls)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO items VALUES ('second')`)
	require.NoError(t, err)
	require.NoError(t, worker.HandleBatch(t.Context(), syncpkg.WatchBatch{Paths: []string{primary + "-wal"}}))
	assert.Equal(t, 2, transport.commitCalls)
	raw, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, raw.Sources, 1)
	assert.Equal(t, primary, raw.Sources[0].Key)
}

func TestAntigravityCLIAuditOmissionKeepsArchivedSource(t *testing.T) {
	root := t.TempDir()
	primary := filepath.Join(root, "conversations", "11111111-2222-3333-4444-555555555551.pb")
	require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0700))
	require.NoError(t, os.WriteFile(primary, []byte("synthetic placeholder"), 0600))
	store, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "checkpoint.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	provider, ok := parser.NewProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	capturer := rawcapture.New(store)
	raw, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, raw.Sources, 1)
	_, err = capturer.Capture(t.Context(), provider, raw.Sources[0])
	require.NoError(t, err)
	outside := filepath.Join(t.TempDir(), "external.pb")
	require.NoError(t, os.WriteFile(outside, []byte("outside"), 0600))
	require.NoError(t, os.Remove(primary))
	require.NoError(t, os.Symlink(outside, primary))
	auditor := NewAuditor(store, capturer, 16)
	t.Cleanup(auditor.Close)
	result, err := auditor.AuditProviderFull(t.Context(), provider)
	require.NoError(t, err)
	assert.False(t, result.Complete)
	assert.Zero(t, result.Tombstoned)
}

func TestAntigravityCLIWorkerDefersSharedFiles(t *testing.T) {
	root := t.TempDir()
	primary := filepath.Join(root, "conversations", "11111111-2222-3333-4444-555555555551.pb")
	require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0700))
	require.NoError(t, os.WriteFile(primary, []byte("synthetic placeholder"), 0600))
	history := filepath.Join(root, "history.jsonl")
	require.NoError(t, os.WriteFile(history, []byte("first\n"), 0600))
	store, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "checkpoint.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.SetDevice(t.Context(), "device-a"))
	provider, ok := parser.NewProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	capturer := rawcapture.New(store)
	transport := newBackfillCustody(t)
	auditor := NewAuditor(store, capturer, 128)
	t.Cleanup(auditor.Close)
	worker := NewWorker([]parser.Provider{provider}, capturer, auditor, rawupload.New(store, transport, "device-a"))
	require.NoError(t, worker.HandleBatch(t.Context(), syncpkg.WatchBatch{Paths: []string{primary}}))
	require.Equal(t, 1, transport.commitCalls)
	require.NoError(t, os.WriteFile(history, []byte("second\n"), 0600))
	require.NoError(t, worker.HandleBatch(t.Context(), syncpkg.WatchBatch{Paths: []string{history}}))
	assert.Equal(t, 1, transport.commitCalls)
	require.NoError(t, worker.AuditAll(t.Context()))
	assert.Equal(t, 2, transport.commitCalls)
}

func TestAntigravityCLIAuditPBToDB(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"brain", "cache", "implicit"} {
		require.NoError(t, os.Mkdir(filepath.Join(root, dir), 0700))
	}
	pb := filepath.Join(root, "conversations", "11111111-2222-3333-4444-555555555551.pb")
	require.NoError(t, os.MkdirAll(filepath.Dir(pb), 0700))
	require.NoError(t, os.WriteFile(pb, []byte("synthetic placeholder"), 0600))
	store, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "checkpoint.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	provider, ok := parser.NewProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	capturer := rawcapture.New(store)
	auditor := NewAuditor(store, capturer, 128)
	t.Cleanup(auditor.Close)
	_, err = auditor.AuditProviderFull(t.Context(), provider)
	require.NoError(t, err)
	dbPath := strings.TrimSuffix(pb, ".pb") + ".db"
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TABLE items(value TEXT); INSERT INTO items VALUES ('synthetic');`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	result, err := auditor.AuditProviderFull(t.Context(), provider)
	require.NoError(t, err)
	assert.True(t, result.Complete)
	sources, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, sources.Sources, 1)
	require.Equal(t, dbPath, sources.Sources[0].Key)
	captured, err := capturer.Capture(t.Context(), provider, sources.Sources[0])
	require.NoError(t, err)
	assert.Equal(t, rawcapture.StatusUnchanged, captured.Status)
}
