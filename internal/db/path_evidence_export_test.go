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
		obs := export.ProjectIdentityObservation{SessionID: tc.id, Project: tc.id, Machine: "local", RootPath: path, GitRemote: "https://example.com/" + tc.id + ".git", SourceRecorded: true, PathExact: tc.exact, ObservedAt: time.Now()}
		if !tc.exact {
			obs.RepositoryPath, obs.WorktreeRootPath, obs.WorktreeRelationship = path, path, export.WorktreeMain
		}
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

func TestUnverifiedPathRemoteRefreshKeepsPathHidden(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	ts := time.Now().UTC().Format(time.RFC3339)
	obs := export.ProjectIdentityObservation{
		SessionID: "session", Project: "app", Machine: "local",
		RootPath: "/work/app", RepositoryPath: "/work/app",
		GitRemote: "https://github.com/acme/old.git", GitRemoteName: "origin",
		ObservedAt: time.Now().UTC(),
	}
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{ID: "session", Project: "app", Machine: "local", Agent: "codex", Cwd: "/work/app", StartedAt: &ts, MessageCount: 1}, obs, "app"))
	obs.GitRemote = "https://github.com/acme/new.git"
	obs.ObservedAt = obs.ObservedAt.Add(time.Hour)
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, obs))
	result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	require.NotNil(t, result.Rows[0].ProjectReference.Identity)
	require.Empty(t, result.Rows[0].ProjectReference.Identity.RootKey)
	require.Equal(t, "github.com/acme/new", result.Rows[0].ProjectReference.Identity.NormalizedRemote)
}
