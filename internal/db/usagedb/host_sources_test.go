package usagedb

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestClearHostSourcesPreservesCachedUsage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	dCore, err := db.Open(ctx, path)
	require.NoError(t, err)
	d := New(dCore)
	coretest.InsertSession(t, d.DB, "session", "/work/project")
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "session", []db.UsageEvent{{
		SessionID: "session", Source: "test", Model: "model", InputTokens: 42,
		OccurredAt: "2026-08-10T10:00:00Z", DedupKey: "event",
	}}))
	coretest.InsertSession(t, d.DB, "second", "/other/project")
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "second", []db.UsageEvent{{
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
	dReopened48, err := db.Open(ctx, path)
	require.NoError(t, err)
	d = New(dReopened48)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	cache, err := d.UsageCache.Generation(ctx, id)
	require.NoError(t, err)
	var extracted []usageSourceVersion
	cache.Fill.observer.beforeExtract = func(versions []usageSourceVersion) { extracted = append(extracted, versions...) }
	var installed int
	cache.Rollup.observer.beforeInstall = func(builds []usageRollupBuild) { installed += len(builds) }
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
		assert.ElementsMatch(t, []string{db.CopiedProjectLabel("/work/project"), db.CopiedProjectLabel("/other/project")}, labels)
		for project, tokens := range map[string]int{"/work/project": 42, "/other/project": 17} {
			filter.Project = db.CopiedProjectLabel(project)
			result, err := d.GetDailyUsage(ctx, filter)
			require.NoError(t, err)
			assert.Equal(t, tokens, result.Totals.InputTokens)
		}
		filter.Project = ""
	}
	assert.Empty(t, extracted)
	assert.Zero(t, installed)
}
