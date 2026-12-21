package db

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestSessionSource(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	_, found, err := d.SessionSourceRevision(ctx, "missing")
	require.NoError(t, err)
	require.False(t, found)
	insertExportSession(t, d, Session{ID: "source", Project: "demo"})
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "source", Ordinal: 0, Role: "user", Content: "hello", ContentLength: 5}}))
	revision, proof, found, err := d.SessionSourceProof(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	require.NotEmpty(t, proof)
	cheap, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, revision, cheap)
	_, same, _, err := d.SessionSourceProof(ctx, "source")
	require.NoError(t, err)
	require.Equal(t, proof, same)
	_, err = d.getWriter().ExecContext(ctx, "UPDATE messages SET content='world' WHERE session_id='source'")
	require.NoError(t, err)
	_, changed, _, err := d.SessionSourceProof(ctx, "source")
	require.NoError(t, err)
	require.NotEqual(t, proof, changed)
	_, err = d.getWriter().ExecContext(ctx, "UPDATE sessions SET deleted_at='2026-01-01' WHERE id='source'")
	require.NoError(t, err)
	_, _, found, err = d.SessionSourceProof(ctx, "source")
	require.NoError(t, err)
	require.False(t, found)
}

func TestSessionSourceHelpers(t *testing.T) {
	require.NotEqual(t, ClaudeIDComparisonRow(Message{ClaudeMessageID: "a|b", ClaudeRequestID: "c"}), ClaudeIDComparisonRow(Message{ClaudeMessageID: "a", ClaudeRequestID: "b|c"}))
	require.Equal(t, "invalid", PGProofTimestampText("invalid"))
	require.Equal(t, "", PGProofTimestampText(""))
	require.Equal(t, PGPushTimestampFingerprintText("2026-01-01T01:00:00+01:00"), PGProofTimestampText("2026-01-01T00:00:00Z"))
	require.NotEqual(t, SourceToken("revision", "a", "b", "c"), SourceToken("proof", "a", "b", "c"))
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

func TestSessionSourceStreamPages(t *testing.T) {
	messages := []Message{{Ordinal: 0, Role: "user", Content: "hello", ContentLength: 5}, {Ordinal: 8, Role: "assistant", Content: "world", ContentLength: 5}}
	rows := NewSourceProofHasher()
	whole := NewSourceProofHasher()
	var fields MessageComparisonFields
	var ids string
	for _, m := range messages {
		f := MessageComparisonRow(m, PGProofTimestampText)
		i := ClaudeIDComparisonRow(m)
		rows.Add(f, i)
		fields.ContentHash += f.ContentHash
		fields.RoleTime += f.RoleTime
		fields.Flags += f.Flags
		fields.Dialogue += f.Dialogue
		fields.Token += f.Token
		fields.ToolCalls += f.ToolCalls
		fields.ToolResults += f.ToolResults
		ids += i
	}
	whole.Add(fields, ids)
	require.Equal(t, whole.Sum(), rows.Sum())
}
