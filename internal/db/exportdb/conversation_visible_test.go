package exportdb

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/rebuilddb"

	"go.kenn.io/agentsview/internal/db/analyticsdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestConversationVisibleUpgradeRetainsIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "sample-agent"}))
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{{SessionID: "chat", Role: "assistant", Content: "Display and tools", DialogueText: new("Archived dialogue"), SourceUUID: "reply"}}))
	before, err := conversationdb.New(d).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{})
	require.NoError(t, err)
	require.NoError(t, d.Close())
	// The shipped index has stored-text metadata only. Dialogue already exists
	// in the message archive; upgrading must not need its original source file.
	coretest.RemoveVisibleProjectionColumns(t, path)
	reader, err := db.OpenReadOnly(t.Context(), path)
	require.NoError(t, err)
	_, err = conversationdb.New(reader).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{TextMode: "visible"})
	var upgrade *db.SchemaUpgradeRequiredError
	require.ErrorAs(t, err, &upgrade)
	_, err = conversationdb.New(reader).GetConversationMessage(t.Context(), conversationdb.ConversationMessageOptions{TextMode: "visible", DatabaseID: before.DatabaseID, SessionID: "chat", MessageID: before.Changes[0].MessageID, Revision: before.Changes[0].Revision})
	require.ErrorAs(t, err, &upgrade)
	require.NoError(t, reader.Close())

	// A preservation rebuild can copy an older archive before that archive
	// has received a writable open with the newer binary.
	destination := testDB(t)
	require.NoError(t, projectdb.New(destination.DB).CopyArchiveIdentityFrom(t.Context(), path))
	_, err = rebuilddb.New(destination.DB).CopyOrphanedDataFrom(t.Context(), path)
	require.NoError(t, err)
	copied, err := conversationdb.New(destination.DB).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{TextMode: "visible"})
	require.NoError(t, err)
	require.Len(t, copied.Changes, 1)
	assert.Equal(t, before.Changes[0].MessageID, copied.Changes[0].MessageID)
	copiedBody, err := conversationdb.New(destination.DB).GetConversationMessage(t.Context(), conversationdb.ConversationMessageOptions{TextMode: "visible", DatabaseID: copied.DatabaseID, SessionID: "chat", MessageID: copied.Changes[0].MessageID, Revision: copied.Changes[0].Revision})
	require.NoError(t, err)
	require.NotNil(t, copiedBody.Text)
	assert.Equal(t, "Archived dialogue", *copiedBody.Text)

	legacy, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, route := range []string{"changes", "session", "message"} {
		for _, writable := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/writable=%t", route, writable), func(t *testing.T) {
				ctx := t.Context()
				copyPath := filepath.Join(t.TempDir(), "archive.db")
				require.NoError(t, os.WriteFile(copyPath, legacy, 0o600))
				d, err := db.OpenDaemonWithProgress(ctx, copyPath, config.ArchiveContentFull, nil)
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, d.Close()) })
				require.True(t, d.DeferredMaintenancePending())
				reader, err := db.OpenReadOnly(ctx, copyPath)
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, reader.Close()) })
				target := New(analyticsdb.New(usagedb.New(reader)))
				if writable {
					target = New(analyticsdb.New(usagedb.New(d)))
				}
				switch route {
				case "changes":
					visible, err := conversationdb.New(target.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{TextMode: "visible"})
					if !writable {
						require.ErrorIs(t, err, conversationdb.ErrConversationInitializationRequired)
						_, err = conversationdb.New(reader).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{})
						require.NoError(t, err)
						return
					}
					require.NoError(t, err)
					require.Len(t, visible.Changes, 1)
					change := visible.Changes[0]
					assert.Equal(t, before.Changes[0].MessageID, change.MessageID)
					assert.Empty(t, change.Gap)
					digest := sha256.Sum256([]byte("Archived dialogue"))
					assert.Equal(t, hex.EncodeToString(digest[:]), change.Digest)
					assert.EqualValues(t, len("Archived dialogue"), change.TextBytes)
					readVisible, err := conversationdb.New(reader).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{TextMode: "visible"})
					require.NoError(t, err)
					require.Len(t, readVisible.Changes, 1)
					assert.Equal(t, change, readVisible.Changes[0])
				case "session":
					var records []any
					err = target.ExportConversationSession(ctx, ConversationSessionOptions{SessionID: "chat", TextMode: "visible"}, func(record any) error {
						records = append(records, record)
						return nil
					})
					if !writable {
						require.ErrorIs(t, err, conversationdb.ErrConversationInitializationRequired)
						assert.Empty(t, records)
						return
					}
					require.NoError(t, err)
					require.Len(t, records, 4)
					message, ok := records[1].(ConversationSessionChange)
					require.True(t, ok)
					assert.Equal(t, before.Changes[0].MessageID, message.MessageID)
					assert.Empty(t, message.Gap)
					text, ok := records[2].(ConversationSessionText)
					require.True(t, ok)
					assert.Equal(t, "Archived dialogue", text.Text)
				case "message":
					opts := conversationdb.ConversationMessageOptions{TextMode: "visible", DatabaseID: before.DatabaseID, SessionID: "chat", MessageID: before.Changes[0].MessageID, Revision: before.Changes[0].Revision}
					_, err = conversationdb.New(target.DB).GetConversationMessage(ctx, opts)
					if !writable {
						require.ErrorIs(t, err, conversationdb.ErrConversationInitializationRequired)
						return
					}
					require.ErrorIs(t, err, conversationdb.ErrConversationRevisionChanged)
					visible, err := conversationdb.New(reader).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{TextMode: "visible"})
					require.NoError(t, err)
					require.Len(t, visible.Changes, 1)
					opts.Revision = visible.Changes[0].Revision
					body, err := conversationdb.New(reader).GetConversationMessage(ctx, opts)
					require.NoError(t, err)
					require.NotNil(t, body.Text)
					assert.Equal(t, "Archived dialogue", *body.Text)
				}
			})
		}
	}

	d, err = db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	visible, err := conversationdb.New(d).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{TextMode: "visible"})
	require.NoError(t, err)
	require.Len(t, visible.Changes, 1)
	change := visible.Changes[0]
	assert.Equal(t, before.Changes[0].MessageID, change.MessageID)
	body, err := conversationdb.New(d).GetConversationMessage(t.Context(), conversationdb.ConversationMessageOptions{TextMode: "visible", DatabaseID: visible.DatabaseID, SessionID: "chat", MessageID: change.MessageID, Revision: change.Revision})
	require.NoError(t, err)
	require.NotNil(t, body.Text)
	assert.Equal(t, "Archived dialogue", *body.Text)
	require.NoError(t, d.Close())
	d, err = db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	unchanged, err := conversationdb.New(d).ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{TextMode: "visible", Checkpoint: visible.Checkpoint})
	require.NoError(t, err)
	assert.Empty(t, unchanged.Changes)
}

func TestConversationVisibleSessionMachinesAndDisplayNames(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", "installation-a"))
	require.NoError(t, d.SetSyncState(ctx, "machine_alias:oldhost.example", "installation-a"))
	for _, s := range []struct{ id, machine, displayName, sessionName string }{
		{id: "own", machine: "local"},
		{id: "renamed-host", machine: "oldhost.example", sessionName: "Fix the parser"},
		{id: "host-b~chat", machine: "host-b", displayName: "Rotate AKIA" + "7QHWN2DKR4FYPLJM", sessionName: "Source title"},
	} {
		require.NoError(t, d.UpsertSession(ctx, db.Session{ID: s.id, Agent: "codex", Project: "sample", Machine: s.machine}))
		require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE sessions SET display_name=NULLIF(?,''), session_name=NULLIF(?,'') WHERE id=?", s.displayName, s.sessionName, s.id)
			return err
		}))
		require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: s.id, Role: "user", Content: "hello", DialogueText: new("hello"), SourceUUID: "prompt"}}))
	}

	plain, err := conversationdb.New(d.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{TextMode: "visible"})
	require.NoError(t, err)
	wire, err := json.Marshal(plain)
	require.NoError(t, err)
	for _, field := range []string{"local_machine_id", "machine_id", "display_name"} {
		assert.NotContains(t, string(wire), field, "a consumer that does not ask keeps the existing shape")
	}

	options := conversationdb.ConversationExportOptions{TextMode: "visible", Machines: true, DisplayNames: true}
	page, err := conversationdb.New(d.DB).ExportConversationChanges(ctx, options)
	require.NoError(t, err)
	assert.Equal(t, "installation-a", page.LocalMachineID)
	type sessionFields struct{ machine, name string }
	got := map[string]sessionFields{}
	for _, change := range page.Changes {
		if change.Type == "message" {
			require.NotNil(t, change.Session)
			got[change.SessionID] = sessionFields{change.Session.MachineID, change.Session.DisplayName}
		}
	}
	assert.Equal(t, map[string]sessionFields{
		"own":          {machine: "installation-a"},
		"renamed-host": {machine: "installation-a", name: "Fix the parser"},
		"host-b~chat":  {machine: "host-b", name: "Rotate AKIA…PLJM"},
	}, got)

	var header ConversationSessionHeader
	require.NoError(t, d.ExportConversationSession(ctx, ConversationSessionOptions{TextMode: "visible", SessionID: "host-b~chat", Locality: true, Machines: true, DisplayNames: true}, func(record any) error {
		if h, ok := record.(ConversationSessionHeader); ok {
			header = h
		}
		return nil
	}))
	assert.Equal(t, "unknown", header.Locality)
	assert.Equal(t, "installation-a", header.LocalMachineID)
	require.NotNil(t, header.Session)
	assert.Equal(t, "host-b", header.Session.MachineID)
	assert.Equal(t, "Rotate AKIA…PLJM", header.Session.DisplayName)

	// Renaming a session or moving it to another machine reaches incremental
	// readers as a session change, without any message changing.
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET display_name='Ship the release' WHERE id='host-b~chat'"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE sessions SET machine='host-c' WHERE id='own'")
		return err
	}))
	options.Checkpoint = page.Checkpoint
	delta, err := conversationdb.New(d.DB).ExportConversationChanges(ctx, options)
	require.NoError(t, err)
	got = map[string]sessionFields{}
	for _, change := range delta.Changes {
		require.Equal(t, "session", change.Type)
		require.NotNil(t, change.Session)
		got[change.SessionID] = sessionFields{change.Session.MachineID, change.Session.DisplayName}
	}
	assert.Equal(t, map[string]sessionFields{
		"host-b~chat": {machine: "host-b", name: "Ship the release"},
		"own":         {machine: "host-c"},
	}, got)

	_, err = conversationdb.New(d.DB).ExportConversationChanges(ctx, conversationdb.ConversationExportOptions{TextMode: "stored", Machines: true})
	assert.Error(t, err, "stored exports carry no session context")
}
