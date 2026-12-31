package coretest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func SeedReclassificationSession(
	t *testing.T, d *db.DB, id, machine, cwd, project string,
) {
	t.Helper()
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: id, Machine: machine, Agent: "claude", Cwd: cwd, Project: project,
	}))
}
