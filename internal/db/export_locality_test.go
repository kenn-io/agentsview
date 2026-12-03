package db

import (
	"crypto/hmac"
	"crypto/sha256"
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
	_, err := d.getWriter().ExecContext(ctx, `INSERT OR REPLACE INTO pg_sync_state(key,value) VALUES ('artifact_local_installation_id',?),('machine_origin:remote',?)`, host, foreign)
	require.NoError(t, err)
	d.SetReportingMachine(reporting)
	expected := map[string]string{"a": "foreign", "b": "foreign", "c": "unknown", "d": "unknown", "cloud": "unknown", "reporting": "local"}
	for _, s := range []Session{
		{ID: "a", Machine: "local", Agent: "claude"},
		{ID: "b", Machine: "remote", Agent: "claude"},
		{ID: "c", Machine: "old-host", Agent: "claude"},
		{ID: "d", Machine: "", Agent: "claude"},
		{ID: "cloud", Machine: "local", Agent: "codex-cloud"},
		{ID: "reporting", Machine: reporting, Agent: "claude"},
	} {
		insertExportSession(t, d, s)
		require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: s.ID, Role: "user", Content: "hello", SourceUUID: "message"}}))
	}
	_, err = d.getWriter().ExecContext(ctx, `UPDATE sessions SET machine = '' WHERE id = 'd'`)
	require.NoError(t, err)
	pages, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{Locality: true, Limit: 1})
	require.NoError(t, err)
	for _, page := range pages {
		for _, row := range page.Rows {
			assert.Equal(t, expected[row.ID], row.Locality)
		}
	}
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
	assert.Len(t, seen, 6)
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
		{"local", strings.ToUpper(host), "local"},
		{strings.ToUpper(host), host, "local"},
		{strings.ToUpper(other), host, "foreign"},
		{"remote", host, "foreign"},
		{"old-host", host, "unknown"},
		{"", host, "unknown"},
		{"local", "", "unknown"},
	} {
		t.Run(tc.machine+"/"+tc.want, func(t *testing.T) { assert.Equal(t, tc.want, ids.locality("claude", tc.machine, "archive", tc.host)) })
	}
	assert.Equal(t, "unknown", (machineIdentities{}).locality("claude", "local", "archive", host))
	for _, agent := range []string{"codex-cloud", "chatgpt", "claude-ai", "gemini-apps", "grok-web"} {
		assert.Equal(t, "unknown", ids.locality(agent, "local", "archive", host), agent)
	}
}

func TestLocalityPositions(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	d := testSessionExportDB(t)
	ctx := t.Context()
	require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", host))
	d.SetReportingMachine(host)
	for _, id := range []string{"a", "b"} {
		insertExportSession(t, d, Session{ID: id, Machine: "local", Agent: "claude"})
		require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: id, Role: "user", Content: "hello", SourceUUID: "message"}}))
	}
	plain, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 1})
	require.NoError(t, err)
	with, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Locality: true, Limit: 1})
	require.NoError(t, err)
	position, err := d.decodeSessionExportCursor(with.NextCursor)
	require.NoError(t, err)
	assert.NotZero(t, position.SchemaVersion)
	_, err = d.ExportSessionSummaries(ctx, SessionExportOptions{Locality: true, Cursor: plain.NextCursor})
	require.ErrorIs(t, err, ErrSessionExportCursorReset)
	_, err = d.ExportSessionSummaries(ctx, SessionExportOptions{Cursor: with.NextCursor})
	require.ErrorIs(t, err, ErrSessionExportCursorReset)
	next, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Locality: true, Cursor: with.NextCursor})
	require.NoError(t, err)
	assert.Equal(t, "local", next.Rows[0].Locality)
}

func TestLocalitySessionOriginDuringWalk(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const remote = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, tc := range []struct {
		name, machine string
		wantReset     bool
	}{{"relevant", "peer", true}, {"unrelated", "other", false}} {
		t.Run(tc.name, func(t *testing.T) {
			d := testSessionExportDB(t)
			ctx := t.Context()
			d.SetReportingMachine(host)
			for _, id := range []string{"a", "b"} {
				insertExportSession(t, d, Session{ID: id, Machine: "peer", Agent: "claude"})
			}
			page, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Locality: true, Limit: 1})
			require.NoError(t, err)
			require.NotEmpty(t, page.NextCursor)
			require.NoError(t, d.RecordRemoteMachineOrigin(ctx, tc.machine, remote))
			_, err = d.ExportSessionSummaries(ctx, SessionExportOptions{Locality: true, Limit: 1, Cursor: page.NextCursor})
			if tc.wantReset {
				require.ErrorIs(t, err, ErrSessionExportCursorReset)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestSessionExportCursorRejectsUnknownFields(t *testing.T) {
	d := testSessionExportDB(t)
	data := []byte(`{"database_id":"archive","filters":{},"order":"future","watermark":"","last_activity_at":"","last_id":"","limit":1,"future":true}`)
	mac := hmac.New(sha256.New, d.cursorSecret)
	_, err := mac.Write(data)
	require.NoError(t, err)
	cursor := base64.RawURLEncoding.EncodeToString(data) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	_, err = d.decodeSessionExportCursor(cursor)
	require.ErrorIs(t, err, ErrInvalidCursor)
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
	data, err = base64.RawURLEncoding.DecodeString(with.NextCursor)
	require.NoError(t, err)
	var position conversationPosition
	require.NoError(t, json.Unmarshal(data, &position))
	assert.Equal(t, 2, position.Version)
	plainCheckpoint, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	withCheckpoint, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true})
	require.NoError(t, err)
	for _, tc := range []struct {
		encoded string
		version int
	}{{plainCheckpoint.Checkpoint, 1}, {withCheckpoint.Checkpoint, 2}} {
		data, err := base64.RawURLEncoding.DecodeString(tc.encoded)
		require.NoError(t, err)
		var position conversationPosition
		require.NoError(t, json.Unmarshal(data, &position))
		assert.Equal(t, tc.version, position.Version)
	}

	tests := []struct {
		name     string
		cursor   string
		locality bool
		setup    func()
		wantErr  bool
	}{
		{name: "plain walk stays plain", cursor: plain.NextCursor},
		{name: "same identities", cursor: with.NextCursor, locality: true},
		{name: "locality enabled midway", cursor: plain.NextCursor, locality: true, wantErr: true},
		{name: "locality disabled midway", cursor: with.NextCursor, wantErr: true},
		{name: "reporting machine changed", cursor: with.NextCursor, locality: true, setup: func() { d.SetReportingMachine(other) }, wantErr: true},
		{name: "local installation changed", cursor: with.NextCursor, locality: true, setup: func() {
			require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", other))
		}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d.SetReportingMachine(host)
			require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", host))
			if tc.setup != nil {
				tc.setup()
			}
			page, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: tc.locality, Limit: 1, Cursor: tc.cursor})
			if tc.wantErr {
				require.ErrorIs(t, err, ErrConversationReconciliationRequired)
				return
			}
			require.NoError(t, err)
			require.NotEmpty(t, page.Changes)
			if tc.locality {
				assert.Equal(t, "local", page.Changes[0].Locality)
			} else {
				assert.Empty(t, page.Changes[0].Locality)
			}
		})
	}
}

func TestLocalityConversationUnrelatedOriginDuringWalk(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const remote = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	d := testSessionExportDB(t)
	ctx := t.Context()
	require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", host))
	d.SetReportingMachine(host)
	insertExportSession(t, d, Session{ID: "a", Machine: "peer", Agent: "claude"})
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "a", Role: "user", Content: "one", SourceUUID: "one"}, {SessionID: "a", Ordinal: 1, Role: "assistant", Content: "two", SourceUUID: "two"}}))
	page, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true, Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, page.NextCursor)
	require.Equal(t, "unknown", page.Changes[0].Locality)
	complete, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true})
	require.NoError(t, err)
	require.NoError(t, d.RecordRemoteMachineOrigin(ctx, "unrelated", remote))
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true, Limit: 1, Cursor: page.NextCursor})
	require.NoError(t, err)
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true, Checkpoint: complete.Checkpoint})
	require.NoError(t, err)
}

func TestLocalityConversationRelevantOriginDuringWalk(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const remote = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	d := testSessionExportDB(t)
	ctx := t.Context()
	d.SetReportingMachine(host)
	insertExportSession(t, d, Session{ID: "a", Machine: "peer", Agent: "claude"})
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "a", Role: "user", Content: "one", SourceUUID: "one"}, {SessionID: "a", Ordinal: 1, Role: "assistant", Content: "two", SourceUUID: "two"}}))
	page, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true, Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, page.NextCursor)
	require.Equal(t, "unknown", page.Changes[0].Locality)
	require.NoError(t, d.RecordRemoteMachineOrigin(ctx, "peer", remote))
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true, Limit: 1, Cursor: page.NextCursor})
	require.ErrorIs(t, err, ErrConversationReconciliationRequired)
}

func TestExportLocalityMixedFamilies(t *testing.T) {
	const host = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const other = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	d := testSessionExportDB(t)
	ctx := t.Context()
	require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", host))
	d.SetReportingMachine(host)
	for _, session := range []Session{
		{ID: "local-parent", Machine: host, Agent: "claude"},
		{ID: "foreign-child", Machine: other, Agent: "claude", ParentSessionID: Ptr("local-parent"), RelationshipType: "subagent"},
		{ID: "foreign-parent", Machine: other, Agent: "claude"},
		{ID: "local-child", Machine: host, Agent: "claude", ParentSessionID: Ptr("foreign-parent"), RelationshipType: "subagent"},
	} {
		insertExportSession(t, d, session)
	}
	pages, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{Locality: true, Filter: SessionFilter{IncludeChildren: true}, Limit: 1})
	require.NoError(t, err)
	got := map[string]string{}
	for _, page := range pages {
		for _, row := range page.Rows {
			got[row.ID] = row.Locality
		}
	}
	assert.Equal(t, map[string]string{"local-parent": "local", "foreign-child": "foreign", "foreign-parent": "foreign", "local-child": "local"}, got)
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

func TestLocalityCheckpointReportingChange(t *testing.T) {
	const a = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const b = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	d := testSessionExportDB(t)
	ctx := t.Context()
	require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", a))
	require.NoError(t, d.SetSyncState(ctx, "machine_origin:remote", b))
	for _, session := range []Session{{ID: "a", Machine: "local", Agent: "claude"}, {ID: "b", Machine: "remote", Agent: "claude"}} {
		insertExportSession(t, d, session)
		require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: session.ID, Role: "user", Content: "hello", SourceUUID: "message"}}))
	}
	d.SetReportingMachine(a)
	first, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true})
	require.NoError(t, err)
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true, Checkpoint: first.Checkpoint})
	require.NoError(t, err)
	d.SetReportingMachine(b)
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true, Checkpoint: first.Checkpoint})
	require.ErrorIs(t, err, ErrConversationReconciliationRequired)
	fresh, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true})
	require.NoError(t, err)
	require.NotEmpty(t, fresh.Changes)
	for _, change := range fresh.Changes {
		assert.Equal(t, map[string]string{"a": "foreign", "b": "local"}[change.SessionID], change.Locality)
	}
	d.SetReportingMachine(a)
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true, Checkpoint: fresh.Checkpoint})
	require.ErrorIs(t, err, ErrConversationReconciliationRequired)
	fresh, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true})
	require.NoError(t, err)
	require.NotEmpty(t, fresh.Changes)
	for _, change := range fresh.Changes {
		assert.Equal(t, map[string]string{"a": "local", "b": "foreign"}[change.SessionID], change.Locality)
	}
	plain, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true, Checkpoint: plain.Checkpoint})
	require.ErrorIs(t, err, ErrConversationReconciliationRequired)
	require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", b))
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Locality: true, Checkpoint: fresh.Checkpoint})
	require.ErrorIs(t, err, ErrConversationReconciliationRequired)
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: fresh.Checkpoint})
	require.NoError(t, err)
}
