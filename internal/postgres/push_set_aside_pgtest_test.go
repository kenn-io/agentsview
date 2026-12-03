//go:build pgtest

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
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
	installRefusal(t, f.pg, "NEW.id = 'mid'")
	pushUntilSetAside(t, s, 1)
	watermark, err := f.local.GetSyncState(t.Context(), "last_push_at:"+scope)
	require.NoError(t, err)
	require.NotEmpty(t, watermark)
	require.NotContains(t, f.sessionIDs(t), "mid")
	_, err = f.pg.ExecContext(t.Context(), `DELETE FROM sync_metadata WHERE key LIKE 'push_marker:%'`)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.afterPushBatch = cancel
	_, err = s.Push(ctx, false, nil)
	require.ErrorIs(t, err, context.Canceled)
	_, err = f.pg.ExecContext(t.Context(), `DROP TRIGGER refuse_session ON sessions`)
	require.NoError(t, err)
	s.afterPushBatch = nil
	_, err = s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.Contains(t, f.sessionIDs(t), "mid")
}

func TestInterruptedPushDoesNotPersistRefusalCount(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	name := "changed"
	require.NoError(t, f.local.RefreshSessionName(t.Context(), "mid", &name))
	installRefusal(t, f.pg, "NEW.id = 'mid' AND NEW.session_name IS DISTINCT FROM OLD.session_name")

	ctx, cancel := context.WithCancel(t.Context())
	s.afterPushBatch = cancel
	result, err := s.Push(ctx, false, nil)
	cancel()
	s.afterPushBatch = nil
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, result.Errors)

	entries, err := readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	require.NotContains(t, entries, "mid",
		"an interrupted push must leave refusal counts unchanged")
}

func TestArchiveIdentityRepairSetsAsideRefusal(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.NoError(t, f.local.SetArchiveIdentityForTest(t.Context(), "repaired", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"))
	installRefusal(t, f.pg, "NEW.id = 'mid' AND NEW.source_archive_id IS DISTINCT FROM OLD.source_archive_id")
	pushUntilSetAside(t, s, 1)
	id, err := f.local.GetSyncState(t.Context(), lastPushSourceArchiveIDKey)
	require.NoError(t, err)
	require.Equal(t, "repaired", id)
}

func TestErroredRequestedFullPushSkipsHeldSessionOnBackfill(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	name := "changed"
	require.NoError(t, f.local.RefreshSessionName(t.Context(), "mid", &name))
	installRefusal(t, f.pg, "NEW.id = 'mid' AND NEW.session_name IS DISTINCT FROM OLD.session_name")
	pushUntilSetAside(t, s, 1)
	require.NoError(t, f.local.DeleteSession(t.Context(), "old"))
	ordinary, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.False(t, ordinary.Full)
	require.Zero(t, ordinary.Errors)
	require.NotContains(t, f.sessionIDs(t), "old")
	require.NoError(t, f.local.SetSyncState(t.Context(), transcriptRevisionBackfillStateKey, ""))
	result, err := s.Push(t.Context(), true, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.Errors)
	result, err = s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	marker, err := f.local.GetSyncState(t.Context(), transcriptRevisionBackfillStateKey)
	require.NoError(t, err)
	require.NotEmpty(t, marker)
}

func TestDeletedHeldSessionCleanupRetriesAfterFailure(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	s := f.sync()
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	name := "changed"
	require.NoError(t, f.local.RefreshSessionName(ctx, "mid", &name))
	installRefusal(t, f.pg, "NEW.id = 'mid' AND NEW.session_name IS DISTINCT FROM OLD.session_name")
	pushUntilSetAside(t, s, 1)
	require.NoError(t, f.local.DeleteSession(ctx, "mid"))
	_, err = f.pg.ExecContext(ctx, `CREATE FUNCTION block_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'blocked'; END $$; CREATE TRIGGER block_delete BEFORE DELETE ON sessions FOR EACH ROW EXECUTE FUNCTION block_delete()`)
	require.NoError(t, err)
	_, err = s.Push(ctx, false, nil)
	require.ErrorContains(t, err, "blocked")
	require.Contains(t, f.sessionIDs(t), "mid")
	_, err = f.pg.ExecContext(ctx, `DROP TRIGGER block_delete ON sessions`)
	require.NoError(t, err)
	result, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	require.NotContains(t, f.sessionIDs(t), "mid")
	pending, err := f.local.GetSyncState(ctx, setAsideCleanupKey)
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestDeletedHeldCodexPageRetriesThreadCleanup(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	s := f.sync()
	const thread = "codex:11111111-1111-4111-8111-111111111111"
	const page = thread + "_22222222-2222-4222-8222-222222222222"
	path := "/example/rollout-2026-09-25T12-00-00-11111111-1111-4111-8111-111111111111_22222222-2222-4222-8222-222222222222.jsonl"
	old := db.Session{ID: thread, Agent: "codex", Project: "proj", Machine: "machine", FilePath: &path}
	require.NoError(t, f.local.UpsertSession(ctx, old))
	require.NoError(t, f.local.SetSessionDataVersion(ctx, thread, 130))
	require.NoError(t, f.local.InsertMessages(ctx, []db.Message{{
		SessionID: thread, Ordinal: 0, Role: "user", Content: "old conversation",
	}}))
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.NoError(t, f.local.DeleteSession(ctx, thread))
	old.ID = page
	old.ParentSessionID = new(thread)
	old.RelationshipType = "continuation"
	require.NoError(t, f.local.UpsertSession(ctx, old))
	installRefusal(t, f.pg, fmt.Sprintf("NEW.id = '%s'", page))
	pushUntilSetAside(t, s, 1)
	require.Contains(t, f.sessionIDs(t), thread)

	require.NoError(t, f.local.DeleteSession(ctx, page))
	result, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.False(t, result.Full, "deleting a held page should use ordinary cleanup")
	require.NotContains(t, f.sessionIDs(t), thread,
		"deleting the held page must retry the retained thread deletion")
	var messages int
	require.NoError(t, f.pg.QueryRowContext(ctx,
		`SELECT count(*) FROM messages WHERE session_id = $1`, thread,
	).Scan(&messages))
	require.Zero(t, messages, "the retained Codex transcript must be deleted with its thread")
}

func TestOrdinaryPushDoesNotReconcilePermanentDeletionWithoutSetAside(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.NoError(t, f.local.DeleteSession(t.Context(), "old"))

	result, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	require.Contains(t, f.sessionIDs(t), "old")
}

func TestFilteredDeletionUsesTombstoneProject(t *testing.T) {
	for _, tc := range []struct {
		name, filter string
		wantDeleted  bool
	}{
		{name: "move_into_scope", filter: "project-b", wantDeleted: true},
		{name: "move_out_of_scope", filter: "project-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResumeFixture(t)
			ctx := t.Context()
			const id = "moved-and-deleted"
			project := "project-a"
			require.NoError(t, f.local.UpsertSession(ctx, db.Session{
				ID: id, Agent: "claude", Project: project, Machine: "machine",
			}))
			_, err := f.sync().Push(ctx, false, nil)
			require.NoError(t, err)

			s := f.sync()
			s.projects = []string{tc.filter}
			scope := pushSyncStateScope("", s.projects, nil)
			s.syncState = newScopedSyncStateStore(handoffSyncState{f.local}, scope, false)
			s.syncStateTarget = scope
			_, err = s.Push(ctx, false, nil)
			require.NoError(t, err)

			if tc.name == "move_into_scope" {
				project = "project-b"
				require.NoError(t, f.local.UpsertSession(ctx, db.Session{
					ID: id, Agent: "claude", Project: project, Machine: "machine",
				}))
			}
			installRefusal(t, f.pg, "NEW.id = 'moved-and-deleted' AND NEW.session_name IS DISTINCT FROM OLD.session_name")
			name := "changed"
			require.NoError(t, f.local.RefreshSessionName(ctx, id, &name))
			pushUntilSetAside(t, s, 1)
			if tc.name == "move_out_of_scope" {
				project = "project-b"
				require.NoError(t, f.local.UpsertSession(ctx, db.Session{
					ID: id, Agent: "claude", Project: project, Machine: "machine",
				}))
			}
			require.NoError(t, f.local.DeleteSession(ctx, id))
			_, err = s.Push(ctx, false, nil)
			require.NoError(t, err)
			if tc.wantDeleted {
				require.NotContains(t, f.sessionIDs(t), id)
			} else {
				require.Contains(t, f.sessionIDs(t), id)
			}
		})
	}
}

func TestPGExcludedSessionClearsSetAsideStatus(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	installRefusal(t, f.pg, "NEW.id = 'mid'")
	name := "changed"
	require.NoError(t, f.local.RefreshSessionName(t.Context(), "mid", &name))
	pushUntilSetAside(t, s, 1)

	entries, err := readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	require.Contains(t, entries, "mid")
	_, err = f.pg.ExecContext(t.Context(), `INSERT INTO excluded_sessions (id) VALUES ('mid')`)
	require.NoError(t, err)
	name = "changed again"
	require.NoError(t, f.local.RefreshSessionName(t.Context(), "mid", &name))
	result, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	entries, err = readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	require.NotContains(t, entries, "mid")
}

func TestPushSetsAsideSessionWithLongIndexedWorkingDirectory(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	path := make([]byte, 6000)
	random := rand.New(rand.NewSource(1))
	for i := range path {
		if i%60 == 0 {
			path[i] = '/'
		} else {
			path[i] = alphabet[random.Intn(len(alphabet))]
		}
	}
	require.NoError(t, f.local.UpsertSession(t.Context(), db.Session{
		ID: "long-cwd", Project: "proj", Machine: "machine", Agent: "claude",
		Cwd: string(path),
	}))
	pushUntilSetAside(t, s, 1)
	entries, err := readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	require.Equal(t, setAsideLimit, entries["long-cwd"].Failures)
	require.Contains(t, entries["long-cwd"].LastError, "SQLSTATE 54000")
}

func TestPushSetsAsideSessionWithLongIndexedBranch(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	branch := make([]byte, 6000)
	random := rand.New(rand.NewSource(1))
	for i := range branch {
		branch[i] = alphabet[random.Intn(len(alphabet))]
	}
	require.NoError(t, f.local.UpsertSession(t.Context(), db.Session{
		ID: "long-branch", Project: "proj", Machine: "machine", Agent: "claude", GitBranch: string(branch),
	}))
	pushUntilSetAside(t, s, 1)
	require.NotContains(t, f.sessionIDs(t), "long-branch")
	entries, err := readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	require.Equal(t, setAsideLimit, entries["long-branch"].Failures)
}

func TestSharedConstraintRefusalDoesNotSetAsideSessions(t *testing.T) {
	t.Parallel()
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	name := "changed"
	for _, id := range []string{"old", "mid", "new"} {
		require.NoError(t, f.local.RefreshSessionName(t.Context(), id, &name))
	}
	_, err = f.pg.ExecContext(t.Context(), `ALTER TABLE sessions ADD CONSTRAINT shared_refusal CHECK (false) NOT VALID`)
	require.NoError(t, err)
	for range setAsideLimit {
		result, err := s.Push(t.Context(), false, nil)
		require.NoError(t, err)
		require.Equal(t, 3, result.Errors)
		entries, err := readSetAsideSessions(t.Context(), f.local)
		require.NoError(t, err)
		require.Empty(t, entries)
	}
	_, err = f.pg.ExecContext(t.Context(), `ALTER TABLE sessions DROP CONSTRAINT shared_refusal`)
	require.NoError(t, err)
	result, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	require.ElementsMatch(t, []string{"mid", "new", "old"}, f.sessionIDs(t))

}

func TestSharedColumnCheckDoesNotSetAsideSessions(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	for _, id := range []string{"old", "mid", "new"} {
		name := "changed " + id
		require.NoError(t, f.local.RefreshSessionName(t.Context(), id, &name))
	}
	_, err = f.pg.ExecContext(t.Context(), `ALTER TABLE sessions ADD CONSTRAINT refuse_project CHECK (project <> 'proj') NOT VALID`)
	require.NoError(t, err)

	for range setAsideLimit {
		result, err := s.Push(t.Context(), false, nil)
		require.NoError(t, err)
		require.Equal(t, 3, result.Errors)
	}
	entries, err := readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestSessionCheckConstraintRefusalSetsAsideSession(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	_, err = f.pg.ExecContext(t.Context(), `ALTER TABLE sessions ADD CONSTRAINT refuse_mid_check CHECK (id <> 'mid') NOT VALID`)
	require.NoError(t, err)
	name := "changed"
	require.NoError(t, f.local.RefreshSessionName(t.Context(), "mid", &name))

	pushUntilSetAside(t, s, 1)
	entries, err := readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	require.Equal(t, setAsideLimit, entries["mid"].Failures)

}

func TestMessageConstraintRefusalSetsAsideSession(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	_, err = f.pg.ExecContext(t.Context(), `ALTER TABLE messages ADD CONSTRAINT refuse_mid_message CHECK (session_id <> 'mid') NOT VALID`)
	require.NoError(t, err)
	require.NoError(t, f.local.ReplaceSessionMessages(t.Context(), "mid", []db.Message{{
		SessionID: "mid", Ordinal: 0, Role: "user", Content: "changed",
	}}))

	pushUntilSetAside(t, s, 1)
	entries, err := readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	require.Equal(t, setAsideLimit, entries["mid"].Failures)
	require.Contains(t, f.sessionIDs(t), "old")
	require.Contains(t, f.sessionIDs(t), "new")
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
	require.NoError(t, f.local.DeleteSession(ctx, thread))
	old.ID = page
	old.ParentSessionID = new(thread)
	old.RelationshipType = "continuation"
	require.NoError(t, f.local.UpsertSession(ctx, old))
	require.NoError(t, f.local.UpsertSession(ctx, db.Session{ID: "healthy", Agent: "claude", Project: "proj", Machine: "machine"}))
	installRefusal(t, f.pg, fmt.Sprintf("NEW.id = '%s'", page))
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
	require.Contains(t, entries[page].LastError, "refused")
}

func TestCodexSiblingRetriesAfterRefusedPageChanges(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	s := f.sync()
	const thread = "codex:11111111-1111-4111-8111-111111111111"
	const pageA = thread + "_22222222-2222-4222-8222-222222222222"
	const pageB = thread + "_33333333-3333-4333-8333-333333333333"
	pathA := "/example/rollout-2026-09-25T12-00-00-11111111-1111-4111-8111-111111111111_22222222-2222-4222-8222-222222222222.jsonl"
	pathB := "/example/rollout-2026-09-25T12-00-00-11111111-1111-4111-8111-111111111111_33333333-3333-4333-8333-333333333333.jsonl"
	old := db.Session{ID: thread, Agent: "codex", Project: "proj", Machine: "machine", FilePath: &pathA}
	require.NoError(t, f.local.UpsertSession(ctx, old))
	require.NoError(t, f.local.SetSessionDataVersion(ctx, thread, 130))
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.NoError(t, f.local.DeleteSession(ctx, thread))
	for id, path := range map[string]string{pageA: pathA, pageB: pathB} {
		require.NoError(t, f.local.UpsertSession(ctx, db.Session{
			ID: id, Agent: "codex", Project: "proj", Machine: "machine", FilePath: &path,
			ParentSessionID: new(thread), RelationshipType: "continuation",
		}))
	}
	installRefusal(t, f.pg, fmt.Sprintf("NEW.id = '%s' AND NEW.session_name IS DISTINCT FROM 'fixed'", pageA))
	pushUntilSetAside(t, s, 2)
	entries, err := readSetAsideSessions(ctx, f.local)
	require.NoError(t, err)
	require.Contains(t, entries, pageA)
	require.Contains(t, entries, pageB)
	name := "fixed"
	require.NoError(t, f.local.RefreshSessionName(ctx, pageA, &name))
	result, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	require.Contains(t, f.sessionIDs(t), pageA)
	require.Contains(t, f.sessionIDs(t), pageB)
}

func TestCodexSiblingRetrySurvivesInterruptedAutomaticRepublish(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	s := f.sync()
	const thread = "codex:11111111-1111-4111-8111-111111111111"
	const pageA = thread + "_22222222-2222-4222-8222-222222222222"
	const pageB = thread + "_33333333-3333-4333-8333-333333333333"
	pathA := "/example/rollout-2026-09-25T12-00-00-11111111-1111-4111-8111-111111111111_22222222-2222-4222-8222-222222222222.jsonl"
	pathB := "/example/rollout-2026-09-25T12-00-00-11111111-1111-4111-8111-111111111111_33333333-3333-4333-8333-333333333333.jsonl"
	old := db.Session{ID: thread, Agent: "codex", Project: "proj", Machine: "machine", FilePath: &pathA}
	require.NoError(t, f.local.UpsertSession(ctx, old))
	require.NoError(t, f.local.SetSessionDataVersion(ctx, thread, 130))
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.NoError(t, f.local.DeleteSession(ctx, thread))
	endedA := "2026-03-01T00:00:00Z"
	endedB := "2026-02-01T00:00:00Z"
	for _, session := range []db.Session{
		{ID: pageA, Agent: "codex", Project: "proj", Machine: "machine", FilePath: &pathA,
			ParentSessionID: new(thread), RelationshipType: "continuation", EndedAt: &endedA},
		{ID: pageB, Agent: "codex", Project: "proj", Machine: "machine", FilePath: &pathB,
			ParentSessionID: new(thread), RelationshipType: "continuation", EndedAt: &endedB},
	} {
		require.NoError(t, f.local.UpsertSession(ctx, session))
	}
	installRefusal(t, f.pg,
		fmt.Sprintf("NEW.id = '%s' AND NEW.session_name IS DISTINCT FROM 'fixed'", pageA),
	)
	pushUntilSetAside(t, s, 2)
	entries, err := readSetAsideSessions(ctx, f.local)
	require.NoError(t, err)
	require.Contains(t, entries, pageA)
	require.Contains(t, entries, pageB)
	name := "fixed"
	require.NoError(t, f.local.RefreshSessionName(ctx, pageA, &name))
	require.NoError(t, f.local.SetSyncState(ctx, transcriptRevisionBackfillStateKey, ""))

	pushCtx, cancel := context.WithCancel(ctx)
	s.afterPushBatch = cancel
	interrupted, err := s.Push(pushCtx, false, nil)
	cancel()
	s.afterPushBatch = nil
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, interrupted.Full, "the backfill should start an automatic full republish")
	require.Equal(t, 1, interrupted.SessionsPushed)
	require.Contains(t, f.sessionIDs(t), pageA)
	require.NotContains(t, f.sessionIDs(t), pageB)

	resumed, err := f.sync().Push(ctx, false, nil)
	require.NoError(t, err)
	require.True(t, resumed.Full)
	require.Zero(t, resumed.Errors)
	require.Contains(t, f.sessionIDs(t), pageB,
		"a committed Codex sibling must keep its retry thread eligible after resume")
}

func TestPushSetsAsideCodexPageOwnershipConflict(t *testing.T) {
	f := newResumeFixture(t)
	ctx := t.Context()
	s := f.sync()
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)

	const thread = "codex:11111111-1111-4111-8111-111111111111"
	const page = thread + "_22222222-2222-4222-8222-222222222222"
	path := "/example/rollout-2026-09-25T12-00-00-11111111-1111-4111-8111-111111111111_22222222-2222-4222-8222-222222222222.jsonl"
	require.NoError(t, f.local.UpsertSession(ctx, db.Session{
		ID: thread, Agent: "codex", Project: "proj", Machine: "machine",
		FilePath: &path,
	}))
	require.NoError(t, f.local.SetSessionDataVersion(ctx, thread, 130))
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.NoError(t, f.local.DeleteSession(ctx, thread))
	require.NoError(t, f.local.UpsertSession(ctx, db.Session{
		ID: page, Agent: "codex", Project: "proj", Machine: "machine",
		FilePath: &path, ParentSessionID: new(thread), RelationshipType: "continuation",
	}))
	require.NoError(t, f.local.UpsertSession(ctx, db.Session{
		ID: "healthy", Agent: "claude", Project: "proj", Machine: "machine",
	}))
	_, err = f.pg.ExecContext(ctx,
		`INSERT INTO sessions(id, project, agent, machine, owner_marker) VALUES($1,'proj','codex','another-machine','another-owner')`,
		page,
	)
	require.NoError(t, err)

	pushUntilSetAside(t, s, 1)
	entries, err := readSetAsideSessions(ctx, f.local)
	require.NoError(t, err)
	require.Equal(t, setAsideLimit, entries[page].Failures)
	require.Contains(t, entries[page].LastError, "ownership conflict")
	require.Contains(t, f.sessionIDs(t), "healthy")
}

func installRefusal(t *testing.T, pg *sql.DB, condition string) {
	t.Helper()
	_, err := pg.ExecContext(t.Context(), fmt.Sprintf(`CREATE FUNCTION refuse_session() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF %s THEN RAISE EXCEPTION 'refused' USING ERRCODE = '23514', TABLE = 'sessions', COLUMN = 'id', CONSTRAINT = 'refuse_session'; END IF; RETURN NEW; END $$; CREATE TRIGGER refuse_session BEFORE INSERT OR UPDATE ON sessions FOR EACH ROW EXECUTE FUNCTION refuse_session()`, condition))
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
