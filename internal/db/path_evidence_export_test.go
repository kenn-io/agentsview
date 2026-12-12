package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
)

func TestExportOmitsUnverifiedPathKeys(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	for _, tc := range []struct {
		id    string
		exact bool
	}{{"legacy", false}, {"verified", true}} {
		path := "/work/" + tc.id
		ts := time.Now().UTC().Format(time.RFC3339)
		obs := export.ProjectIdentityObservation{SessionID: tc.id, Project: tc.id, Machine: "local", RootPath: path, RepositoryPath: path, WorktreeRootPath: path, WorktreeRelationship: export.WorktreeMain, PathExact: tc.exact, ObservedAt: time.Now()}
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{ID: tc.id, Project: tc.id, Machine: "local", Agent: "codex", Cwd: path, StartedAt: &ts, MessageCount: 1}, obs, tc.id))
	}
	check := func(rows []SessionSummaryRow) {
		t.Helper()
		require.Len(t, rows, 2)
		for _, row := range rows {
			if row.ID == "legacy" {
				if row.ProjectReference.Identity != nil {
					require.Empty(t, row.ProjectReference.Identity.RootKey)
				}
			} else {
				require.NotNil(t, row.ProjectReference.Identity)
				require.NotEmpty(t, row.ProjectReference.Identity.RootKey)
			}
		}
	}
	result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	check(result.Rows)
	pages, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, pages, 1)
	check(pages[0].Rows)
}
