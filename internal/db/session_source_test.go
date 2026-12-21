package db

import (
	"encoding/base64"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSessionSource(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	_, found, err := d.SessionSourceRevision(ctx, "missing")
	require.NoError(t, err)
	require.False(t, found)
	insertExportSession(t, d, Session{ID: "source", Project: "demo"})
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "source", Ordinal: 0, Role: "user", Content: "hello", ContentLength: 5}}))
	revision, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	require.NotEmpty(t, revision)
	require.NoError(t, d.ReplaceSessionMessages(ctx, "source", []Message{{SessionID: "source", Ordinal: 0, Role: "user", Content: "edited", ContentLength: 6}}))
	changed, _, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.NotEqual(t, revision, changed)
	_, err = d.getWriter().ExecContext(ctx, "UPDATE sessions SET deleted_at='2026-01-01' WHERE id='source'")
	require.NoError(t, err)
	_, found, err = d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.False(t, found)
}

func TestSessionSourceMissingIdentity(t *testing.T) {
	for _, key := range []string{archiveMetadataArchiveIDKey, archiveMetadataDatabaseIDKey} {
		t.Run(key, func(t *testing.T) {
			d := testSessionExportDB(t)
			insertExportSession(t, d, Session{ID: "source", Project: "demo"})
			_, err := d.getWriter().ExecContext(t.Context(), "DELETE FROM archive_metadata WHERE key=?", key)
			require.NoError(t, err)
			_, _, err = d.SessionSourceRevision(t.Context(), "source")
			require.ErrorIs(t, err, ErrSessionRevisionUnavailable)
		})
	}
}

func TestSessionSourceIdentityChanges(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	insertExportSession(t, d, Session{ID: "source", Project: "demo"})
	before, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	again, _, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.Equal(t, before, again)
	for _, key := range []string{archiveMetadataArchiveIDKey, archiveMetadataDatabaseIDKey} {
		_, err = d.getWriter().ExecContext(ctx, "UPDATE archive_metadata SET value='another-identity' WHERE key=?", key)
		require.NoError(t, err)
		after, found, err := d.SessionSourceRevision(ctx, "source")
		require.NoError(t, err)
		require.True(t, found)
		require.NotEqual(t, before, after)
		before = after
	}
}

func TestSessionSourceDivergedArchiveCopy(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	insertExportSession(t, d, Session{ID: "source", Project: "demo"})
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "source", Role: "user", Content: "before", ContentLength: 6}}))
	path := filepath.Join(t.TempDir(), "copy.db")
	_, err := d.getWriter().ExecContext(ctx, `VACUUM INTO ?`, path)
	require.NoError(t, err)
	copied, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, copied.Close()) })
	for _, side := range []struct {
		archive *DB
		content string
	}{{d, "first"}, {copied, "other"}} {
		require.NoError(t, side.archive.ReplaceSessionMessages(ctx, "source", []Message{{SessionID: "source", Role: "user", Content: side.content, ContentLength: 5}}))
	}
	revision, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	copyRevision, found, err := copied.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	require.NotEqual(t, revision, copyRevision)
}

func TestSessionSourceMissingWitnessTable(t *testing.T) {
	d := testSessionExportDB(t)
	insertExportSession(t, d, Session{ID: "source", Project: "demo"})
	_, err := d.getWriter().ExecContext(t.Context(), "DROP TABLE session_source_witnesses")
	require.NoError(t, err)
	_, _, err = d.SessionSourceRevision(t.Context(), "source")
	require.ErrorIs(t, err, ErrSessionRevisionUnavailable)
}

func TestSessionSourceSnapshotDuringEdit(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	insertExportSession(t, d, Session{ID: "source", Project: "demo"})
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "source", Role: "user", Content: "before", ContentLength: 6}}))
	revision, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)

	// Observe the metadata read after the revision has pinned the snapshot.
	// Commit an edit and identity change before the metadata read completes.
	// One reader connection keeps the observer on the connection used below.
	d.rawReader().SetMaxOpenConns(1)
	conn, err := d.getReader().Conn(ctx)
	require.NoError(t, err)
	var editErr error
	edited := false
	require.NoError(t, conn.Raw(func(raw any) error {
		return raw.(interface{ RegisterFunc(string, any, bool) error }).RegisterFunc("observe_source", func(value string) string {
			if !edited {
				edited = true
				_, editErr = d.getWriter().ExecContext(ctx, `UPDATE sessions SET transcript_revision=transcript_revision+1 WHERE id='source'; UPDATE messages SET content='after' WHERE session_id='source'; UPDATE source_metadata SET value='new-generation' WHERE key='database_id'`)
			}
			return value
		}, false)
	}))
	require.NoError(t, conn.Close())
	_, err = d.getWriter().ExecContext(ctx, `ALTER TABLE archive_metadata RENAME TO source_metadata; CREATE VIEW archive_metadata AS SELECT key, observe_source(value) AS value FROM source_metadata`)
	require.NoError(t, err)
	gotRevision, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.NoError(t, editErr)
	require.True(t, edited)
	require.True(t, found)
	require.Equal(t, revision, gotRevision)
	nextRevision, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	require.NotEqual(t, revision, nextRevision)
}

func TestSessionSourceWithoutTranscriptRead(t *testing.T) {
	d := testSessionExportDB(t)
	insertExportSession(t, d, Session{ID: "source", Project: "demo"})
	_, err := d.getWriter().ExecContext(t.Context(), "ALTER TABLE messages RENAME TO hidden_messages")
	require.NoError(t, err)
	_, found, err := d.SessionSourceRevision(t.Context(), "source")
	require.NoError(t, err)
	require.True(t, found)
}

func TestSessionSourceMissingWitness(t *testing.T) {
	d := testSessionExportDB(t)
	insertExportSession(t, d, Session{ID: "source", Project: "demo"})
	_, err := d.getWriter().ExecContext(t.Context(), "DELETE FROM session_source_witnesses WHERE session_id='source'")
	require.NoError(t, err)
	_, _, err = d.SessionSourceRevision(t.Context(), "source")
	require.ErrorIs(t, err, ErrSessionRevisionUnavailable)
}

func TestSessionSourceTokenValidation(t *testing.T) {
	const witness = "0123456789abcdef0123456789abcdef"
	valid := SourceToken("revision", "archive", "generation", "1:"+witness)
	revision, ok := ParseSourceRevision(valid, "archive", "generation")
	require.True(t, ok)
	require.Equal(t, "1", revision)
	for _, token := range []string{"1", "broken", SourceToken("unknown", "archive", "generation", "1:"+witness), base64.RawURLEncoding.EncodeToString([]byte(`["v2","revision","archive","generation","1:` + witness + `"]`)), SourceToken("revision", "archive", "generation", "1:"), SourceToken("revision", "archive", "generation", "invalid:"+witness), SourceToken("revision", "other", "generation", "1:"+witness)} {
		_, ok := ParseSourceRevision(token, "archive", "generation")
		require.False(t, ok, token)
	}
}

func TestSessionSourceMaintenanceKeepsRevision(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	insertExportSession(t, d, Session{ID: "source", Project: "demo"})
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "source", Role: "user", Content: "hello", TokenUsage: []byte(`{"output_tokens":12}`)}}))
	_, err := d.getWriter().ExecContext(ctx, `INSERT INTO tool_calls(message_id,session_id,tool_name,category,call_index) SELECT id,session_id,'Read','read',0 FROM messages WHERE session_id='source'; UPDATE messages SET usage_output_tokens=0, dialogue_is_content=1 WHERE session_id='source'`)
	require.NoError(t, err)
	before, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	_, err = d.getWriter().ExecContext(ctx, `INSERT INTO stats(key,value) VALUES('usage_counter_fill_cursor',0)`)
	require.NoError(t, err)
	require.NoError(t, fillMessageUsageCounters(ctx, d.getWriter()))
	after, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, before, after, "usage counter fill")
	for _, statement := range []string{
		`UPDATE messages SET dialogue_text=content, dialogue_is_content=0 WHERE session_id='source'`,
		`UPDATE tool_calls SET repository_touches='[{"repository":"/synthetic/repo"}]' WHERE session_id='source'`,
		`UPDATE tool_calls SET observed_outcome='success', observed_repeat='none', sequence_ending='done' WHERE session_id='source'`,
		`UPDATE messages SET content=content WHERE session_id='source'`,
	} {
		_, err = d.getWriter().ExecContext(ctx, statement)
		require.NoError(t, err)
		after, found, err = d.SessionSourceRevision(ctx, "source")
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, before, after, statement)
	}
}

func TestSessionSourceEffectiveDialogueRotatesWitness(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	insertExportSession(t, d, Session{ID: "source", Project: "demo"})
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "source", Role: "user", Content: "hello"}}))
	before, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	var counter int64
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT transcript_revision FROM sessions WHERE id='source'`).Scan(&counter))
	for _, dialogue := range []any{"changed dialogue", "", nil} {
		_, err := d.getWriter().ExecContext(ctx, `UPDATE messages SET dialogue_text=? WHERE session_id='source'`, dialogue)
		require.NoError(t, err)
		after, found, err := d.SessionSourceRevision(ctx, "source")
		require.NoError(t, err)
		require.True(t, found)
		require.NotEqual(t, before, after, "effective dialogue: %v", dialogue)
		var afterCounter int64
		require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT transcript_revision FROM sessions WHERE id='source'`).Scan(&afterCounter))
		require.Equal(t, counter, afterCounter)
		before = after
	}
}

func TestSessionSourceTranscriptUpdatesRotateWitness(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	insertExportSession(t, d, Session{ID: "source", Project: "demo"})
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "source", Role: "user", Content: "hello"}}))
	_, err := d.getWriter().ExecContext(ctx, `INSERT INTO tool_calls(message_id,session_id,tool_name,category) SELECT id,session_id,'Read','read' FROM messages WHERE session_id='source'`)
	require.NoError(t, err)
	before, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	for _, statement := range []string{
		`UPDATE messages SET content='changed' WHERE session_id='source'`,
		`UPDATE messages SET thinking_text='thought' WHERE session_id='source'`,
		`UPDATE messages SET token_usage='{"output_tokens":4}' WHERE session_id='source'`,
		`UPDATE tool_calls SET input_json='{}' WHERE session_id='source'`,
		`UPDATE tool_calls SET result_content='result' WHERE session_id='source'`,
		`UPDATE sessions SET transcript_revision=transcript_revision+1 WHERE id='source'`,
	} {
		_, err = d.getWriter().ExecContext(ctx, statement)
		require.NoError(t, err)
		after, found, err := d.SessionSourceRevision(ctx, "source")
		require.NoError(t, err)
		require.True(t, found)
		require.NotEqual(t, before, after, statement)
		before = after
	}
}

func TestSessionSourceDialogueBecomesContent(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	insertExportSession(t, d, Session{ID: "source", Project: "demo"})
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "source", Role: "user", Content: "hello"}}))
	_, err := d.getWriter().ExecContext(ctx, `UPDATE messages SET dialogue_text=NULL, dialogue_is_content=0 WHERE session_id='source'`)
	require.NoError(t, err)
	before, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	_, err = d.getWriter().ExecContext(ctx, `UPDATE messages SET dialogue_is_content=1 WHERE session_id='source'`)
	require.NoError(t, err)
	after, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	require.NotEqual(t, before, after)
}

func TestSessionSourceRevisionsMatchPerSession(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b", "gone", "bare"} {
		insertExportSession(t, d, Session{ID: id, Project: "demo"})
	}
	_, err := d.getWriter().ExecContext(ctx, "UPDATE sessions SET deleted_at='2026-01-01' WHERE id='gone'")
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, "DELETE FROM session_source_witnesses WHERE session_id='bare'")
	require.NoError(t, err)
	ids := []string{"a", "b", "gone", "bare", "missing"}
	got, err := d.SessionSourceRevisions(ctx, ids)
	require.NoError(t, err)
	require.Len(t, got, 2)
	for _, id := range ids {
		want, found, err := d.SessionSourceRevision(ctx, id)
		if err != nil {
			require.ErrorIs(t, err, ErrSessionRevisionUnavailable)
		}
		if found {
			require.Equal(t, want, got[id], id)
		} else {
			require.NotContains(t, got, id)
		}
	}
	_, err = d.getWriter().ExecContext(ctx, "DELETE FROM archive_metadata WHERE key=?", archiveMetadataArchiveIDKey)
	require.NoError(t, err)
	got, err = d.SessionSourceRevisions(ctx, ids)
	require.ErrorIs(t, err, ErrSessionRevisionUnavailable)
	require.Empty(t, got)
}
