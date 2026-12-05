package db

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExportLocality(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const foreign = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const reporting = "cccccccccccccccccccccccccccccccc"
	d := testSessionExportDB(t)
	ctx := t.Context()
	require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", host))
	require.NoError(t, d.SetSyncState(ctx, "machine_origin:remote", foreign))
	d.SetReportingMachine(reporting)
	expected := map[string]string{"a": "foreign", "b": "foreign", "reporting": "local"}
	for _, s := range []Session{
		{ID: "a", Machine: "local", Agent: "claude"},
		{ID: "b", Machine: "remote", Agent: "claude", ParentSessionID: Ptr("reporting"), RelationshipType: "subagent"},
		{ID: "reporting", Machine: reporting, Agent: "claude"},
	} {
		insertExportSession(t, d, s)
		require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: s.ID, Role: "user", Content: "hello", SourceUUID: "message"}}))
	}
	pages, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{Locality: true, Filter: SessionFilter{IncludeChildren: true}, Limit: 1})
	require.NoError(t, err)
	rows := map[string]string{}
	for _, page := range pages {
		for _, row := range page.Rows {
			rows[row.ID] = row.Locality
		}
	}
	assert.Equal(t, expected, rows)
	plain, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Limit: 1})
	require.NoError(t, err)
	with, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Limit: 1, Locality: true})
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
		with, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Limit: 1, Cursor: with.NextCursor, Locality: true})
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
	changes, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: with.Checkpoint, Locality: true})
	require.NoError(t, err)
	require.NotEmpty(t, changes.Changes)
	for _, change := range changes.Changes {
		assert.Equal(t, map[string]string{"a": "foreign", "b": "unknown"}[change.SessionID], change.Locality)
	}
	for _, id := range []string{"a", "b"} {
		stream, err := streamSession(t, d, ConversationSessionOptions{SessionID: id, Locality: true})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"a": "foreign", "b": "unknown"}[id], stream.header.Locality)
	}
}

func TestLocalityRecordedDevices(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const device = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, source := range []string{"archive", "filesystem"} {
		t.Run(source, func(t *testing.T) {
			d := testSessionExportDB(t)
			ctx := t.Context()
			require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", host))
			d.SetReportingMachine(host)
			insertExportSession(t, d, Session{ID: "imported", Machine: device, Agent: "claude"})
			if source == "archive" {
				_, err := d.getWriter().ExecContext(ctx, `INSERT INTO archive_source_bindings VALUES('archive',?,'root','source','manifest')`, device)
				require.NoError(t, err)
				_, err = d.getWriter().ExecContext(ctx, `INSERT INTO archive_session_provenance VALUES('imported','archive',?,'root','source','manifest','native')`, device)
				require.NoError(t, err)
			} else {
				_, err := d.getWriter().ExecContext(ctx, `INSERT INTO raw_archive_roots VALUES('root',?,?,'claude','/root','configured')`, device, device)
				require.NoError(t, err)
			}
			page, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Locality: true})
			require.NoError(t, err)
			require.Len(t, page.Rows, 1)
			assert.Equal(t, "foreign", page.Rows[0].Locality)
		})
	}
}

func TestMachineLocality(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const other = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	ids := machineIdentities{local: host, aliases: map[string]string{"remote": other, "adopted": host}}
	for _, tc := range []struct{ machine, host, want string }{
		{"local", host, "local"},
		{host, host, "local"},
		{"adopted", host, "local"},
		{strings.ToUpper(host), host, "local"},
		{strings.ToUpper(other), host, "unknown"},
		{other, other, "local"},
		{"remote", host, "foreign"},
		{"local", "", "unknown"},
		{"old-host", host, "unknown"},
	} {
		t.Run(tc.machine+"/"+tc.want, func(t *testing.T) { assert.Equal(t, tc.want, ids.locality("claude", tc.machine, "archive", tc.host)) })
	}
	assert.Equal(t, "unknown", (machineIdentities{}).locality("claude", "local", "archive", host))
	for _, agent := range []string{"codex-cloud", "chatgpt", "claude-ai", "gemini-apps", "grok-web"} {
		assert.Equal(t, "unknown", ids.locality(agent, "local", "archive", host), agent)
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
			d := testSessionExportDB(t)
			ctx := t.Context()
			require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", host))
			d.SetReportingMachine(host)
			insertExportSession(t, d, Session{ID: "imported", Machine: device, Agent: "claude"})
			require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "imported", Role: "user", Content: "hello", SourceUUID: "message"}}))
			for _, table := range tc.tables {
				_, err := d.getWriter().ExecContext(ctx, "DROP TABLE "+table)
				require.NoError(t, err)
			}
			page, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Locality: true})
			require.NoError(t, err)
			require.Len(t, page.Rows, 1)
			assert.Equal(t, "unknown", page.Rows[0].Locality)
			changes, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
			require.NoError(t, err)
			require.NotEmpty(t, changes.Changes)
		})
	}
}
