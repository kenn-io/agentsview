//go:build pgtest

package postgres

import (
	"context"
	"database/sql"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"testing"
	"time"
)

func TestSessionSource(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	f.killedPush(t)
	store := &Store{pg: f.pg, ownedDB: f.pg}
	ids := f.sessionIDs(t)
	require.Len(t, ids, 1)
	id := ids[0]
	localRevision, localProof, found, err := f.local.SessionSourceProof(ctx, id)
	require.NoError(t, err)
	require.True(t, found)
	revision, proof, found, err := store.SessionSourceProof(ctx, id)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, localRevision, revision)
	require.Equal(t, localProof, proof)
	_, found, err = store.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.False(t, found)
	_, err = f.pg.ExecContext(ctx, "UPDATE messages SET content='different' WHERE session_id=$1", id)
	require.NoError(t, err)
	revision, proof, _, err = store.SessionSourceProof(ctx, id)
	require.NoError(t, err)
	require.Equal(t, localRevision, revision)
	require.NotEqual(t, localProof, proof)
	_, err = f.sync().Push(ctx, true, nil)
	require.NoError(t, err)
	_, proof, _, err = store.SessionSourceProof(ctx, id)
	require.NoError(t, err)
	require.Equal(t, localProof, proof)
	for _, change := range []struct {
		name, sql            string
		unavailable, missing bool
	}{
		{"owner", "UPDATE sessions SET source_archive_id='other' WHERE id=$1", false, false},
		{"generation", "UPDATE sessions SET source_database_generation='other' WHERE id=$1", false, false},
		{"empty owner", "UPDATE sessions SET source_archive_id='' WHERE id=$1", true, false},
		{"deleted", "UPDATE sessions SET deleted_at=now() WHERE id=$1", false, true},
	} {
		t.Run(change.name, func(t *testing.T) {
			_, err := f.pg.ExecContext(ctx, change.sql, id)
			require.NoError(t, err)
			_, proof, found, err := store.SessionSourceProof(ctx, id)
			if change.unavailable {
				require.ErrorIs(t, err, db.ErrSessionRevisionUnavailable)
			} else {
				require.NoError(t, err)
				if change.missing {
					require.False(t, found)
				} else {
					require.NotEqual(t, localProof, proof)
				}
			}
			_, err = f.sync().Push(ctx, true, nil)
			require.NoError(t, err)
		})
	}
}

func TestSessionSourceEdits(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	s := f.sync()
	_, err := s.Push(ctx, true, nil)
	require.NoError(t, err)
	store := &Store{pg: f.pg, ownedDB: f.pg}
	compare := func(match bool) {
		t.Helper()
		_, local, _, err := f.local.SessionSourceProof(ctx, "old")
		require.NoError(t, err)
		_, remote, _, err := store.SessionSourceProof(ctx, "old")
		require.NoError(t, err)
		if match {
			require.Equal(t, local, remote)
		} else {
			require.NotEqual(t, local, remote)
		}
	}
	message := db.Message{SessionID: "old", Ordinal: 0, Role: "user", Content: "edited", ContentLength: 6, Timestamp: "2026-01-01T00:00:00Z"}
	before, _, err := f.local.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.NoError(t, f.local.ReplaceSessionMessages(ctx, "old", []db.Message{message}))
	after, _, err := f.local.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.NotEqual(t, before, after)
	compare(false)
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	compare(true)
	dialogue := "dialogue"
	for _, change := range []struct {
		name string
		edit func()
	}{
		{"dialogue", func() { message.DialogueText = &dialogue }},
		{"sidechain", func() { message.IsSidechain = true }},
		{"sanitized", func() { message.Content = "a\x00b"; message.ContentLength = 3 }},
		{"claude ids", func() { message.ClaudeMessageID = "a|b"; message.ClaudeRequestID = "c" }},
	} {
		t.Run(change.name, func(t *testing.T) {
			change.edit()
			require.NoError(t, f.local.ReplaceSessionMessages(ctx, "old", []db.Message{message}))
			compare(false)
			require.NoError(t, f.local.SetSyncState(ctx, "last_push_at", "2025-01-01T00:00:00Z"))
			_, err = s.Push(ctx, false, nil)
			require.NoError(t, err)
			compare(true)
		})
	}
	_, err = f.pg.ExecContext(ctx, "UPDATE messages SET claude_message_id='a', claude_request_id='b|c' WHERE session_id='old'")
	require.NoError(t, err)
	compare(false)
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	compare(false)
	_, err = s.Push(ctx, true, nil)
	require.NoError(t, err)
	compare(true)
	message.Timestamp = "invalid"
	require.NoError(t, f.local.ReplaceSessionMessages(ctx, "old", []db.Message{message}))
	_, err = f.pg.ExecContext(ctx, "UPDATE messages SET timestamp=NULL WHERE session_id='old'")
	require.NoError(t, err)
	compare(false)
}

func TestSessionSourceSkipsUsage(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	_, err := f.sync().Push(ctx, true, nil)
	require.NoError(t, err)
	_, err = f.pg.ExecContext(ctx, "ALTER TABLE usage_events RENAME TO saved_usage_events")
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, err := f.pg.ExecContext(cleanupCtx, "ALTER TABLE saved_usage_events RENAME TO usage_events")
		require.NoError(t, err)
	})
	store := &Store{pg: f.pg, ownedDB: f.pg}
	_, _, found, err := store.SessionSourceProof(ctx, "old")
	require.NoError(t, err)
	require.True(t, found)
	tx, err := f.pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = readPushSessionMessageComparisons(ctx, tx, []string{"old"}, false, true)
	require.Error(t, err)
}

func TestSessionSourceRecreatedSession(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	ctx := t.Context()
	_, err := f.sync().Push(ctx, true, nil)
	require.NoError(t, err)
	store := &Store{pg: f.pg, ownedDB: f.pg}
	revision, proof, found, err := store.SessionSourceProof(ctx, "old")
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
	localRevision, localProof, found, err := f.local.SessionSourceProof(ctx, "old")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, revision, localRevision)
	require.NotEqual(t, proof, localProof)
	_, err = f.sync().Push(ctx, true, nil)
	require.NoError(t, err)
	revision, proof, found, err = store.SessionSourceProof(ctx, "old")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, localRevision, revision)
	require.Equal(t, localProof, proof)
}
