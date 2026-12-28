package annotationdb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
)

// listSortedIDs returns the session IDs in the order ListSessions returns them.
func listSortedIDs(t *testing.T, d *db.DB, f db.SessionFilter) []string {
	t.Helper()
	page, err := listingdb.New(d).ListSessions(t.Context(), f)
	require.NoError(t, err, "ListSessions")
	ids := make([]string, len(page.Sessions))
	for i, s := range page.Sessions {
		ids[i] = s.ID
	}
	return ids
}
