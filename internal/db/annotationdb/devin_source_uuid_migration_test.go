package annotationdb

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// TestOpenScopesLegacyDevinSourceUUIDs covers an archive written before
// data version 111: Devin rows store bare node/step ids, which the
// migration rewrites in place to the session-scoped form the parser now
// emits. Local and remote Devin sessions are rewritten, already-scoped
// values and non-Devin sessions are untouched, rewritten sessions get a
// transcript revision bump, and a repeated stale open is a no-op.
func TestOpenScopesLegacyDevinSourceUUIDs(t *testing.T) {
	for _, archiveOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("archiveOnly=%t", archiveOnly), func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "test.db")

			dCore, err := db.Open(t.Context(), path)
			require.NoError(t, err, "initial open")
			d := New(dCore)
			for _, id := range []string{
				"devin:sess-a", "host~devin:sess-b", "host~other:sess-c",
			} {
				coretest.InsertSession(t, d.DB, id, "proj", func(s *db.Session) {
					s.Agent = "devin"
				})
				coretest.InsertMessages(t, d.DB,
					db.Message{
						SessionID: id, Ordinal: 0, Role: "user",
						Content: "task", Timestamp: coretest.TsZero,
						SourceUUID: "2",
					},
					db.Message{
						SessionID: id, Ordinal: 1, Role: "assistant",
						Content: "working", Timestamp: coretest.TsZero,
						SourceUUID: "3", SourceParentUUID: "2",
					},
					db.Message{
						SessionID: id, Ordinal: 2, Role: "assistant",
						Content: "done", Timestamp: coretest.TsZero,
						SourceUUID: "sess-x:4",
					},
				)
			}
			for _, id := range []string{
				"devin:sess-a", "host~devin:sess-b", "host~other:sess-c",
			} {
				_, err = d.Writer().Exec(t.Context(), `
			INSERT INTO recall_entries (
				id, type, scope, title, body, source_session_id
			) VALUES (?, 'fact', 'project', 't', 'b', ?)`,
					"entry-"+id, id,
				)
				require.NoError(t, err, "insert recall entry")
				_, err = d.Writer().Exec(t.Context(), `
			INSERT INTO recall_evidence (
				entry_id, session_id, message_start_ordinal,
				message_end_ordinal, message_start_source_uuid,
				message_end_source_uuid
			) VALUES (?, ?, 0, 1, '2', '3')`,
					"entry-"+id, id,
				)
				require.NoError(t, err, "insert recall evidence")
			}
			msgs, err := d.GetAllMessages(ctx, "devin:sess-a")
			require.NoError(t, err)
			require.Len(t, msgs, 3)
			_, err = d.PinMessage(t.Context(), "devin:sess-a", msgs[1].ID, nil)
			require.NoError(t, err, "PinMessage")
			revisionBefore := map[string]string{}
			for _, id := range []string{
				"devin:sess-a", "host~devin:sess-b", "host~other:sess-c",
			} {
				s, err := d.GetSession(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, s.TranscriptRevision)
				revisionBefore[id] = *s.TranscriptRevision
			}
			if archiveOnly {
				require.NoError(t, d.EnableArchiveOnly(ctx))
			}
			d.Close()

			setUserVersion := func(v int) {
				conn, err := sql.Open("sqlite3", path)
				require.NoError(t, err, "raw open")
				_, err = conn.ExecContext(t.Context(), "PRAGMA user_version = "+strconv.Itoa(v))
				require.NoError(t, err, "set version")
				conn.Close()
			}
			if archiveOnly {
				setUserVersion(db.ArchiveOnlyVersionBase + db.DevinSourceUUIDScopeVersion - 1)
			} else {
				setUserVersion(db.DevinSourceUUIDScopeVersion - 1)
			}

			dReopened106, err := db.Open(t.Context(), path)
			require.NoError(t, err, "stale reopen")
			d = New(dReopened106)
			defer d.Close()

			tests := []struct {
				sessionID  string
				wantUUIDs  []string
				wantParent string
				wantStart  string
				wantEnd    string
				rewritten  bool
			}{
				{
					"devin:sess-a",
					[]string{"sess-a:2", "sess-a:3", "sess-x:4"},
					"sess-a:2", "sess-a:2", "sess-a:3", true,
				},
				{
					"host~devin:sess-b",
					[]string{"sess-b:2", "sess-b:3", "sess-x:4"},
					"sess-b:2", "sess-b:2", "sess-b:3", true,
				},
				{
					"host~other:sess-c",
					[]string{"2", "3", "sess-x:4"},
					"2", "2", "3", false,
				},
			}
			for _, tt := range tests {
				t.Run(tt.sessionID, func(t *testing.T) {
					msgs, err := d.GetAllMessages(ctx, tt.sessionID)
					require.NoError(t, err)
					require.Len(t, msgs, 3)
					got := make([]string, len(msgs))
					for i, m := range msgs {
						got[i] = m.SourceUUID
					}
					assert.Equal(t, tt.wantUUIDs, got)
					assert.Equal(t, tt.wantParent, msgs[1].SourceParentUUID)
					var startUUID, endUUID string
					require.NoError(t, d.Reader().QueryRow(t.Context(),
						`SELECT message_start_source_uuid,
					message_end_source_uuid
				 FROM recall_evidence WHERE entry_id = ?`,
						"entry-"+tt.sessionID,
					).Scan(&startUUID, &endUUID), "read recall endpoints")
					assert.Equal(t, tt.wantStart, startUUID,
						"recall start endpoint must follow the rewrite")
					assert.Equal(t, tt.wantEnd, endUUID,
						"recall end endpoint must follow the rewrite")
					s, err := d.GetSession(ctx, tt.sessionID)
					require.NoError(t, err)
					require.NotNil(t, s.TranscriptRevision)
					if tt.rewritten {
						assert.NotEqual(t, revisionBefore[tt.sessionID],
							*s.TranscriptRevision,
							"rewritten session must advance its revision")
					} else {
						assert.Equal(t, revisionBefore[tt.sessionID],
							*s.TranscriptRevision)
					}
				})
			}

			// The resync re-parse stores the same messages under scoped uuids.
			// Because the archive already holds that form, the replace path keeps
			// the pin attached without any identity translation.
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "devin:sess-a", []db.Message{
				{
					SessionID: "devin:sess-a", Ordinal: 0, Role: "user",
					Content: "task", Timestamp: coretest.TsZero, SourceUUID: "sess-a:2",
				},
				{
					SessionID: "devin:sess-a", Ordinal: 1, Role: "assistant",
					Content: "working", Timestamp: coretest.TsZero,
					SourceUUID: "sess-a:3", SourceParentUUID: "sess-a:2",
				},
				{
					SessionID: "devin:sess-a", Ordinal: 2, Role: "assistant",
					Content: "done", Timestamp: coretest.TsZero, SourceUUID: "sess-x:4",
				},
			}), "ReplaceSessionMessages")
			pins, err := d.ListPinnedMessages(ctx, "devin:sess-a", "")
			require.NoError(t, err)
			require.Len(t, pins, 1, "pin must survive the scoped re-parse")
			assert.Equal(t, 1, pins[0].Ordinal)

			// A second stale open (the resync has not stamped the version yet)
			// finds nothing bare and leaves revisions alone.
			s, err := d.GetSession(ctx, "host~devin:sess-b")
			require.NoError(t, err)
			revisionAfter := *s.TranscriptRevision
			d.Close()
			dReopened199, err := db.Open(t.Context(), path)
			require.NoError(t, err, "second stale reopen")
			d = New(dReopened199)
			defer d.Close()
			s, err = d.GetSession(ctx, "host~devin:sess-b")
			require.NoError(t, err)
			assert.Equal(t, revisionAfter, *s.TranscriptRevision,
				"repeated migration must be a no-op")
		})
	}
}
