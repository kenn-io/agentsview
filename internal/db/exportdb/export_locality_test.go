package exportdb

import (
	"encoding/json/v2"
	"testing"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/conversationdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestExportLocality(t *testing.T) {
	t.Parallel()
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const foreign = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const reporting = "cccccccccccccccccccccccccccccccc"
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", host))
	require.NoError(t, d.SetSyncState(ctx, "machine_origin:remote", foreign))
	d.SetReportingMachine(reporting)
	expected := map[string]string{"a": "foreign", "b": "foreign", "reporting": "local"}
	for _, s := range []db.Session{
		{ID: "a", Machine: "local", Agent: "claude"},
		{ID: "b", Machine: "remote", Agent: "claude", ParentSessionID: coretest.Ptr("reporting"), RelationshipType: "subagent"},
		{ID: "reporting", Machine: reporting, Agent: "claude"},
	} {
		coretest.InsertExportSession(t, d.DB, s)
		require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: s.ID, Role: "user", Content: "hello", SourceUUID: "message"}}))
	}
	pages, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{Locality: true, Filter: db.SessionFilter{IncludeChildren: true}, Limit: 1})
	require.NoError(t, err)
	rows := map[string]string{}
	for _, page := range pages {
		for _, row := range page.Rows {
			rows[row.ID] = row.Locality
		}
	}
	assert.Equal(t, expected, rows)
	plain, err := conversationdb.New(d.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{Limit: 1})
	require.NoError(t, err)
	with, err := conversationdb.New(d.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{Limit: 1, Locality: true})
	require.NoError(t, err)
	encoded, err := json.Marshal(plain)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), `"locality"`)
	seen := map[string]bool{}
	for {
		for _, change := range with.Changes {
			assert.Equal(t, expected[change.SessionID], change.Locality)
			seen[change.SessionID] = true
		}
		if with.NextCursor == "" {
			break
		}
		with, err = conversationdb.New(d.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{Limit: 1, Cursor: with.NextCursor, Locality: true})
		require.NoError(t, err)
	}
	assert.Len(t, seen, len(expected))
	for id, want := range expected {
		stream, err := streamSession(t, d, ConversationSessionOptions{SessionID: id, Locality: true})
		require.NoError(t, err)
		assert.Equal(t, want, stream.header.Locality)
	}
	require.NoError(t, d.SoftDeleteSession(ctx, "a"))
	require.NoError(t, d.DeleteSession(ctx, "b"))
	changes, err := conversationdb.New(d.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{Checkpoint: with.Checkpoint, Locality: true})
	require.NoError(t, err)
	require.NotEmpty(t, changes.Changes)
	deleted := map[string]string{}
	for _, change := range changes.Changes {
		deleted[change.SessionID] = change.Locality
	}
	assert.Equal(t, map[string]string{"a": "unknown", "b": "unknown"}, deleted)
	for _, id := range []string{"a", "b"} {
		stream, err := streamSession(t, d, ConversationSessionOptions{SessionID: id, Locality: true})
		require.NoError(t, err)
		assert.Equal(t, "unknown", stream.header.Locality)
	}
}

func TestLocalityRecordedDevices(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const device = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, source := range []string{"archive", "filesystem"} {
		t.Run(source, func(t *testing.T) {
			d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
			ctx := t.Context()
			d.SetReportingMachine(host)
			coretest.InsertExportSession(t, d.DB, db.Session{ID: "imported", Machine: device, Agent: "claude"})
			if source == "archive" {
				_, err := d.Writer().ExecContext(ctx, `INSERT INTO archive_source_bindings VALUES('archive',?,'root','source','manifest')`, device)
				require.NoError(t, err)
				_, err = d.Writer().ExecContext(ctx, `INSERT INTO archive_session_provenance VALUES('imported','archive',?,'root','source','manifest','native')`, device)
				require.NoError(t, err)
			} else {
				_, err := d.Writer().ExecContext(ctx, `INSERT INTO raw_archive_roots VALUES('root',?,?,'claude','/root','configured')`, device, device)
				require.NoError(t, err)
			}
			page, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Locality: true})
			require.NoError(t, err)
			require.Len(t, page.Rows, 1)
			assert.Equal(t, "foreign", page.Rows[0].Locality)
		})
	}
}

func TestLocalityMissingSourceTables(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const device = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, tc := range []struct {
		name   string
		tables []string
	}{
		{"provenance", []string{"archive_session_provenance"}},
		{"roots", []string{"raw_archive_roots"}},
		{"both", []string{"archive_session_provenance", "raw_archive_roots"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := coretest.TestSessionExportDB(t)
			ctx := t.Context()
			d.SetReportingMachine(host)
			coretest.InsertExportSession(t, d, db.Session{ID: "imported", Machine: device, Agent: "claude"})
			require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "imported", Role: "user", Content: "hello", SourceUUID: "message"}}))
			for _, table := range tc.tables {
				_, err := d.Writer().ExecContext(ctx, "DROP TABLE "+table)
				require.NoError(t, err)
			}
			readerCore, err := db.OpenReadOnly(ctx, d.Path())
			reader := New(analyticsdb.New(usagedb.New(readerCore)))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			reader.SetReportingMachine(host)
			page, err := reader.ExportSessionSummaries(ctx, SessionExportOptions{Locality: true})
			require.NoError(t, err)
			require.Len(t, page.Rows, 1)
			assert.Equal(t, "unknown", page.Rows[0].Locality)
		})
	}
}
