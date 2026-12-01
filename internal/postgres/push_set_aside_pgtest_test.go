//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFilteredRefusalEventuallyAdvances(t *testing.T) {
	f := newResumeFixture(t)
	_, err := f.pg.ExecContext(t.Context(), `CREATE FUNCTION refuse_review() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.id = 'mid' THEN RAISE EXCEPTION 'refused'; END IF; RETURN NEW; END $$; CREATE TRIGGER refuse_review BEFORE INSERT OR UPDATE ON sessions FOR EACH ROW EXECUTE FUNCTION refuse_review()`)
	require.NoError(t, err)
	s := f.sync()
	s.projects = []string{"proj"}
	for i := 0; i < 4; i++ {
		res, err := s.Push(t.Context(), false, nil)
		require.NoError(t, err)
		if i < 3 {
			require.Equal(t, 1, res.Errors)
		} else {
			require.Zero(t, res.Errors, "unchanged refusal should be set aside")
		}
	}
}

func TestDeletedAfterRefusal(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := f.pg.ExecContext(t.Context(), `CREATE FUNCTION refuse_review() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.id = 'mid' THEN RAISE EXCEPTION 'refused'; END IF; RETURN NEW; END $$; CREATE TRIGGER refuse_review BEFORE INSERT OR UPDATE ON sessions FOR EACH ROW EXECUTE FUNCTION refuse_review()`)
	require.NoError(t, err)
	for i := 0; i < 4; i++ {
		res, e := s.Push(t.Context(), false, nil)
		require.NoError(t, e)
		if i < 3 {
			require.Equal(t, 1, res.Errors)
		} else {
			require.Zero(t, res.Errors)
		}
	}
	require.NoError(t, f.local.DeleteSession(t.Context(), "old"))
	_, err = s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.NotContains(t, f.sessionIDs(t), "old", "deleted local session must leave PostgreSQL")
}

func TestRevertedSessionClearsStatus(t *testing.T) {
	f := newResumeFixture(t)
	s := f.sync()
	_, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	_, err = f.pg.ExecContext(t.Context(), `CREATE FUNCTION refuse_review() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.id = 'mid' THEN RAISE EXCEPTION 'refused'; END IF; RETURN NEW; END $$; CREATE TRIGGER refuse_review BEFORE INSERT OR UPDATE ON sessions FOR EACH ROW EXECUTE FUNCTION refuse_review()`)
	require.NoError(t, err)
	name := "bad"
	require.NoError(t, f.local.RefreshSessionName(t.Context(), "mid", &name))
	for i := 0; i < 4; i++ {
		res, e := s.Push(t.Context(), false, nil)
		require.NoError(t, e)
		if i < 3 {
			require.Equal(t, 1, res.Errors)
		} else {
			require.Zero(t, res.Errors)
		}
	}
	require.NoError(t, f.local.RefreshSessionName(t.Context(), "mid", nil))
	result, err := s.Push(t.Context(), false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	entries, err := readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	require.NotContains(t, entries, "mid", "the current version is back in sync")
}

func TestSharedPostgresFailureIsNotSetAside(t *testing.T) {
	f := newResumeFixture(t)
	_, err := f.pg.ExecContext(t.Context(), `CREATE FUNCTION deny_writes() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'permission denied' USING ERRCODE = '42501'; END $$; CREATE TRIGGER deny_writes BEFORE INSERT OR UPDATE ON sessions FOR EACH ROW EXECUTE FUNCTION deny_writes()`)
	require.NoError(t, err)
	s := f.sync()
	for i := 0; i < 4; i++ {
		result, err := s.Push(t.Context(), false, nil)
		require.NoError(t, err)
		require.Equal(t, 3, result.Errors)
	}
	entries, err := readSetAsideSessions(t.Context(), f.local)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestSetAsidePrunesChangedProject(t *testing.T) {
	f := newResumeFixture(t)
	entries := setAsideSessions{"mid": {Failures: setAsideLimit}}
	sess, err := f.local.GetSession(t.Context(), "mid")
	require.NoError(t, err)
	require.NotNil(t, sess)
	sess.Project = "other"
	require.NoError(t, f.local.UpsertSession(t.Context(), *sess))
	require.NoError(t, entries.prune(t.Context(), f.local, []string{"proj"}, nil))
	require.Empty(t, entries)
}
