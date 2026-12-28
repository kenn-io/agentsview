package db

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCopiedProjectLabelsAreRecognizableAndDistinct(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	for i, project := range []string{"/first/api", "/second/api", `C:\work\api`, "/work/solo", "api", CopiedProjectLabel("/first/api")} {
		require.NoError(t, d.UpsertSession(ctx, Session{ID: strconv.Itoa(i), Agent: "claude", Project: project}))
	}
	require.NoError(t, d.ClearHostSources(ctx))
	rows, err := d.Reader().Query(ctx, `SELECT project FROM sessions ORDER BY id`)
	require.NoError(t, err)
	defer rows.Close()
	var projects []string
	for rows.Next() {
		var project string
		require.NoError(t, rows.Scan(&project))
		projects = append(projects, project)
	}
	require.NoError(t, rows.Err())
	require.Len(t, projects, 6)
	assert.Len(t, map[string]bool{projects[0]: true, projects[1]: true, projects[2]: true, projects[3]: true, projects[4]: true, projects[5]: true}, 6)
	for _, project := range projects[:3] {
		assert.Contains(t, project, "api")
		assert.NotContains(t, project, "/")
		assert.NotContains(t, project, `\`)
	}
	assert.Regexp(t, `^solo-[0-9a-f]{8}$`, projects[3])
	assert.Equal(t, "api", projects[4])
}

func TestClearHostSourcesPreservesSessionProjectAssignments(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "first", "/work/original")
	_, err := d.AssignSessionProject(ctx, "first", "/work/assigned")
	require.NoError(t, err)
	require.NoError(t, d.ClearHostSources(ctx))
	session, err := d.GetSession(ctx, "first")
	require.NoError(t, err)
	require.True(t, session.ProjectAssigned)
	assert.Equal(t, CopiedProjectLabel("/work/assigned"), session.Project)
	var assigned, original string
	require.NoError(t, d.Reader().QueryRow(ctx, `SELECT project, original_project FROM session_project_assignments WHERE session_id=?`, "first").Scan(&assigned, &original))
	assert.Equal(t, CopiedProjectLabel("/work/assigned"), assigned)
	assert.Equal(t, CopiedProjectLabel("/work/original"), original)
}
