//go:build pgtest

package postgres

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestSessionSourceConcurrentDivergedCopies(t *testing.T) {
	f := newResumeFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	a := f.sync()
	_, err := a.Push(ctx, true, nil)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "copy.db")
	raw, err := sql.Open("sqlite3", f.local.Path())
	require.NoError(t, err)
	defer raw.Close()
	_, err = raw.ExecContext(ctx, "VACUUM INTO ?", path)
	require.NoError(t, err)
	copyDB, err := db.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = copyDB.Close() })
	b := f.sync()
	b.local = copyDB
	_, err = b.Push(ctx, true, nil)
	require.NoError(t, err)
	require.Equal(t, a.archiveID, b.archiveID)
	require.Equal(t, a.databaseGeneration, b.databaseGeneration)
	require.NoError(t, f.local.ReplaceSessionMessages(ctx, "old", []db.Message{{SessionID: "old", Role: "user", Content: "diverged", ContentLength: 8}}))
	require.NoError(t, copyDB.InsertMessages(ctx, []db.Message{{SessionID: "old", Ordinal: 1, Role: "assistant", Content: "suffix", ContentLength: 6}}))
	ready := make(chan struct{})
	release := make(chan struct{})
	a.beforeSourceRevisionRecheck = func() {
		close(ready)
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	doneA := make(chan error, 1)
	doneB := make(chan error, 1)
	run := func(s *Sync, done chan<- error) {
		sess, err := s.local.GetSession(ctx, "old")
		if err == nil {
			var marker string
			marker, err = s.pushMarkerID(ctx)
			if err == nil {
				var pushed []db.Session
				var result batchResult
				result, err = s.pushBatchAttempt(ctx, []db.Session{*sess}, false, marker, nil, nil, nil, &pushed, true, true, true)
				if err == nil && !result.ok {
					err = sql.ErrTxDone
				}
			}
		}
		done <- err
	}
	go run(a, doneA)
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	go run(b, doneB)
	// Both implementations wait on A: the broken one only waits after
	// caching the original prefix, while the fixed one waits before reading it.
	require.Eventually(t, func() bool {
		var waiting bool
		err := f.pg.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%sessions%' AND pid <> pg_backend_pid())`).Scan(&waiting)
		return err == nil && waiting
	}, 10*time.Second, time.Second)
	close(release)
	require.NoError(t, <-doneA)
	require.NoError(t, <-doneB)
	var prefix, suffix string
	require.NoError(t, f.pg.QueryRowContext(ctx, "SELECT content FROM messages WHERE session_id='old' AND ordinal=0").Scan(&prefix))
	require.NoError(t, f.pg.QueryRowContext(ctx, "SELECT content FROM messages WHERE session_id='old' AND ordinal=1").Scan(&suffix))
	require.Equal(t, "old", prefix)
	require.Equal(t, "suffix", suffix)
	local, _, err := copyDB.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	remote, found, err := (&Store{pg: f.pg}).SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, local, remote)
}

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
		{"owner", "UPDATE sessions SET source_archive_id='other' WHERE id=$1", false, true},
		{"rebuilt", "UPDATE sessions SET source_database_generation='other' WHERE id=$1", false, true},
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

func TestSessionSourceCanceledRecheckRestoresProgress(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	s := f.sync()
	_, err := s.Push(ctx, true, nil)
	require.NoError(t, err)
	require.NoError(t, f.local.InsertMessages(ctx, []db.Message{{SessionID: "old", Ordinal: 1, Role: "assistant", Content: "reply", ContentLength: 5}}))
	sess, err := f.local.GetSession(ctx, "old")
	require.NoError(t, err)
	marker, err := s.pushMarkerID(ctx)
	require.NoError(t, err)
	pushed := []db.Session{{ID: "already-committed"}}
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	s.beforeSourceRevisionRecheck = cancel
	result, err := s.pushBatchAttempt(interrupted, []db.Session{*sess}, true, marker, nil, nil, nil, &pushed, false, false, false)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, result.ok)
	require.Equal(t, []db.Session{{ID: "already-committed"}}, pushed)
	var count int
	require.NoError(t, f.pg.QueryRowContext(ctx, "SELECT count(*) FROM messages WHERE session_id='old'").Scan(&count))
	require.Equal(t, 1, count)
	s.beforeSourceRevisionRecheck = nil
	result, err = s.pushBatchAttempt(ctx, []db.Session{*sess}, true, marker, nil, nil, nil, &pushed, false, false, false)
	require.NoError(t, err)
	require.True(t, result.ok)
	require.Len(t, pushed, 2)
	require.NoError(t, f.pg.QueryRowContext(ctx, "SELECT count(*) FROM messages WHERE session_id='old'").Scan(&count))
	require.Equal(t, 2, count)
}

func TestSessionSourceUnchangedReconcilePushPreservesUpdatedAt(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	s := f.sync()
	_, err := s.Push(ctx, true, nil)
	require.NoError(t, err)
	_, err = f.pg.ExecContext(ctx, "UPDATE sessions SET updated_at='2000-01-01T00:00:00Z'")
	require.NoError(t, err)
	// A reconciling push revisits every session without rewriting transcripts.
	require.NoError(t, s.effectiveSyncState().SetSyncState(ctx, transcriptRevisionBackfillStateKey, ""))
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	var changed int
	require.NoError(t, f.pg.QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE updated_at <> '2000-01-01T00:00:00Z'").Scan(&changed))
	require.Zero(t, changed)
}

func TestSessionSourceMissingWitnessDoesNotBlockPush(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	raw, err := sql.Open("sqlite3", f.local.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(ctx, "DELETE FROM session_source_witnesses WHERE session_id='mid'")
	require.NoError(t, err)
	_, err = f.sync().Push(ctx, true, nil)
	require.NoError(t, err)
	require.Len(t, f.sessionIDs(t), 3)
	store := &Store{pg: f.pg, ownedDB: f.pg}
	_, _, err = store.SessionSourceRevision(ctx, "mid")
	require.ErrorIs(t, err, db.ErrSessionRevisionUnavailable)
	for _, id := range []string{"old", "new"} {
		local, found, err := f.local.SessionSourceRevision(ctx, id)
		require.NoError(t, err)
		require.True(t, found)
		remote, found, err := store.SessionSourceRevision(ctx, id)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, local, remote)
	}
}

func TestSessionSourceEdits(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	s := f.sync()
	_, err := s.Push(ctx, true, nil)
	require.NoError(t, err)
	store := &Store{pg: f.pg, ownedDB: f.pg}
	compare := func(t *testing.T, match bool) {
		t.Helper()
		local, _, err := f.local.SessionSourceRevision(ctx, "old")
		require.NoError(t, err)
		remote, _, err := store.SessionSourceRevision(ctx, "old")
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
	compare(t, false)
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	compare(t, true)
	// Searchable dialogue is part of the replica proof, so changing it invalidates the revision.
	dialogue := "dialogue"
	message.DialogueText = &dialogue
	before, _, err = f.local.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.NoError(t, f.local.ReplaceSessionMessages(ctx, "old", []db.Message{message}))
	after, _, err = f.local.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.NotEqual(t, before, after)
	compare(t, false)
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	compare(t, true)
	// Rewriting the same searchable dialogue preserves the revision and replica match.
	before = after
	require.NoError(t, f.local.ReplaceSessionMessages(ctx, "old", []db.Message{message}))
	after, _, err = f.local.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.Equal(t, before, after)
	compare(t, true)
	for _, change := range []struct {
		name string
		edit func()
	}{
		{"sidechain", func() { message.IsSidechain = true }},
		{"sanitized", func() { message.Content = "a\x00b"; message.ContentLength = 3 }},
		{"claude ids", func() { message.ClaudeMessageID = "a|b"; message.ClaudeRequestID = "c" }},
		{"claude id boundary", func() { message.ClaudeMessageID = "a"; message.ClaudeRequestID = "b|c" }},
	} {
		t.Run(change.name, func(t *testing.T) {
			change.edit()
			require.NoError(t, f.local.ReplaceSessionMessages(ctx, "old", []db.Message{message}))
			compare(t, false)
			_, err = s.Push(ctx, false, nil)
			require.NoError(t, err)
			compare(t, true)
		})
	}
	var messageID, requestID string
	require.NoError(t, f.pg.QueryRowContext(ctx, "SELECT claude_message_id, claude_request_id FROM messages WHERE session_id='old' AND ordinal=0").Scan(&messageID, &requestID))
	require.Equal(t, "a", messageID)
	require.Equal(t, "b|c", requestID)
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
	_, found, err := store.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.True(t, found)
	_, err = f.pg.ExecContext(ctx, "ALTER TABLE messages RENAME TO saved_messages")
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, err := f.pg.ExecContext(cleanupCtx, "ALTER TABLE saved_messages RENAME TO messages")
		require.NoError(t, err)
	})
	_, found, err = store.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.True(t, found)
}

func TestSessionSourceLegacyReplica(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	_, err := f.sync().Push(ctx, true, nil)
	require.NoError(t, err)
	_, err = f.pg.ExecContext(ctx, "UPDATE sessions SET transcript_revision='1'")
	require.NoError(t, err)
	store := &Store{pg: f.pg, ownedDB: f.pg}
	_, _, err = store.SessionSourceRevision(ctx, "old")
	require.ErrorIs(t, err, db.ErrSessionRevisionUnavailable)
	_, err = f.sync().Push(ctx, true, nil)
	require.NoError(t, err)
	local, _, err := f.local.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	remote, found, err := store.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, local, remote)
}

func TestSessionSourceUnknownTokens(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	_, err := f.sync().Push(ctx, true, nil)
	require.NoError(t, err)
	store := &Store{pg: f.pg}
	for _, token := range []string{"malformed", db.SourceToken("revision", "other", "generation", "1:0123456789abcdef0123456789abcdef")} {
		_, err := f.pg.ExecContext(ctx, "UPDATE sessions SET transcript_revision=$1 WHERE id='old'", token)
		require.NoError(t, err)
		_, _, err = store.SessionSourceRevision(ctx, "old")
		require.ErrorIs(t, err, db.ErrSessionRevisionUnavailable)
	}
}

func TestSessionSourceUpgradeBackfill(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	s := f.sync()
	_, err := s.Push(ctx, true, nil)
	require.NoError(t, err)
	_, err = f.pg.ExecContext(ctx, "UPDATE sessions SET transcript_revision='1'")
	require.NoError(t, err)
	// Model a replica with all old backfills complete but no source-token pass.
	require.NoError(t, s.effectiveSyncState().SetSyncState(ctx, transcriptRevisionBackfillStateKey, ""))
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	s.afterPushBatch = cancel
	_, err = s.Push(interrupted, false, nil)
	require.ErrorIs(t, err, context.Canceled)
	store := &Store{pg: f.pg}
	ids := f.sessionIDs(t)
	require.Len(t, ids, 3)
	confirmed := 0
	for _, id := range ids {
		_, _, readErr := store.SessionSourceRevision(ctx, id)
		if readErr == nil {
			confirmed++
		} else {
			require.ErrorIs(t, readErr, db.ErrSessionRevisionUnavailable)
		}
	}
	require.Equal(t, 1, confirmed)
	s.afterPushBatch = nil
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	for _, id := range []string{"old", "mid", "new"} {
		local, _, err := f.local.SessionSourceRevision(ctx, id)
		require.NoError(t, err)
		remote, found, err := store.SessionSourceRevision(ctx, id)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, local, remote)
	}
}

func TestSessionSourceAppendKeepsPrefix(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	s := f.sync()
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	prefix := pgMessageCTID(t, f.pg, "old", 0)
	untouched := pgMessageCTID(t, f.pg, "mid", 0)
	require.NoError(t, f.local.InsertMessages(ctx, []db.Message{{SessionID: "old", Ordinal: 1, Role: "assistant", Content: "reply", ContentLength: 5, Timestamp: "2026-01-01T00:01:00Z"}}))
	local, _, err := f.local.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	store := &Store{pg: f.pg}
	remote, _, err := store.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.NotEqual(t, local, remote)
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, prefix, pgMessageCTID(t, f.pg, "old", 0))
	require.Equal(t, untouched, pgMessageCTID(t, f.pg, "mid", 0))
	remote, found, err := store.SessionSourceRevision(ctx, "old")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, local, remote)
	var content string
	require.NoError(t, f.pg.QueryRowContext(ctx, "SELECT content FROM messages WHERE session_id='old' AND ordinal=1").Scan(&content))
	require.Equal(t, "reply", content)
}
