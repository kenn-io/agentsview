package db

import (
	"database/sql"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClearHostSourcesPreservesCachedUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d, err := Open(ctx, path)
	require.NoError(t, err)
	insertSession(t, d, "session", "/work/project")
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "session", []UsageEvent{{
		SessionID: "session", Source: "test", Model: "model", InputTokens: 42,
		OccurredAt: "2026-08-10T10:00:00Z", DedupKey: "event",
	}}))
	insertSession(t, d, "second", "/other/project")
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "second", []UsageEvent{{
		SessionID: "second", Source: "test", Model: "model", InputTokens: 17,
		OccurredAt: "2026-08-10T10:00:00Z", DedupKey: "event",
	}}))
	_, err = d.Writer().ExecContext(ctx, `UPDATE sessions SET file_mtime=4102444800000000000 WHERE id='session'`)
	require.NoError(t, err)
	filter := UsageFilter{Timezone: "UTC", Breakdowns: true}
	before, err := d.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, 59, before.Totals.InputTokens)
	filter.Timezone = "America/New_York"
	_, err = d.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	id, err := d.GetDatabaseID(ctx)
	require.NoError(t, err)
	require.NoError(t, d.ClearHostSources(ctx))
	var mtime sql.NullInt64
	require.NoError(t, d.Reader().QueryRow(ctx, `SELECT file_mtime FROM sessions WHERE id='session'`).Scan(&mtime))
	assert.False(t, mtime.Valid)
	require.NoError(t, d.Close())
	require.NoError(t, RelabelCopiedUsageRollups(ctx, UsageCacheGenerationPath(path, UsageCacheFormatVersion, id), path))
	d, err = Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	cache, err := d.UsageCache.Generation(ctx, id)
	require.NoError(t, err)
	var extracted []usageSourceVersion
	cache.Fill.observer.beforeExtract = func(versions []usageSourceVersion) { extracted = append(extracted, versions...) }
	var installed int
	cache.rollup.observer.beforeInstall = func(builds []usageRollupBuild) { installed += len(builds) }
	for _, zone := range []string{"UTC", "America/New_York"} {
		filter.Timezone = zone
		after, err := d.GetDailyUsage(ctx, filter)
		require.NoError(t, err)
		assert.Equal(t, before.Totals, after.Totals)
		require.Len(t, after.Projects, 2)
		labels := make([]string, 0, len(after.Projects))
		for _, project := range after.Projects {
			labels = append(labels, project.DisplayLabel)
		}
		assert.ElementsMatch(t, []string{CopiedProjectLabel("/work/project"), CopiedProjectLabel("/other/project")}, labels)
		for project, tokens := range map[string]int{"/work/project": 42, "/other/project": 17} {
			filter.Project = CopiedProjectLabel(project)
			result, err := d.GetDailyUsage(ctx, filter)
			require.NoError(t, err)
			assert.Equal(t, tokens, result.Totals.InputTokens)
		}
		filter.Project = ""
	}
	assert.Empty(t, extracted)
	assert.Zero(t, installed)
}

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
