package db

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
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
		assert.Equal(t, "unknown", change.Locality)
	}
	for _, id := range []string{"a", "b"} {
		stream, err := streamSession(t, d, ConversationSessionOptions{SessionID: id, Locality: true})
		require.NoError(t, err)
		assert.Equal(t, "unknown", stream.header.Locality)
	}
}

func TestLocalityRawArchiveDevice(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const device = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	d := testSessionExportDB(t)
	ctx := t.Context()
	require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", host))
	d.SetReportingMachine(host)
	require.NoError(t, d.EnableArchiveOnly(ctx))
	require.NoError(t, d.RegisterRawArchiveDevice(ctx, device, "remote", nil))
	insertExportSession(t, d, Session{ID: "imported", Machine: device, Agent: "claude"})
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "imported", Role: "user", Content: "hello", SourceUUID: "message"}}))
	page, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Locality: true})
	require.NoError(t, err)
	require.Len(t, page.Rows, 1)
	assert.Equal(t, "foreign", page.Rows[0].Locality)
	changes, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true})
	require.NoError(t, err)
	require.NotEmpty(t, changes.Changes)
	for _, change := range changes.Changes {
		assert.Equal(t, "foreign", change.Locality)
	}
	stream, err := streamSession(t, d, ConversationSessionOptions{SessionID: "imported", Locality: true})
	require.NoError(t, err)
	assert.Equal(t, "foreign", stream.header.Locality)
}

func TestStartFoldersWithoutRawArchiveDevices(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", "this-machine"))
	d.SetReportingMachine("this-machine")
	insertExportSession(t, d, Session{ID: "local-session", Machine: "local", Agent: "claude", StartCwd: "/project"})
	_, err := d.getWriter().ExecContext(ctx, `DROP TABLE raw_archive_devices`)
	require.NoError(t, err)
	page, err := d.ExportSessionSummaries(ctx, SessionExportOptions{StartFolders: true})
	require.NoError(t, err)
	require.Len(t, page.Rows, 1)
	assert.Equal(t, "/project", page.Rows[0].StartFolder)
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
		{strings.ToUpper(other), other, "local"},
		{"remote", host, "foreign"},
		{"local", "", "unknown"},
		{"old-host", host, "unknown"},
		{"", host, "unknown"},
	} {
		t.Run(tc.machine+"/"+tc.want, func(t *testing.T) { assert.Equal(t, tc.want, ids.locality("claude", tc.machine, "archive", tc.host)) })
	}
	assert.Equal(t, "unknown", (machineIdentities{}).locality("claude", "local", "archive", host))
	for _, agent := range []string{"codex-cloud", "chatgpt", "claude-ai", "gemini-apps", "grok-web"} {
		assert.Equal(t, "unknown", ids.locality(agent, "local", "archive", host), agent)
	}
}

func TestLocalityConversationContinuation(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	d := testSessionExportDB(t)
	ctx := t.Context()
	require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", host))
	d.SetReportingMachine(host)
	for _, id := range []string{"a", "b"} {
		insertExportSession(t, d, Session{ID: id, Machine: "local", Agent: "claude"})
		require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: id, Role: "user", Content: "hello", SourceUUID: "message"}}))
	}
	plain, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Limit: 1})
	require.NoError(t, err)
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Cursor: plain.NextCursor, Locality: true})
	require.ErrorIs(t, err, ErrConversationReconciliationRequired)
	plain, err = d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: plain.Checkpoint, Locality: true})
	require.ErrorIs(t, err, ErrConversationReconciliationRequired)
	with, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Limit: 1, Locality: true})
	require.NoError(t, err)
	require.NotEmpty(t, with.NextCursor)
	with, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Cursor: with.NextCursor, Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, with.Changes)
	assert.Equal(t, "local", with.Changes[0].Locality)
	with, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true})
	require.NoError(t, err)
	require.NotEmpty(t, with.Checkpoint)
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "a", Ordinal: 1, Role: "user", Content: "new", SourceUUID: "new-message"}}))
	with, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: with.Checkpoint})
	require.NoError(t, err)
	require.NotEmpty(t, with.Changes)
	assert.Equal(t, "local", with.Changes[0].Locality)
}

func TestLocalitySessionContinuation(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	d := testSessionExportDB(t)
	ctx := t.Context()
	require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", host))
	d.SetReportingMachine(host)
	for _, id := range []string{"a", "b"} {
		insertExportSession(t, d, Session{ID: id, Machine: "local", Agent: "claude"})
	}
	for _, version := range []int{0, export.SessionSummaryIDOrderSchemaVersion} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			plain, err := d.ExportSessionSummaries(ctx, SessionExportOptions{SchemaVersion: version, Limit: 1})
			require.NoError(t, err)
			require.NotEmpty(t, plain.NextCursor)
			_, err = d.ExportSessionSummaries(ctx, SessionExportOptions{Cursor: plain.NextCursor, Locality: true})
			require.ErrorIs(t, err, ErrSessionExportCursorReset)
			with, err := d.ExportSessionSummaries(ctx, SessionExportOptions{SchemaVersion: version, Limit: 1, Locality: true})
			require.NoError(t, err)
			require.NotEmpty(t, with.NextCursor)
			with, err = d.ExportSessionSummaries(ctx, SessionExportOptions{Cursor: with.NextCursor, Limit: 1})
			require.NoError(t, err)
			require.NotEmpty(t, with.Rows)
			assert.Equal(t, "local", with.Rows[0].Locality)
		})
	}
}

func TestLocalityRemoteOriginRepublished(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const remote = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	d := testSessionExportDB(t)
	ctx := t.Context()
	d.SetReportingMachine(host)
	insertExportSession(t, d, Session{ID: "remote-session", Machine: "remote", Agent: "claude"})
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "remote-session", Role: "user", Content: "hello", SourceUUID: "message"}}))
	first, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true})
	require.NoError(t, err)
	require.NotEmpty(t, first.Changes)
	assert.Equal(t, "unknown", first.Changes[0].Locality)
	require.NoError(t, d.RecordRemoteMachineOrigin(ctx, "remote", remote))
	next, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true, Checkpoint: first.Checkpoint})
	require.NoError(t, err)
	require.NotEmpty(t, next.Changes)
	for _, change := range next.Changes {
		assert.Equal(t, "remote-session", change.SessionID)
		assert.Equal(t, "foreign", change.Locality)
	}
}
