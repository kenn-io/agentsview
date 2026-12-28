package rebuilddb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
)

func trashedSessionIDs(t *testing.T, d *db.DB) []string {
	t.Helper()
	trashed, err := listingdb.New(d).ListTrashedSessions(t.Context())
	require.NoError(t, err)
	var ids []string
	for _, s := range trashed {
		ids = append(ids, s.ID)
	}
	return ids
}
