//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeleteSetAsideSessionRetriesCleanup(t *testing.T) {
	t.Parallel()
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
