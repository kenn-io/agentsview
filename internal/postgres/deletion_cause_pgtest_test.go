//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureSchemaRepairsLegacySourceMissingDeletion(t *testing.T) {
	t.Parallel()
	pgURL := testPGStoreURL(t)
	ensureStoreSchema(t, pgURL)

	store, err := NewStore(t.Context(), pgURL, testSchema, true)
	require.NoError(t, err)
	defer store.Close()

	_, err = store.DB().ExecContext(t.Context(), `
		INSERT INTO sessions (
			id, machine, project, agent, message_count,
			user_message_count, deleted_at, source_deleted_at, deletion_cause
		) VALUES
			('source-single', 'machine', 'project', 'claude', 1, 1,
			 NOW(), NOW(), 'source_missing'),
			('source-batch', 'machine', 'project', 'claude', 1, 1,
			 NOW(), NOW(), 'source_missing'),
			('user-trash', 'machine', 'project', 'claude', 1, 1,
			 NOW(), NOW(), NULL)`)
	require.NoError(t, err)
	require.NoError(t, EnsureSchema(t.Context(), store.DB(), testSchema))

	var trashed bool
	require.NoError(t, store.DB().QueryRowContext(t.Context(),
		`SELECT deleted_at IS NOT NULL AND deletion_cause IS NULL FROM sessions WHERE id='user-trash'`,
	).Scan(&trashed))
	assert.True(t, trashed)

	visible, err := store.GetSession(t.Context(), "source-single")
	require.NoError(t, err)
	require.NotNil(t, visible)
	for _, id := range []string{"source-single", "source-batch"} {
		var deletedAt, sourceDeletedAt, cause *string
		require.NoError(t, store.DB().QueryRowContext(t.Context(), `
			SELECT deleted_at::text, source_deleted_at::text, deletion_cause
			FROM sessions WHERE id = $1`, id,
		).Scan(&deletedAt, &sourceDeletedAt, &cause))
		assert.Nil(t, deletedAt)
		assert.Nil(t, sourceDeletedAt)
		assert.Nil(t, cause)
	}

	require.NoError(t, store.SoftDeleteSession(t.Context(), "source-single"))
	count, err := store.SoftDeleteSessions(t.Context(), []string{"source-batch"})
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	for _, id := range []string{"source-single", "source-batch"} {
		var deletedAt *string
		require.NoError(t, store.DB().QueryRowContext(t.Context(),
			`SELECT deleted_at::text FROM sessions WHERE id = $1`, id,
		).Scan(&deletedAt))
		assert.NotNil(t, deletedAt)
	}
}

func TestPGTrashSubagentTree(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	url := testPGStoreURL(t)
	ensureStoreSchema(t, url)
	store, err := NewStore(ctx, url, testSchema, true)
	require.NoError(t, err)
	defer store.Close()

	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (id, machine, project, agent, parent_session_id, relationship_type, deleted_at) VALUES
			('root', 'machine', 'proj', 'claude', NULL, '', NULL),
			('child', 'machine', 'proj', 'claude', 'root', 'subagent', NULL),
			('leaf', 'machine', 'proj', 'claude', 'child', 'subagent', NULL),
			('prior', 'machine', 'proj', 'claude', 'root', 'subagent', '2020-01-01'),
			('fork', 'machine', 'proj', 'claude', 'root', 'fork', NULL)`)
	require.NoError(t, err)
	require.NoError(t, store.SoftDeleteSession(ctx, "root"))
	n, err := store.RestoreSession(ctx, "root")
	require.NoError(t, err)
	assert.EqualValues(t, 3, n)
	count, err := store.SoftDeleteSessions(ctx, []string{"child", "root"})
	require.NoError(t, err)
	assert.Equal(t, 3, count)
	n, err = store.DeleteSessionIfTrashed(ctx, "root")
	require.NoError(t, err)
	assert.EqualValues(t, 3, n)
	var remaining int
	require.NoError(t, store.DB().QueryRowContext(ctx, `SELECT count(*) FROM sessions
		WHERE (id = 'prior' AND deleted_at IS NOT NULL) OR (id = 'fork' AND deleted_at IS NULL)`).Scan(&remaining))
	assert.Equal(t, 2, remaining)
}
