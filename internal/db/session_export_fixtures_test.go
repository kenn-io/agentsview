package db

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func testSessionExportDB(t *testing.T) *DB {
	t.Helper()
	d := testDB(t)
	require.NoError(t, d.SetDatabaseIDForTest(
		t.Context(), "session-export-db"),
		"set session export database id")
	return d
}

func insertExportSession(t *testing.T, d *DB, s Session) {
	t.Helper()
	if s.Machine == "" {
		s.Machine = defaultMachine
	}
	if s.Agent == "" {
		s.Agent = defaultAgent
	}
	if s.MessageCount == 0 {
		s.MessageCount = 1
	}
	require.NoError(t, d.UpsertSession(t.Context(), s), "upsert export session %s", s.ID)
}
