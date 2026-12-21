package rawwatch

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawupload"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

func TestAntigravityCLIAuditCapturesUpdatedSummaries(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	primary := filepath.Join(root, "conversations", id+".db")
	require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0o700))
	db, err := sql.Open("sqlite3", primary)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TABLE steps (idx INTEGER PRIMARY KEY)`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	summaries, err := sql.Open("sqlite3", filepath.Join(root, "conversation_summaries.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, summaries.Close()) })
	_, err = summaries.ExecContext(t.Context(), `PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT NOT NULL, workspace_uris TEXT NOT NULL, parent_conversation_id TEXT NOT NULL DEFAULT '', app_data_dir TEXT NOT NULL DEFAULT ''); INSERT INTO conversation_summaries VALUES (?, 'First title', '[]', '', '')`, id)
	require.NoError(t, err)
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
	_, err = summaries.ExecContext(t.Context(), `UPDATE conversation_summaries SET title = 'Updated title' WHERE conversation_id = ?`, id)
	require.NoError(t, err)
	require.NoError(t, worker.AuditAll(t.Context()))
	require.Equal(t, 2, transport.commitCalls)
	var found bool
	for _, head := range transport.metadata.heads {
		manifest := transport.metadata.manifests[head.ManifestID]
		for _, entry := range manifest.Manifest.Entries {
			if entry.Path != "conversation_summaries.db" {
				continue
			}
			var data bytes.Buffer
			for _, object := range entry.Objects {
				_, err = transport.objects.CopyObject(t.Context(), backfillIdentity.TenantID, object, &data)
				require.NoError(t, err)
			}
			copyPath := filepath.Join(t.TempDir(), "summaries.db")
			require.NoError(t, os.WriteFile(copyPath, data.Bytes(), 0o600))
			copyDB, err := sql.Open("sqlite3", copyPath)
			require.NoError(t, err)
			var title string
			err = copyDB.QueryRowContext(t.Context(), `SELECT title FROM conversation_summaries WHERE conversation_id = ?`, id).Scan(&title)
			require.NoError(t, err)
			require.NoError(t, copyDB.Close())
			assert.Equal(t, "Updated title", title)
			found = true
		}
	}
	assert.True(t, found, "the audited manifest must include the summaries database")
}

func TestAntigravityCLIWorkerWALUpdatesOneSource(t *testing.T) {
	root := t.TempDir()
	primary := filepath.Join(root, "conversations", "11111111-2222-3333-4444-555555555551.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0o700))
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
}

func TestAntigravityCLIAuditOmissionKeepsArchivedSource(t *testing.T) {
	root := t.TempDir()
	primary := filepath.Join(root, "implicit", "11111111-2222-3333-4444-555555555551.pb")
	require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0o700))
	require.NoError(t, os.WriteFile(primary, []byte("synthetic placeholder"), 0o600))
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
	require.NoError(t, os.WriteFile(outside, []byte("outside"), 0o600))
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
	primary := filepath.Join(root, "implicit", "11111111-2222-3333-4444-555555555551.pb")
	require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0o700))
	require.NoError(t, os.WriteFile(primary, []byte("synthetic placeholder"), 0o600))
	history := filepath.Join(root, "history.jsonl")
	require.NoError(t, os.WriteFile(history, []byte(`{"conversationId":"11111111-2222-3333-4444-555555555551","display":"first","timestamp":1}`+"\n"), 0o600))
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
	require.NoError(t, os.WriteFile(history, []byte(`{"conversationId":"11111111-2222-3333-4444-555555555551","display":"second","timestamp":2}`+"\n"), 0o600))
	require.NoError(t, worker.HandleBatch(t.Context(), syncpkg.WatchBatch{Paths: []string{history}}))
	assert.Equal(t, 1, transport.commitCalls)
	require.NoError(t, worker.AuditAll(t.Context()))
	assert.Equal(t, 2, transport.commitCalls)
}
