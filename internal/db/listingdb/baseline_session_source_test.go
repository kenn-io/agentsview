package listingdb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/sourcedb"
)

func baselineSessionSource(
	t *testing.T, d *db.DB, machine string, agent string, path string,
) {
	t.Helper()
	require.NoError(t, sourcedb.New(d).BaselineActiveSessionSourcePaths(
		t.Context(), machine,
		[]db.SessionSourcePath{{Agent: agent, FilePath: path}},
	))
}
