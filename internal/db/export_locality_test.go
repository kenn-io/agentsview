package db

import (
	"encoding/base64"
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
		assert.Equal(t, "unknown", change.Locality)
	}
	for _, id := range []string{"a", "b"} {
		stream, err := streamSession(t, d, ConversationSessionOptions{SessionID: id, Locality: true})
		require.NoError(t, err)
		assert.Equal(t, "unknown", stream.header.Locality)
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
		{strings.ToUpper(other), host, "foreign"},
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

func TestLocalityConversationCursorBinding(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const other = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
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
	data, err := base64.RawURLEncoding.DecodeString(plain.NextCursor)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "locality")
	with, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true, Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, with.NextCursor)
	checkpoint, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true})
	require.NoError(t, err)
	require.NotEmpty(t, checkpoint.Checkpoint)

	tests := []struct {
		name       string
		cursor     string
		checkpoint string
		locality   bool
		setup      func()
		wantErr    bool
	}{
		{name: "plain walk stays plain", cursor: plain.NextCursor},
		{name: "same identities", cursor: with.NextCursor, locality: true},
		{name: "locality enabled midway", cursor: plain.NextCursor, locality: true, wantErr: true},
		{name: "locality disabled midway", cursor: with.NextCursor, wantErr: true},
		{name: "reporting machine changed", cursor: with.NextCursor, locality: true, setup: func() { d.SetReportingMachine(other) }, wantErr: true},
		{name: "checkpoint reporting machine changed", checkpoint: checkpoint.Checkpoint, locality: true, setup: func() { d.SetReportingMachine(other) }, wantErr: true},
		{name: "checkpoint installation changed", checkpoint: checkpoint.Checkpoint, locality: true, setup: func() { require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", other)) }, wantErr: true},
		{name: "checkpoint locality disabled", checkpoint: checkpoint.Checkpoint},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d.SetReportingMachine(host)
			require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", host))
			if tc.setup != nil {
				tc.setup()
			}
			page, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: tc.locality, Limit: 1, Cursor: tc.cursor, Checkpoint: tc.checkpoint})
			if tc.wantErr {
				require.ErrorIs(t, err, ErrConversationReconciliationRequired)
				return
			}
			require.NoError(t, err)
			if tc.checkpoint != "" {
				return
			}
			require.NotEmpty(t, page.Changes)
			if tc.locality {
				assert.Equal(t, "local", page.Changes[0].Locality)
			} else {
				assert.Empty(t, page.Changes[0].Locality)
			}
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
