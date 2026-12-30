package projectdb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/listingdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSidebarSessionIndexCarriesProjectAssignment(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	displayName := "Named sidebar session"
	coretest.InsertSession(t, d.DB, "assigned", "automatic", func(s *db.Session) {
		s.DisplayName = &displayName
	})
	_, err := d.AssignSessionProject(ctx, "assigned", "manual")
	require.NoError(t, err)

	index, err := listingdb.New(d.DB).GetSidebarSessionIndex(ctx, db.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, index.Sessions, 1)
	assert.Equal(t, "manual", index.Sessions[0].Project)
	assert.True(t, index.Sessions[0].ProjectAssigned)
}
