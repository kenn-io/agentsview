//go:build pgtest

package postgres

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestSessionSource(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	f.killedPush(t)
	ids := f.sessionIDs(t)
	require.Len(t, ids, 1)
	id := ids[0]
	store := &Store{pg: f.pg}
	compare := func(match bool) {
		t.Helper()
		local, found, err := f.local.SessionSourceRevision(ctx, id)
		require.NoError(t, err)
		require.True(t, found)
		remote, found, err := store.SessionSourceRevision(ctx, id)
		require.NoError(t, err)
		require.True(t, found)
		if match {
			require.Equal(t, local, remote)
		} else {
			require.NotEqual(t, local, remote)
		}
	}
	compare(true)
	for _, other := range []string{"old", "mid", "new"} {
		if other == id {
			continue
		}
		_, found, err := store.SessionSourceRevision(ctx, other)
		require.NoError(t, err)
		require.False(t, found)
	}
	// Append to A, then pause after committing A while B is still unpushed.
	require.NoError(t, f.local.InsertMessages(ctx, []db.Message{{SessionID: id, Ordinal: 1, Role: "assistant", Content: "reply", ContentLength: 5, Timestamp: "2026-01-01T00:01:00Z"}}))
	compare(false)
	s := f.sync()
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	s.afterPushBatch = cancel
	_, err := s.Push(interrupted, false, nil)
	require.ErrorIs(t, err, context.Canceled)
	compare(true)
	require.Len(t, f.sessionIDs(t), 1)
	var content string
	require.NoError(t, f.pg.QueryRowContext(ctx, "SELECT content FROM messages WHERE session_id=$1 AND ordinal=1", id).Scan(&content))
	require.Equal(t, "reply", content)
	require.NoError(t, f.local.ReplaceSessionMessages(ctx, id, []db.Message{{SessionID: id, Role: "user", Content: "edited", ContentLength: 6}}))
	compare(false)
	_, err = f.sync().Push(ctx, false, nil)
	require.NoError(t, err)
	compare(true)
	// A deletion, a different owner, a rebuilt archive, or an unverifiable revision must never appear as a successful match.
	for _, change := range []struct {
		name, query          string
		missing, unavailable bool
	}{
		{"deleted", "UPDATE sessions SET deleted_at=now() WHERE id=$1", true, false},
		{"owner", "UPDATE sessions SET source_archive_id='other' WHERE id=$1", false, false},
		{"rebuilt", "UPDATE sessions SET source_database_generation='other' WHERE id=$1", false, false},
		{"missing generation", "UPDATE sessions SET source_database_generation='' WHERE id=$1", false, true},
		{"invalid revision", "UPDATE sessions SET transcript_revision='invalid' WHERE id=$1", false, true},
	} {
		t.Run(change.name, func(t *testing.T) {
			var archive, generation, revision string
			require.NoError(t, f.pg.QueryRowContext(ctx, "SELECT source_archive_id, source_database_generation, transcript_revision FROM sessions WHERE id=$1", id).Scan(&archive, &generation, &revision))
			_, err := f.pg.ExecContext(ctx, change.query, id)
			require.NoError(t, err)
			got, found, err := store.SessionSourceRevision(ctx, id)
			if change.unavailable {
				require.ErrorIs(t, err, db.ErrSessionRevisionUnavailable)
			} else {
				require.NoError(t, err)
				if change.missing {
					require.False(t, found)
				} else {
					local, _, err := f.local.SessionSourceRevision(ctx, id)
					require.NoError(t, err)
					require.NotEqual(t, local, got)
				}
			}
			_, err = f.pg.ExecContext(ctx, "UPDATE sessions SET deleted_at=NULL, source_archive_id=$2, source_database_generation=$3, transcript_revision=$4 WHERE id=$1", id, archive, generation, revision)
			require.NoError(t, err)
		})
	}
}

func TestSessionSourceRecreatedSession(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	_, err := f.sync().Push(ctx, true, nil)
	require.NoError(t, err)
	store := &Store{pg: f.pg, ownedDB: f.pg}
	revision, found, err := store.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.True(t, found)
	// Model an archive restored or re-ingested under an existing session ID.
	// DeleteSession records an intentional permanent exclusion, so use SQL here.
	raw, err := sql.Open("sqlite3", f.local.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(ctx, "PRAGMA foreign_keys=ON; DELETE FROM sessions WHERE id='old'")
	require.NoError(t, err)
	require.NoError(t, f.local.UpsertSession(ctx, db.Session{ID: "old", Project: "proj", Machine: "machine", Agent: "claude", MessageCount: 1, UserMessageCount: 1}))
	require.NoError(t, f.local.InsertMessages(ctx, []db.Message{{SessionID: "old", Role: "user", Content: "recreated", ContentLength: 9, Timestamp: "2026-01-01T00:00:00Z"}}))
	localRevision, found, err := f.local.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.True(t, found)
	require.NotEqual(t, revision, localRevision)
	_, err = f.sync().Push(ctx, true, nil)
	require.NoError(t, err)
	revision, found, err = store.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, localRevision, revision)
}

func TestSessionSourceOldPublisher(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	s := f.sync()
	_, err := s.Push(ctx, true, nil)
	require.NoError(t, err)
	sess, err := f.local.GetSession(ctx, "old")
	require.NoError(t, err)
	tx, err := f.pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	// The old writer's session upsert always writes the numeric local revision,
	// even when owner, generation, and transcript counter are unchanged.
	markerID, err := s.pushMarkerID(ctx)
	require.NoError(t, err)
	require.NoError(t, s.pushSession(ctx, tx, *sess, markerID, nil))
	_, err = tx.ExecContext(ctx, "UPDATE messages SET content='divergent' WHERE session_id='old'")
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	store := &Store{pg: f.pg}
	_, _, err = store.SessionSourceRevision(ctx, "old")
	require.ErrorIs(t, err, db.ErrSessionRevisionUnavailable)
	_, err = s.Push(ctx, true, nil)
	require.NoError(t, err)
	local, _, err := f.local.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	remote, found, err := store.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, local, remote)
	var content string
	require.NoError(t, f.pg.QueryRowContext(ctx, "SELECT content FROM messages WHERE session_id='old'").Scan(&content))
	require.Equal(t, "old", content)
}
