//go:build fts5

package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSessionDeletionJournalRecordsHardDeletes(t *testing.T) {
	t.Parallel()
	database := coretest.Open(t)
	ctx := t.Context()
	for _, id := range []string{"del-1", "del-2", "keep-1"} {
		require.NoError(t, database.UpsertSession(ctx, db.Session{
			ID: id, Project: "p", Machine: "m", Agent: "a",
			CreatedAt: "2026-07-01T10:00:00.000Z",
		}))
	}
	before, err := database.SessionDeletionPublicationRevision(ctx)
	require.NoError(t, err)

	require.NoError(t, database.DeleteSession(ctx, "del-1"))
	_, err = database.DeleteSessions(ctx, []string{"del-2"})
	require.NoError(t, err)

	after, err := database.SessionDeletionPublicationRevision(ctx)
	require.NoError(t, err)
	require.Greater(t, after, before)

	delta, err := database.LoadSessionDeletionDelta(ctx, before, after, nil, nil)
	require.NoError(t, err)
	ids := make([]string, 0, len(delta))
	for _, d := range delta {
		assert.Equal(t, "p", d.Project)
		assert.Equal(t, "m", d.Machine)
		ids = append(ids, d.SessionID)
	}
	assert.ElementsMatch(t, []string{"del-1", "del-2"}, ids)

	machines, err := database.DeletedSessionMachinesByIDs(ctx, []string{"del-1", "del-2", "keep-1"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"del-1": "m", "del-2": "m"}, machines)

	allDeletedMachines, err := database.ListDeletedSessionMachines(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"del-1": "m", "del-2": "m"}, allDeletedMachines)

	// Window semantics: an empty half-open window yields no tombstones.
	empty, err := database.LoadSessionDeletionDelta(ctx, after, after, nil, nil)
	require.NoError(t, err)
	assert.Empty(t, empty)

	// Project filters exclude tombstones outside their scope.
	filtered, err := database.LoadSessionDeletionDelta(ctx, before, after, []string{"other"}, nil)
	require.NoError(t, err)
	assert.Empty(t, filtered)
}

func TestSessionDeletionJournalIgnoresSoftDeleteAndClearsOnReinsert(t *testing.T) {
	t.Parallel()
	database := coretest.Open(t)
	ctx := t.Context()
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: "sd-1", Project: "p", Machine: "m", Agent: "a",
		CreatedAt: "2026-07-01T10:00:00.000Z",
	}))
	before, err := database.SessionDeletionPublicationRevision(ctx)
	require.NoError(t, err)

	// Soft delete must not create a tombstone (soft-deleted sessions stay
	// live in the mirror; see deleteHardDeletedMirrorSessions semantics).
	require.NoError(t, database.SoftDeleteSession(ctx, "sd-1"))
	after, err := database.SessionDeletionPublicationRevision(ctx)
	require.NoError(t, err)
	delta, err := database.LoadSessionDeletionDelta(ctx, before, after, nil, nil)
	require.NoError(t, err)
	assert.Empty(t, delta)

	// Hard delete then re-insert: the re-insert flips the journal row back
	// to deleted=0, so a delta spanning both events yields no tombstone.
	n, err := database.DeleteSessionIfTrashed(ctx, "sd-1")
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	// DeleteSessionIfTrashed permanently excludes the id, which is a
	// business-level gate in UpsertSession unrelated to the deletion
	// journal under test here. Clear it directly so the re-insert below
	// exercises the journal's insert trigger.
	_, err = database.Writer().Exec(ctx,
		"DELETE FROM excluded_sessions WHERE id = ?", "sd-1")
	require.NoError(t, err)
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: "sd-1", Project: "p", Machine: "m", Agent: "a",
		CreatedAt: "2026-07-01T11:00:00.000Z",
	}))
	final, err := database.SessionDeletionPublicationRevision(ctx)
	require.NoError(t, err)
	delta, err = database.LoadSessionDeletionDelta(ctx, before, final, nil, nil)
	require.NoError(t, err)
	assert.Empty(t, delta)
}

func TestClassificationJournalCommitsChangesAndIgnoresNoOps(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(testing.TB) *db.DB
	}{
		{"normal", coretest.Open},
		{"fresh", coretest.TestFreshDB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := tc.open(t)
			ctx := t.Context()
			s := db.Session{ID: "worker", Project: "p", Machine: "m", Agent: "claude"}
			require.NoError(t, d.UpsertSession(ctx, s))
			before, err := d.SessionDeletionPublicationRevision(ctx)
			require.NoError(t, err)
			tx, err := d.Writer().Begin(ctx)
			require.NoError(t, err)
			_, err = tx.ExecContext(ctx, `UPDATE sessions SET relationship_type = 'subagent', is_automated = 1 WHERE id = 'worker'`)
			require.NoError(t, err)
			require.NoError(t, tx.Rollback())
			after, err := d.SessionDeletionPublicationRevision(ctx)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			s.RelationshipType = "subagent"
			require.NoError(t, d.UpsertSession(ctx, s))
			after, err = d.SessionDeletionPublicationRevision(ctx)
			require.NoError(t, err)
			assert.Equal(t, before+1, after)
			ids, err := d.LoadSessionDeletionChanges(ctx, before, after)
			require.NoError(t, err)
			assert.Equal(t, []string{"worker"}, ids)
			deleted, err := d.LoadSessionDeletionDelta(ctx, before, after, nil, nil)
			require.NoError(t, err)
			assert.Empty(t, deleted)
			require.NoError(t, d.UpsertSession(ctx, s))
			same, err := d.SessionDeletionPublicationRevision(ctx)
			require.NoError(t, err)
			assert.Equal(t, after, same)
			_, err = d.Writer().Exec(ctx, `UPDATE sessions SET is_automated = 1 WHERE id = 'worker'`)
			require.NoError(t, err)
			changed, err := d.SessionDeletionPublicationRevision(ctx)
			require.NoError(t, err)
			assert.Equal(t, after+1, changed)
		})
	}
}
