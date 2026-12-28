package projectdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestClearHostSourcesPreservesSessionProjectAssignments(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "first", "/work/original")
	_, err := d.AssignSessionProject(ctx, "first", "/work/assigned")
	require.NoError(t, err)
	require.NoError(t, d.ClearHostSources(ctx))
	session, err := d.GetSession(ctx, "first")
	require.NoError(t, err)
	require.True(t, session.ProjectAssigned)
	assert.Equal(t, db.CopiedProjectLabel("/work/assigned"), session.Project)
	var assigned, original string
	require.NoError(t, d.Reader().QueryRow(ctx, `SELECT project, original_project FROM session_project_assignments WHERE session_id=?`, "first").Scan(&assigned, &original))
	assert.Equal(t, db.CopiedProjectLabel("/work/assigned"), assigned)
	assert.Equal(t, db.CopiedProjectLabel("/work/original"), original)
}
