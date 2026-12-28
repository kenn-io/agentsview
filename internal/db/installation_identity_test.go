package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallationAdoptionLeavesUnownedHistoryInPlace(t *testing.T) {
	t.Parallel()
	const identity = "0123456789abcdef0123456789abcdef"
	database := coretest.Open(t)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "history", Machine: "oldhost.example", Project: "project", Agent: "claude",
	}))
	unowned, err := database.EnsureInstallationIdentity(t.Context(), identity)
	require.NoError(t, err)
	assert.Equal(t, []string{"oldhost.example"}, unowned)
	session, err := database.GetSession(t.Context(), "history")
	require.NoError(t, err)
	assert.Equal(t, "oldhost.example", session.Machine)
	// Later starts do not repeat the decision; explicit adoption still works.
	unowned, err = database.EnsureInstallationIdentity(t.Context(), identity)
	require.NoError(t, err)
	assert.Empty(t, unowned)
	require.NoError(t, database.AdoptMachineIdentity(t.Context(), identity, []string{"oldhost.example"}))
	session, err = database.GetSession(t.Context(), "history")
	require.NoError(t, err)
	assert.Equal(t, identity, session.Machine)
}

func TestInstallationResetDoesNotClaimPreviousIdentity(t *testing.T) {
	t.Parallel()
	database := coretest.Open(t)
	const first = "ffffffffffffffffffffffffffffffff"
	const second = "00000000000000000000000000000001"
	const former = "alpha.example"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "before-reset", Machine: former, Project: "project", Agent: "claude",
	}))
	require.NoError(t, database.AdoptMachineIdentity(t.Context(), first, []string{former}))
	_, err := database.EnsureInstallationIdentity(t.Context(), second)
	require.NoError(t, err)
	session, err := database.GetSession(t.Context(), "before-reset")
	require.NoError(t, err)
	assert.Equal(t, first, session.Machine)
	require.NoError(t, database.AdoptMachineIdentity(t.Context(), second, []string{first, former}))
	session, err = database.GetSession(t.Context(), "before-reset")
	require.NoError(t, err)
	assert.Equal(t, second, session.Machine)
	aliases, err := database.GetMachineAliases(t.Context())
	require.NoError(t, err)
	assert.Equal(t, map[string]string{first: second, former: second}, aliases)
}
