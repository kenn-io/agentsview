package db_test

import (
	"database/sql"
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateSessionCwdByIdentityScopesSourceOwnership(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	path := "cursor-project/agent-transcripts/scoped.jsonl"
	otherPath := "other-project/agent-transcripts/scoped.jsonl"
	const id = "cursor:scoped"
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: id, Agent: "cursor", FilePath: &path, Cwd: "/work/old",
	}))
	require.NoError(t, d.SetSessionDataVersion(t.Context(), id, db.CurrentDataVersion()))

	updated, err := d.UpdateSessionCwdByIdentity(t.Context(),
		id, otherPath, "cursor", "/work/wrong-source",
	)
	require.NoError(t, err)
	assert.False(t, updated)
	stored, err := d.GetSession(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "/work/old", stored.Cwd)

	updated, err = d.UpdateSessionCwdByIdentity(t.Context(),
		id, path, "cursor", "/work/new",
	)
	require.NoError(t, err)
	assert.True(t, updated)
	stored, err = d.GetSession(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "/work/new", stored.Cwd)
	assert.Less(t, d.GetSessionDataVersion(t.Context(), id), db.CurrentDataVersion())
}

func TestUpdateSessionCwdDoesNotTouchUserTrashedRows(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	path := "cursor-project/agent-transcripts/trashed.jsonl"
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: "cursor:trashed", Agent: "cursor", FilePath: &path, Cwd: "/work/a",
	}))
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET deleted_at = 'now', deletion_cause = 'user_deleted' WHERE id = ?",
			"cursor:trashed",
		)
		return err
	}))

	require.NoError(t, d.UpdateSessionCwd(t.Context(), "cursor:trashed", "/work/b"))
	stored, err := d.GetSessionFull(t.Context(), "cursor:trashed")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "/work/a", stored.Cwd)
}

func TestStaleDataVersionAgentPathsMatchesPerPathForm(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	stalePath := "cursor-project/agent-transcripts/stale.jsonl"
	freshPath := "cursor-project/agent-transcripts/fresh.jsonl"
	missingPath := "cursor-project/agent-transcripts/missing.jsonl"
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: "cursor:stale", Agent: "cursor", FilePath: &stalePath,
	}))
	require.NoError(t, d.SetSessionDataVersion(t.Context(),
		"cursor:stale", db.CurrentDataVersion()-1,
	))
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: "cursor:fresh", Agent: "cursor", FilePath: &freshPath,
	}))
	require.NoError(t, d.SetSessionDataVersion(t.Context(),
		"cursor:fresh", db.CurrentDataVersion(),
	))
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: "cursor:missing", Agent: "cursor", FilePath: &missingPath,
	}))
	require.NoError(t, d.SetSessionDataVersion(t.Context(), "cursor:missing", 0))
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET source_missing_at = 'now' WHERE id = ?",
			"cursor:missing",
		)
		return err
	}))

	identities, err := d.StaleDataVersionAgentPaths(t.Context(), db.CurrentDataVersion())
	require.NoError(t, err)
	assert.Equal(t, []db.SessionSourcePath{
		{Agent: "cursor", FilePath: stalePath},
	}, identities)
}
