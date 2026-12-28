package coretest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func BaselineSessionSource(
	t *testing.T, d *db.DB, machine string, agent string, path string,
) {
	t.Helper()
	require.NoError(t, d.BaselineActiveSessionSourcePaths(
		t.Context(), machine,
		[]db.SessionSourcePath{{Agent: agent, FilePath: path}},
	))
}

func InsertSessionWithSourcePath(
	tb testing.TB,
	d *db.DB,
	id string,
	agent string,
	path string,
	opts ...func(*db.Session),
) {
	tb.Helper()
	InsertSession(tb, d, id, "proj", append([]func(*db.Session){
		func(s *db.Session) {
			s.Agent = agent
			s.FilePath = &path
		},
	}, opts...)...)
}

// TotalWriterChanges reads the writer connection's cumulative count of rows
// inserted, updated, or deleted. The writer pool holds a single connection,
// so deltas measure exactly the rows a write path touched.
func TotalWriterChanges(t *testing.T, d *db.DB) int64 {
	t.Helper()
	var n int64
	require.NoError(t,
		d.Writer().QueryRow(t.Context(), "SELECT total_changes()").Scan(&n))
	return n
}
