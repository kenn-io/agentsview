package projectdb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSessionSource(t *testing.T) {
	d := New(coretest.TestSessionExportDB(t))
	ctx := t.Context()
	_, found, err := d.SessionSourceRevision(ctx, "missing")
	require.NoError(t, err)
	require.False(t, found)
	coretest.InsertExportSession(t, d.DB, db.Session{ID: "source", Project: "demo"})
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "source", Ordinal: 0, Role: "user", Content: "hello", ContentLength: 5}}))
	revision, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	require.NotEmpty(t, revision.SourceArchiveID)
	require.NotEmpty(t, revision.SourceDatabaseGeneration)
	require.NotEmpty(t, revision.TranscriptRevision)
	require.NoError(t, d.ReplaceSessionMessages(ctx, "source", []db.Message{{SessionID: "source", Ordinal: 0, Role: "user", Content: "edited", ContentLength: 6}}))
	changed, _, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.NotEqual(t, revision, changed)
	_, err = d.Writer().ExecContext(ctx, "UPDATE sessions SET deleted_at='2026-01-01' WHERE id='source'")
	require.NoError(t, err)
	_, found, err = d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.False(t, found)
}

func TestSessionSourceMissingIdentity(t *testing.T) {
	for _, key := range []string{db.ArchiveMetadataArchiveIDKey, db.ArchiveMetadataDatabaseIDKey} {
		t.Run(key, func(t *testing.T) {
			d := New(coretest.TestSessionExportDB(t))
			coretest.InsertExportSession(t, d.DB, db.Session{ID: "source", Project: "demo"})
			require.NoError(t, d.InsertMessages(t.Context(), []db.Message{{SessionID: "source", Ordinal: 0, Role: "user", Content: "hello", ContentLength: 5}}))
			_, found, err := d.SessionSourceRevision(t.Context(), "source")
			require.NoError(t, err)
			require.True(t, found)
			_, err = d.Writer().ExecContext(t.Context(), "DELETE FROM archive_metadata WHERE key=?", key)
			require.NoError(t, err)
			_, _, err = d.SessionSourceRevision(t.Context(), "source")
			require.ErrorIs(t, err, db.ErrSessionRevisionUnavailable)
		})
	}
}

func TestSessionSourceIdentityChanges(t *testing.T) {
	d := New(coretest.TestSessionExportDB(t))
	ctx := t.Context()
	coretest.InsertExportSession(t, d.DB, db.Session{ID: "source", Project: "demo"})
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "source", Ordinal: 0, Role: "user", Content: "hello", ContentLength: 5}}))
	before, found, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.True(t, found)
	again, _, err := d.SessionSourceRevision(ctx, "source")
	require.NoError(t, err)
	require.Equal(t, before, again)
	for _, key := range []string{db.ArchiveMetadataArchiveIDKey, db.ArchiveMetadataDatabaseIDKey} {
		_, err = d.Writer().ExecContext(ctx, "UPDATE archive_metadata SET value='another-identity' WHERE key=?", key)
		require.NoError(t, err)
		after, found, err := d.SessionSourceRevision(ctx, "source")
		require.NoError(t, err)
		require.True(t, found)
		require.NotEqual(t, before, after)
		before = after
	}
}

func TestSessionSourceZeroRevision(t *testing.T) {
	d := New(coretest.TestSessionExportDB(t))
	coretest.InsertExportSession(t, d.DB, db.Session{ID: "source", Project: "demo"})
	_, err := d.Writer().ExecContext(t.Context(), "UPDATE sessions SET transcript_revision=0 WHERE id='source'")
	require.NoError(t, err)
	_, found, err := d.SessionSourceRevision(t.Context(), "source")
	require.False(t, found)
	require.ErrorIs(t, err, db.ErrSessionRevisionUnavailable)
}
