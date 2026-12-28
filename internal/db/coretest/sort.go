package coretest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// ListSortedIDs returns the session IDs in the order ListSessions returns them.
func ListSortedIDs(t *testing.T, d *db.DB, f db.SessionFilter) []string {
	t.Helper()
	page, err := d.ListSessions(t.Context(), f)
	require.NoError(t, err, "ListSessions")
	ids := make([]string, len(page.Sessions))
	for i, s := range page.Sessions {
		ids[i] = s.ID
	}
	return ids
}

func Reversed(in []string) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[len(in)-1-i] = v
	}
	return out
}
