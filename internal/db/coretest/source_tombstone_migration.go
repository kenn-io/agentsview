package coretest

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func AssertSessionState(
	t *testing.T, d *db.DB, id string, wantDeleted, wantSourceMissing bool,
) {
	t.Helper()

	var deletedAt, cause, sourceMissingAt sql.NullString
	require.NoError(t, d.Reader().QueryRow(t.Context(),
		"SELECT deleted_at, deletion_cause, source_missing_at "+
			"FROM sessions WHERE id = ?", id,
	).Scan(&deletedAt, &cause, &sourceMissingAt))
	assert.Equal(t, wantDeleted, deletedAt.Valid)
	assert.False(t, cause.Valid)
	assert.Equal(t, wantSourceMissing, sourceMissingAt.Valid)
}
