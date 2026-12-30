package exportdb

import (
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func TestUnverifiedPathRemoteRefreshKeepsPathHidden(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	ts := time.Now().UTC().Format(time.RFC3339)
	obs := export.ProjectIdentityObservation{
		SessionID: "session", Project: "app", Machine: "local",
		RootPath: "/work/app", RepositoryPath: "/work/app",
		GitRemote: "https://github.com/acme/old.git", GitRemoteName: "origin",
		ObservedAt: time.Now().UTC(),
	}
	require.NoError(t, projectdb.New(d.DB).UpsertSessionWithProjectIdentity(ctx, db.Session{ID: "session", Project: "app", Machine: "local", Agent: "codex", Cwd: "/work/app", StartedAt: &ts, MessageCount: 1}, obs, "app"))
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
