package projectdb

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func TestInstallationAdoptionRollsBackConflictingRules(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	const identity = "0123456789abcdef0123456789abcdef"
	root := t.TempDir()
	for _, machine := range []string{"oldhost.example", identity} {
		_, err := database.CreateWorktreeProjectMapping(t.Context(), db.WorktreeProjectMapping{
			Machine: machine, PathPrefix: root, Project: machine, Enabled: true,
		})
		require.NoError(t, err)
	}
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "history", Machine: "oldhost.example", Project: "project", Agent: "claude",
	}))
	require.ErrorContains(t, database.AdoptMachineIdentity(t.Context(), identity, []string{"oldhost.example"}), "conflicting worktree")
	session, err := database.GetSession(t.Context(), "history")
	require.NoError(t, err)
	assert.Equal(t, "oldhost.example", session.Machine)
	marker, err := database.GetSyncState(t.Context(), "artifact_local_installation_id")
	require.NoError(t, err)
	assert.Empty(t, marker)
}

func TestInstallationAdoptionKeepsNewestRootObservation(t *testing.T) {
	const identity = "0123456789abcdef0123456789abcdef"
	for _, newestMachine := range []string{"oldhost.example", identity} {
		t.Run(newestMachine, func(t *testing.T) {
			database := testDB(t)
			for _, machine := range []string{"oldhost.example", identity} {
				observed := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
				if machine == newestMachine {
					observed = observed.Add(time.Nanosecond)
				}
				require.NoError(t, database.UpsertSessionWithProjectIdentity(t.Context(), db.Session{
					ID: machine, Machine: machine, Project: "project", Agent: "claude",
				}, export.ProjectIdentityObservation{
					SessionID: machine, Machine: machine, Project: "project", RootPath: "/workspace/project",
					GitBranch: machine, ObservedAt: observed,
				}, "project"))
			}
			require.NoError(t, database.AdoptMachineIdentity(t.Context(), identity, []string{"oldhost.example"}))
			observations, err := database.ListProjectIdentityObservations(t.Context(), nil)
			require.NoError(t, err)
			require.Len(t, observations, 1)
			assert.Equal(t, newestMachine, observations[0].GitBranch)
		})
	}
}
