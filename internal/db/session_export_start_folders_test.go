package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExportSessionStartFolders(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	_, err := d.getWriter().ExecContext(ctx, `INSERT OR REPLACE INTO pg_sync_state (key, value) VALUES ('artifact_local_installation_id', 'this-machine')`)
	require.NoError(t, err)
	for _, s := range []Session{
		{ID: "new", Machine: "local", Agent: "claude", StartCwd: "/work/new", StartedAt: Ptr("2026-03-02T09:00:00Z"), EndedAt: Ptr("2026-03-02T10:00:00Z"), UserMessageCount: 2},
		{ID: "tie-b", Machine: "local", Agent: "codex", StartCwd: "/work/tie-b", StartedAt: Ptr("2026-02-10T09:00:00Z"), EndedAt: Ptr("2026-02-10T10:00:00Z"), UserMessageCount: 2},
		{ID: "tie-a", Machine: "local", Agent: "codex", StartCwd: "/work/tie-a", StartedAt: Ptr("2026-02-10T09:00:00Z"), EndedAt: Ptr("2026-02-10T10:00:00Z"), UserMessageCount: 2},
		{ID: "one-shot", Machine: "local", Agent: "claude", StartCwd: "/work/one-shot", StartedAt: Ptr("2026-02-05T09:00:00Z"), EndedAt: Ptr("2026-02-05T09:01:00Z"), UserMessageCount: 1},
		{ID: "old", Machine: "local", Agent: "claude", StartCwd: "/work/old", StartedAt: Ptr("2026-01-05T09:00:00Z"), EndedAt: Ptr("2026-01-05T10:00:00Z"), UserMessageCount: 2},
		{ID: "child", Machine: "local", Agent: "claude", StartCwd: "/work/child", ParentSessionID: Ptr("new"), RelationshipType: "subagent", StartedAt: Ptr("2026-03-02T09:30:00Z"), EndedAt: Ptr("2026-03-02T09:45:00Z"), UserMessageCount: 2},
		{ID: "no-folder", Machine: "local", Agent: "claude", StartedAt: Ptr("2026-03-01T09:00:00Z"), EndedAt: Ptr("2026-03-01T10:00:00Z"), UserMessageCount: 2},
		{ID: "foreign", Machine: "other-machine", Agent: "codex", StartCwd: "/foreign", StartedAt: Ptr("2026-03-01T09:00:00Z"), EndedAt: Ptr("2026-03-01T10:00:00Z"), UserMessageCount: 2},
	} {
		insertExportSession(t, d, s)
	}

	unknownHost, err := d.ExportSessionStartFolders(ctx, SessionFilter{})
	require.NoError(t, err)
	assert.Empty(t, unknownHost.Rows, "an unknown reporting machine owns no start folders")
	assert.Equal(t, "session-export-db", unknownHost.DatabaseID)
	assert.NotEmpty(t, unknownHost.ArchiveID)

	d.SetReportingMachine("this-machine")
	got, err := d.ExportSessionStartFolders(ctx, SessionFilter{})
	require.NoError(t, err)
	assert.Equal(t, []SessionStartFolderRow{
		{ID: "new", StartFolder: "/work/new", LastActivityAt: "2026-03-02T10:00:00Z"},
		{ID: "tie-a", StartFolder: "/work/tie-a", LastActivityAt: "2026-02-10T10:00:00Z"},
		{ID: "tie-b", StartFolder: "/work/tie-b", LastActivityAt: "2026-02-10T10:00:00Z"},
		{ID: "one-shot", StartFolder: "/work/one-shot", LastActivityAt: "2026-02-05T09:01:00Z"},
		{ID: "old", StartFolder: "/work/old", LastActivityAt: "2026-01-05T10:00:00Z"},
	}, stripStartFolderSort(got.Rows))

	// Every filter must select the same sessions and folders as the full
	// export with StartFolders set.
	for name, filter := range map[string]SessionFilter{
		"default":      {},
		"children":     {IncludeChildren: true},
		"no one-shot":  {ExcludeOneShot: true},
		"active since": {ActiveSince: "2026-02-01T00:00:00Z", IncludeChildren: true},
		"agent":        {Agent: "codex"},
		"machine":      {Machine: "local"},
	} {
		t.Run(name, func(t *testing.T) {
			pages, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{Filter: filter, StartFolders: true})
			require.NoError(t, err)
			var want []SessionStartFolderRow
			for _, page := range pages {
				for _, row := range page.Rows {
					if row.StartFolder != "" {
						want = append(want, SessionStartFolderRow{ID: row.ID, StartFolder: row.StartFolder, LastActivityAt: row.LastActivityAt})
					}
				}
			}
			got, err := d.ExportSessionStartFolders(ctx, filter)
			require.NoError(t, err)
			assert.NotEmpty(t, want)
			assert.Equal(t, want, stripStartFolderSort(got.Rows))
		})
	}
}

func stripStartFolderSort(rows []SessionStartFolderRow) []SessionStartFolderRow {
	out := make([]SessionStartFolderRow, len(rows))
	for i, row := range rows {
		out[i] = SessionStartFolderRow{ID: row.ID, StartFolder: row.StartFolder, LastActivityAt: row.LastActivityAt}
	}
	return out
}
