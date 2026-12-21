package db

import (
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
