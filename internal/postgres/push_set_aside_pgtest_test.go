//go:build pgtest

package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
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

func TestInterruptedPushDoesNotPersistRefusalCount(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	s.pushBatchSize = 0
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	name := "changed"
	require.NoError(t, f.local.RefreshSessionName(t.Context(), "mid", &name))
	installRefusal(t, f.pg, "NEW.id = 'mid' AND NEW.session_name IS DISTINCT FROM OLD.session_name")

	for range setAsideLimit {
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

func TestFullRetryCleansDeletedSessionsWhenHeldSessionStillRefused(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	name := "changed"
	require.NoError(t, f.local.RefreshSessionName(t.Context(), "mid", &name))
	installRefusal(t, f.pg, "NEW.id = 'mid' AND NEW.session_name IS DISTINCT FROM OLD.session_name")
	pushUntilSetAside(t, s, 1)
	require.NoError(t, f.local.DeleteSession(t.Context(), "old"))
	result, err := s.Push(t.Context(), true, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.Errors)
	require.NotContains(t, f.sessionIDs(t), "old")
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

func TestOwnershipConflictClearsSetAsideStatus(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	installRefusal(t, f.pg, "NEW.id = 'mid'")
	name := "changed"
	require.NoError(t, f.local.RefreshSessionName(t.Context(), "mid", &name))
	pushUntilSetAside(t, s, 1)
	_, err = f.pg.ExecContext(t.Context(), `DROP TRIGGER refuse_session ON sessions; UPDATE sessions SET machine = 'other-machine', owner_marker = 'other-owner' WHERE id = 'mid'`)
	require.NoError(t, err)

	result, err := s.Push(t.Context(), true, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.SkippedConflicts)
	entries, err := readSetAsideSessions(t.Context(), f.local)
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
		if i == 0 {
			path[i] = '/'
		} else if i%60 == 0 {
			path[i] = '/'
		} else {
			path[i] = alphabet[random.Intn(len(alphabet))]
		}
	}
	require.NoError(t, f.local.UpsertSession(t.Context(), db.Session{
		ID: "long-cwd", Project: "proj", Machine: "machine", Agent: "claude",
		Cwd: string(path),
	}))
	sess, err := f.local.GetSession(t.Context(), "long-cwd")
	require.NoError(t, err)
	require.NotNil(t, sess)
	marker, err := s.pushMarkerID(t.Context())
	require.NoError(t, err)
	tx, err := f.pg.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	pushErr := s.pushSession(t.Context(), tx, *sess, marker, nil)
	var pgErr *pgconn.PgError
	require.Error(t, pushErr)
	require.True(t, errors.As(pushErr, &pgErr))
	require.Equal(t, "54000", pgErr.Code)
	require.Equal(t, "sessions", pgErr.TableName)
	require.Equal(t, "idx_sessions_cwd", pgErr.ConstraintName)
	require.NoError(t, tx.Rollback())
	pushUntilSetAside(t, s, 1)
	entries, err := readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	require.Equal(t, setAsideLimit, entries["long-cwd"].Failures)
	require.Contains(t, entries["long-cwd"].LastError, "SQLSTATE 54000")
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

	name = "changed again"
	for _, id := range []string{"old", "mid", "new"} {
		require.NoError(t, f.local.RefreshSessionName(t.Context(), id, &name))
	}
	_, err = f.pg.ExecContext(t.Context(), `CREATE FUNCTION pause_all() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'replica paused' USING ERRCODE = 'P0001', TABLE = 'sessions', CONSTRAINT = 'pause_all'; END $$; CREATE TRIGGER pause_all BEFORE INSERT OR UPDATE ON sessions FOR EACH STATEMENT EXECUTE FUNCTION pause_all()`)
	require.NoError(t, err)
	for range setAsideLimit {
		result, err := s.Push(t.Context(), false, nil)
		require.NoError(t, err)
		require.Equal(t, 3, result.Errors)
		entries, err := readSetAsideSessions(t.Context(), f.local)
		require.NoError(t, err)
		require.Empty(t, entries)
	}
	_, err = f.pg.ExecContext(t.Context(), `DROP TRIGGER pause_all ON sessions`)
	require.NoError(t, err)
	result, err = s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	require.ElementsMatch(t, []string{"mid", "new", "old"}, f.sessionIDs(t))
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

	_, err = f.pg.ExecContext(t.Context(), `ALTER TABLE sessions DROP CONSTRAINT refuse_mid_check`)
	require.NoError(t, err)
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
		FilePath: &path, MessageCount: 1,
	}))
	require.NoError(t, f.local.InsertMessages(ctx, []db.Message{{
		SessionID: thread, Ordinal: 0, Role: "assistant", Content: "saved answer",
		SourceUUID: "saved-answer",
	}}))
	require.NoError(t, f.local.SetSessionDataVersion(ctx, thread, 130))
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	store := &Store{pg: f.pg}
	_, err = store.PinMessage(ctx, thread, 0, new("saved remotely"))
	require.NoError(t, err)
	require.NoError(t, f.local.DeleteSession(ctx, thread))
	require.NoError(t, f.local.UpsertSession(ctx, db.Session{
		ID: page, Agent: "codex", Project: "proj", Machine: "machine",
		FilePath: &path, ParentSessionID: new(thread), RelationshipType: "continuation",
		MessageCount: 1,
	}))
	require.NoError(t, f.local.InsertMessages(ctx, []db.Message{{
		SessionID: page, Ordinal: 0, Role: "assistant", Content: "saved answer",
		SourceUUID: "saved-answer",
	}}))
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

	var threadExists bool
	require.NoError(t, f.pg.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM sessions WHERE id = $1)`, thread,
	).Scan(&threadExists))
	require.True(t, threadExists, "a failed migration keeps the old thread")
	pins, err := store.ListPinnedMessages(ctx, thread, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	require.Equal(t, "saved remotely", *pins[0].Note)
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
