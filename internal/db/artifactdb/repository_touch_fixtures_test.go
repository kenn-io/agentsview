package artifactdb

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/export"
)

func TestReportingLiveSnapshotRemoteChangeLeavesStoredTouches(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	parentObs := export.ProjectIdentityObservation{
		Project: "parent-repo", Machine: "local", RootPath: "/workspace/parent", RepositoryPath: "/workspace/parent",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/parent.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}
	parentTouch := coretest.RepositoryTouchRefsWithRoot(t, d.DB, parentObs)[0]
	parentRootKey := parentTouch.Identity.RootKey

	childOld := export.ProjectIdentityObservation{
		SessionID: "nested-live", Project: "child-repo", Machine: "local",
		RootPath: "/workspace/parent/child", RepositoryPath: "/workspace/parent/child",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/child-old.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}
	childTouch := coretest.RepositoryTouchRefsWithRoot(t, d.DB, childOld)[0]
	childTouch.DisplayLabel = "captured-child-label"
	childTouch.LocalAncestorRootKeys = []string{parentRootKey}

	coretest.SeedTouchSession(t, d.DB, "nested-live", "grok", "child-repo", "/workspace/parent/child", childOld, [][]export.ProjectReference{
		{childTouch}, nil,
	})
	_, err := projectdb.New(d.DB).AssignSessionProject(ctx, "nested-live", "manual_override")
	require.NoError(t, err)

	// A live remote update leaves stored touches alone: their root keys cannot
	// say the touch belongs to this checkout.
	childNew := childOld
	childNew.GitRemote = "https://example.com/org/child-new.git"
	childNew.ObservedAt = now.Add(time.Hour)
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, childNew))

	var rawTouches string
	require.NoError(t, d.Reader().QueryRowContext(ctx,
		`SELECT repository_touches FROM tool_calls WHERE session_id = 'nested-live'`,
	).Scan(&rawTouches))
	stored, err := db.DecodeRepositoryTouches(rawTouches)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.Equal(t, "example.com/org/child-old", stored[0].Identity.NormalizedRemote)
	assert.Equal(t, "captured-child-label", stored[0].DisplayLabel)
	assert.Equal(t, []string{parentRootKey}, stored[0].LocalAncestorRootKeys)

	// MergeRepositoryTouchEvidence still rejects parent repo if nested .git disappears.
	merged := db.MergeRepositoryTouchEvidence(stored, []export.ProjectReference{parentTouch})
	require.Len(t, merged, 1)
	assert.Equal(t, "example.com/org/child-old", merged[0].Identity.NormalizedRemote)
}
