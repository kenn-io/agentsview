package coretest

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func SeedProjectIdentityObservation(t *testing.T, d *db.DB, project string) {
	t.Helper()
	require.NoError(t, d.UpsertProjectIdentityObservation(t.Context(),
		export.ProjectIdentityObservation{
			Project:   project,
			Machine:   "test-machine",
			RootPath:  "/tmp/" + project,
			GitRemote: "https://github.com/acme/" + project + ".git",
		},
	))
}

func ProjectIdentitySHA(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func SeedLiveCheckoutSession(t *testing.T, d *db.DB, id, project, cwd, root, remote string, recorded bool, at time.Time) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: id, Project: project, Machine: "local", Agent: "claude", Cwd: cwd}))
	obs := export.ProjectIdentityObservation{
		SessionID: id, Project: project, Machine: "local", RootPath: root, RepositoryPath: root,
		WorktreeRelationship: export.WorktreeMain, GitRemote: remote, SourceRecorded: recorded,
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: at,
	}
	if !recorded {
		obs.GitRemoteName = "origin"
	}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, obs))
}
