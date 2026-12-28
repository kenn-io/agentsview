package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureProjectIdentityBackfillVerifiesCompleteSnapshotSetOnce(
	t *testing.T,
) {
	d := coretest.Open(t)
	ctx := t.Context()
	_, err := d.Writer().ExecContext(ctx, `
		INSERT INTO background_migrations (
			name, state, total_items, completed_items, completed_at
		) VALUES (?, 'completed', 0, 0, strftime('%Y-%m-%dT%H:%M:%fZ','now'))`,
		db.ProjectIdentityBackfillName)
	require.NoError(t, err)

	require.NoError(t, d.EnsureProjectIdentityBackfillQueued(ctx))
	var verified string
	require.NoError(t, d.Reader().QueryRowContext(ctx,
		`SELECT value FROM stats WHERE key = ?`,
		db.ProjectIdentityBackfillVerifiedKey,
	).Scan(&verified))
	assert.Equal(t, "1", verified)
}
