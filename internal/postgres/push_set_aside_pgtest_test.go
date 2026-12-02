//go:build pgtest

package postgres

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestFilteredResetClearsSetAsideBeforeAbort(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	s.projects = []string{"proj"}
	scope := pushSyncStateScope("", s.projects, nil)
	s.syncState = newScopedSyncStateStore(handoffSyncState{f.local}, scope, false)
	s.syncStateTarget = scope
	installRefusal(t, f, "NEW.id = 'mid'")
	pushUntilSetAside(t, s, 1)
	_, err := f.pg.ExecContext(t.Context(), `DELETE FROM sync_metadata WHERE key LIKE 'push_marker:%'`)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.afterPushBatch = cancel
	_, err = s.Push(ctx, false, nil)
	require.ErrorIs(t, err, context.Canceled)
	entries, err := readSetAsideSessions(t.Context(), s.syncState)
	require.NoError(t, err)
	require.Empty(t, entries)
	_, err = f.pg.ExecContext(t.Context(), `DROP TRIGGER refuse_session ON sessions`)
	require.NoError(t, err)
	s.afterPushBatch = nil
	_, err = s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.Contains(t, f.sessionIDs(t), "mid")
}

func TestDeletedAfterProjectMoveWithSetAside(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	s.projects = []string{"proj"}
	scope := pushSyncStateScope("", s.projects, nil)
	s.syncState = newScopedSyncStateStore(handoffSyncState{f.local}, scope, false)
	s.syncStateTarget = scope
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	installRefusal(t, f, "NEW.id = 'mid'")
	name := "changed"
	require.NoError(t, f.local.RefreshSessionName(t.Context(), "mid", &name))
	pushUntilSetAside(t, s, 1)
	sess, err := f.local.GetSession(t.Context(), "old")
	require.NoError(t, err)
	sess.Project = "other"
	require.NoError(t, f.local.UpsertSession(t.Context(), *sess))
	require.NoError(t, f.local.DeleteSession(t.Context(), "old"))
	_, err = s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.NotContains(t, f.sessionIDs(t), "old")
}

func TestDeleteSetAsideSessionRetriesCleanup(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	installRefusal(t, f, "NEW.id = 'mid'")
	name := "changed"
	require.NoError(t, f.local.RefreshSessionName(t.Context(), "mid", &name))
	pushUntilSetAside(t, s, 1)
	require.NoError(t, f.local.DeleteSession(t.Context(), "mid"))
	_, err = f.pg.ExecContext(t.Context(), `CREATE FUNCTION refuse_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'delete refused'; END $$; CREATE TRIGGER refuse_delete BEFORE DELETE ON sessions FOR EACH ROW EXECUTE FUNCTION refuse_delete()`)
	require.NoError(t, err)
	_, err = s.Push(t.Context(), false, nil)
	require.Error(t, err)
	_, err = f.pg.ExecContext(t.Context(), `DROP TRIGGER refuse_delete ON sessions; DROP TRIGGER refuse_session ON sessions`)
	require.NoError(t, err)
	result, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.False(t, result.Full)
	require.ElementsMatch(t, []string{"new", "old"}, f.sessionIDs(t))
}

func TestPushSetsAsideRefusedCodexPageMigration(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	const thread = "codex:11111111-1111-4111-8111-111111111111"
	const page = thread + "_22222222-2222-4222-8222-222222222222"
	path := "/example/rollout-2026-09-25T12-00-00-11111111-1111-4111-8111-111111111111_22222222-2222-4222-8222-222222222222.jsonl"
	old := db.Session{ID: thread, Agent: "codex", Project: "proj", Machine: "machine", FilePath: &path}
	require.NoError(t, f.local.UpsertSession(ctx, old))
	require.NoError(t, f.local.SetSessionDataVersion(ctx, thread, 130))
	_, err := f.sync().Push(ctx, false, nil)
	require.NoError(t, err)
	_, err = f.pg.ExecContext(ctx, `UPDATE sessions SET source_archive_id = 'another-archive' WHERE id = $1`, thread)
	require.NoError(t, err)
	require.NoError(t, f.local.DeleteSession(ctx, thread))
	old.ID = page
	old.ParentSessionID = new(thread)
	old.RelationshipType = "continuation"
	require.NoError(t, f.local.UpsertSession(ctx, old))
	require.NoError(t, f.local.UpsertSession(ctx, db.Session{ID: "healthy", Agent: "claude", Project: "proj", Machine: "machine"}))
	pushUntilSetAside(t, f.sync(), 1)
	require.Contains(t, f.sessionIDs(t), "healthy")
	require.NoError(t, f.local.SetSyncState(ctx, transcriptRevisionBackfillStateKey, ""))
	result, err := f.sync().Push(ctx, false, nil)
	require.NoError(t, err)
	require.True(t, result.Full)
	require.Zero(t, result.Errors)
	require.Contains(t, f.sessionIDs(t), thread)
	entries, err := readSetAsideSessions(ctx, f.local)
	require.NoError(t, err)
	require.Contains(t, entries[page].LastError, "cannot migrate Codex pages from another source archive")
	_, err = f.pg.ExecContext(ctx, `UPDATE sessions SET source_archive_id = '' WHERE id = $1`, thread)
	require.NoError(t, err)
	name := "updated page"
	require.NoError(t, f.local.RefreshSessionName(ctx, page, &name))
	result, err = f.sync().Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	require.Contains(t, f.sessionIDs(t), page)
}

func filteredRefusalEventuallyAdvances(t *testing.T) {
	f := newResumeFixture(t)
	sess, err := f.local.GetSession(t.Context(), "old")
	require.NoError(t, err)
	require.NotNil(t, sess)
	sess.Project = "other"
	require.NoError(t, f.local.UpsertSession(t.Context(), *sess))
	installRefusal(t, f, "NEW.id = 'mid'")
	s := f.sync()
	s.projects = []string{"proj"}
	scope := pushSyncStateScope("", s.projects, nil)
	s.syncState = newScopedSyncStateStore(handoffSyncState{f.local}, scope, false)
	s.syncStateTarget = scope
	pushUntilSetAside(t, s, 1)
	watermark, err := f.local.GetSyncState(t.Context(), "last_push_at:"+scope)
	require.NoError(t, err)
	require.NotEmpty(t, watermark)
	require.ElementsMatch(t, []string{"new"}, f.sessionIDs(t))
}

func multipleChangedSessionsSetAside(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	before, err := f.local.GetSyncState(t.Context(), "last_push_at")
	require.NoError(t, err)
	require.NotEmpty(t, before)
	installRefusal(t, f, "NEW.id IN ('mid', 'old')")
	name := "changed"
	for _, id := range []string{"mid", "old"} {
		require.NoError(t, f.local.RefreshSessionName(t.Context(), id, &name))
	}
	pushUntilSetAside(t, s, 2)
	after, err := f.local.GetSyncState(t.Context(), "last_push_at")
	require.NoError(t, err)
	require.Greater(t, after, before)
}

func TestNonRefusalFailureIsNotSetAside(t *testing.T) {
	f := newResumeFixture(t)
	_, err := f.pg.ExecContext(t.Context(), `CREATE FUNCTION outage() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.id <> 'new' THEN RAISE EXCEPTION 'disk full' USING ERRCODE = '53100'; END IF; RETURN NEW; END $$; CREATE TRIGGER outage BEFORE INSERT OR UPDATE ON sessions FOR EACH ROW EXECUTE FUNCTION outage()`)
	require.NoError(t, err)
	s := f.sync()
	for i := 0; i < 3; i++ {
		result, err := s.Push(t.Context(), false, nil)
		require.NoError(t, err)
		require.Equal(t, 2, result.Errors)
	}
	_, err = f.pg.ExecContext(t.Context(), `DROP TRIGGER outage ON sessions`)
	require.NoError(t, err)
	result, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	require.ElementsMatch(t, []string{"old", "mid", "new"}, f.sessionIDs(t))
}

func unreadableSetAsideRetriesOlderSession(t *testing.T) {
	f := newResumeFixture(t)
	installRefusal(t, f, "NEW.id = 'mid'")
	pushUntilSetAside(t, f.sync(), 1)
	require.NotContains(t, f.sessionIDs(t), "mid")
	require.NoError(t, f.local.SetSyncState(t.Context(), setAsideStateKey, "null"))
	result, err := f.sync().Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.True(t, result.Full)
	require.Equal(t, 1, result.Errors)
	_, err = f.pg.ExecContext(t.Context(), `DROP TRIGGER refuse_session ON sessions`)
	require.NoError(t, err)
	require.NoError(t, f.local.SetSyncState(t.Context(), setAsideStateKey, "{invalid"))
	result, err = f.sync().Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.True(t, result.Full)
	require.Contains(t, f.sessionIDs(t), "mid")
	raw, err := f.local.GetSyncState(t.Context(), setAsideStateKey)
	require.NoError(t, err)
	require.NotEqual(t, "{invalid", raw)
}

func revertedSessionClearsStatus(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	installRefusal(t, f, "NEW.id = 'mid'")
	name := "bad"
	require.NoError(t, f.local.RefreshSessionName(t.Context(), "mid", &name))
	pushUntilSetAside(t, s, 1)
	require.NoError(t, f.local.RefreshSessionName(t.Context(), "mid", nil))
	result, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	entries, err := readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	require.NotContains(t, entries, "mid", "the current version is back in sync")
}

func installRefusal(t *testing.T, f resumeFixture, condition string) {
	t.Helper()
	_, err := f.pg.ExecContext(t.Context(), fmt.Sprintf(`CREATE FUNCTION refuse_session() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF %s THEN RAISE EXCEPTION 'refused'; END IF; RETURN NEW; END $$; CREATE TRIGGER refuse_session BEFORE INSERT OR UPDATE ON sessions FOR EACH ROW EXECUTE FUNCTION refuse_session()`, condition))
	require.NoError(t, err)
}

func pushUntilSetAside(t *testing.T, s *Sync, failures int) {
	t.Helper()
	for i := 0; i <= setAsideLimit; i++ {
		result, err := s.Push(t.Context(), false, nil)
		require.NoError(t, err)
		if i < setAsideLimit {
			require.Equal(t, failures, result.Errors)
		} else {
			require.Zero(t, result.Errors)
		}
	}
}
