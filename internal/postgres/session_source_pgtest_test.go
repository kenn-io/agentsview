//go:build pgtest

package postgres

import (
	"context"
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
		{"legacy default revision", "UPDATE sessions SET transcript_revision='0' WHERE id=$1", false, true},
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

func TestSessionSourceReimport(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	const id = "old"
	_, err := f.sync().Push(ctx, false, nil)
	require.NoError(t, err)
	store := &Store{pg: f.pg}
	before, found, err := store.SessionSourceRevision(ctx, id)
	require.NoError(t, err)
	require.True(t, found)

	deleted, err := f.local.DeleteParserExcludedSessions(ctx, []string{id})
	require.NoError(t, err)
	require.Equal(t, 1, deleted)
	require.NoError(t, f.local.UpsertSession(ctx, db.Session{ID: id, Project: "proj", Machine: "machine", Agent: "claude", MessageCount: 1, UserMessageCount: 1}))
	require.NoError(t, f.local.InsertMessages(ctx, []db.Message{{SessionID: id, Role: "user", Content: "changed", ContentLength: 7}}))
	local, found, err := f.local.SessionSourceRevision(ctx, id)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, before.TranscriptRevision, local.TranscriptRevision)
	require.NotEqual(t, before.CreatedAt, local.CreatedAt)

	_, err = f.sync().Push(ctx, false, nil)
	require.NoError(t, err)
	after, found, err := store.SessionSourceRevision(ctx, id)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, local, after)
}
