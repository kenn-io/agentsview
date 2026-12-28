package projectdb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func testSessionExportDB(t *testing.T) *Project {
	t.Helper()
	d := testDB(t)
	require.NoError(t, d.SetDatabaseIDForTest(
		t.Context(), "session-export-db"),
		"set session export database id")
	return d
}

func insertExportSession(t *testing.T, d *Project, s db.Session) {
	t.Helper()
	if s.Machine == "" {
		s.Machine = coretest.DefaultMachine
	}
	if s.Agent == "" {
		s.Agent = coretest.DefaultAgent
	}
	if s.MessageCount == 0 {
		s.MessageCount = 1
	}
	require.NoError(t, d.UpsertSession(t.Context(), s), "upsert export session %s", s.ID)
}
