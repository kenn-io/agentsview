package coretest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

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

// BaselineSessionSource records path as a source file seen on machine.
func BaselineSessionSource(
	t *testing.T, sources interface {
		BaselineActiveSessionSourcePaths(context.Context, string, []db.SessionSourcePath) error
	}, machine, agent, path string,
) {
	t.Helper()
	require.NoError(t, sources.BaselineActiveSessionSourcePaths(
		t.Context(), machine, []db.SessionSourcePath{{Agent: agent, FilePath: path}},
	))
}
