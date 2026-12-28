package listingdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// TestSubagentChildSessionIDs covers the pre-write capture helper: it must
// return the distinct children the given sessions' spawn edges reference,
// ignore sessions with no edges, and treat an empty input as a no-op.
func TestSubagentChildSessionIDs(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, id := range []string{"s1", "s2", "quiet"} {
		coretest.InsertSession(t, d.DB, id, "p", func(s *db.Session) { s.MessageCount = 1 })
	}
	selfEdge := coretest.SpawnEdgeTo("s1", "s1", "invalid self spawn")
	selfEdge.Ordinal = 1
	coretest.InsertMessages(t, d.DB,
		selfEdge,
		coretest.SpawnEdgeTo("s1", "kid-a", "spawn a"),
		coretest.SpawnEdgeTo("s2", "kid-b", "spawn b"),
	)

	children, err := d.SubagentChildSessionIDs(t.Context(), []string{"s1", "s2", "quiet"})
	require.NoError(t, err, "SubagentChildSessionIDs")
	assert.ElementsMatch(t, []string{"kid-a", "kid-b"}, children)

	none, err := d.SubagentChildSessionIDs(t.Context(), nil)
	require.NoError(t, err, "empty input")
	assert.Empty(t, none)
}
