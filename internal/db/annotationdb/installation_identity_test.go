package annotationdb

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func TestInstallationAdoptionMovesOwnedArchiveState(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	const identity = "0123456789abcdef0123456789abcdef"
	const owner = "oldhost.example"
	root := filepath.Join(t.TempDir(), "project")
	path := filepath.Join(root, "session.jsonl")
	for _, machine := range []string{owner, "local", "unproven.example", "peer.example"} {
		require.NoError(t, projectdb.New(database.DB).UpsertSessionWithProjectIdentity(t.Context(), db.Session{
			ID: machine, Machine: machine, Project: "project", Agent: "claude", FilePath: &path,
		}, export.ProjectIdentityObservation{
			SessionID: machine, Machine: machine, Project: "project", RootPath: root,
			ObservedAt: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
		}, "project"))
	}
	_, err := projectdb.New(database.DB).CreateWorktreeProjectMapping(t.Context(), db.WorktreeProjectMapping{
		Machine: owner, PathPrefix: root, Project: "project", Enabled: true,
	})
	require.NoError(t, err)
	starred, err := database.StarSession(t.Context(), owner)
	require.NoError(t, err)
	require.True(t, starred)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO local_session_source_baselines VALUES (?, ?, 'claude', ?)`, owner, owner, path)
		return err
	}))
	require.NoError(t, database.SetSyncState(t.Context(), "artifact_local_machine_name", owner))
	_, err = database.EnsureInstallationIdentity(t.Context(), identity)
	require.NoError(t, err)
	for _, machine := range []string{owner, "local", "unproven.example", "peer.example"} {
		session, err := database.GetSession(t.Context(), machine)
		require.NoError(t, err)
		require.NotNil(t, session)
		want := machine
		if machine == owner || machine == "local" {
			want = identity
		}
		assert.Equal(t, want, session.Machine)
	}
	stars, err := database.ListStarredSessionIDs(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{owner}, stars)
	rules, err := projectdb.New(database.DB).ListWorktreeProjectMappings(t.Context(), identity)
	require.NoError(t, err)
	require.Len(t, rules, 1)
	observations, err := database.ListProjectIdentityObservations(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, observations, 3, "the two local root observations consolidate")
	for _, observation := range observations {
		assert.NotEqual(t, owner, observation.Machine)
		assert.NotEqual(t, "local", observation.Machine)
	}
	var baselineMachine string
	require.NoError(t, database.Reader().QueryRowContext(t.Context(),
		`SELECT machine FROM local_session_source_baselines WHERE session_id = ?`, owner).Scan(&baselineMachine))
	assert.Equal(t, identity, baselineMachine)
	alias, err := database.GetSyncState(t.Context(), "machine_alias:"+owner)
	require.NoError(t, err)
	assert.Equal(t, identity, alias)
	oldAuthority, err := database.GetSyncState(t.Context(), "artifact_local_machine_name")
	require.NoError(t, err)
	assert.Empty(t, oldAuthority)

	// A peer using the retired hostname is not newly claimed on later starts.
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "later-peer", Machine: owner, Project: "project", Agent: "claude",
	}))
	_, err = database.EnsureInstallationIdentity(t.Context(), identity)
	require.NoError(t, err)
	peer, err := database.GetSession(t.Context(), "later-peer")
	require.NoError(t, err)
	assert.Equal(t, owner, peer.Machine)
	assert.Equal(t, identity, rules[0].Machine)
}
