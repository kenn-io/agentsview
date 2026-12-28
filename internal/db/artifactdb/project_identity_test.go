package artifactdb

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

func TestWriteSessionBatchLeavesCarriedStaleTouchesOnTheirRemote(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	oldObs := export.ProjectIdentityObservation{
		SessionID: "batch-1", Project: "repo", Machine: "local",
		RootPath: "/workspace/repo", RepositoryPath: "/workspace/repo",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/old-name.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}
	staleTouches := coretest.RepositoryTouchRefsWithRoot(t, d.DB, oldObs)
	coretest.SeedTouchSession(t, d.DB, "batch-1", "claude", "repo", "/workspace/repo", oldObs, [][]export.ProjectReference{staleTouches})

	// Batch reparse carries stale A touches while live session observation sees B.
	newObs := oldObs
	newObs.GitRemote = "https://example.com/org/new-name.git"
	newObs.ObservedAt = now.Add(time.Hour)
	snapProj := "repo"
	_, err := d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: "batch-1", Project: "repo", Machine: "local", Agent: "claude", Cwd: "/workspace/repo",
			StartedAt: coretest.Ptr("2026-07-28T12:00:00Z"), EndedAt: coretest.Ptr("2026-07-28T12:02:00Z"),
		},
		Messages: []db.Message{
			{SessionID: "batch-1", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
			{SessionID: "batch-1", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []db.ToolCall{{ToolUseID: "t0", ToolName: "Read", RepositoryTouches: staleTouches}}},
		},
		ReplaceMessages:         true,
		IdentityObservation:     newObs,
		IdentitySnapshotProject: &snapProj,
	}})
	require.NoError(t, err)

	var raw string
	require.NoError(t, d.Reader().QueryRowContext(ctx,
		`SELECT repository_touches FROM tool_calls WHERE session_id = 'batch-1'`,
	).Scan(&raw))
	stored, err := db.DecodeRepositoryTouches(raw)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	// A saved root key cannot say its touch belongs to the renamed checkout.
	assert.Equal(t, "example.com/org/old-name", stored[0].Identity.NormalizedRemote)

	// Unchanged cached session observation must not overwrite a freshly discovered touch.
	freshRepoObs := export.ProjectIdentityObservation{
		SessionID: "batch-fresh-touch", Project: "other", Machine: "local",
		RootPath: "/workspace/other", RepositoryPath: "/workspace/other",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/other-old.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}
	coretest.SeedTouchSession(t, d.DB, "batch-fresh-touch", "claude", "other", "/workspace/other", freshRepoObs, nil)
	freshTouchObs := freshRepoObs
	freshTouchObs.GitRemote = "https://example.com/org/other-new.git"
	freshTouches := coretest.RepositoryTouchRefsWithRoot(t, d.DB, freshTouchObs)
	otherProj := "other"
	_, err = d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{
		Session: db.Session{
			ID: "batch-fresh-touch", Project: "other", Machine: "local", Agent: "claude", Cwd: "/workspace/other",
			StartedAt: coretest.Ptr("2026-07-28T12:00:00Z"), EndedAt: coretest.Ptr("2026-07-28T12:02:00Z"),
		},
		Messages: []db.Message{
			{SessionID: "batch-fresh-touch", Ordinal: 0, Role: "user", Timestamp: "2026-07-28T12:00:00Z"},
			{SessionID: "batch-fresh-touch", Ordinal: 1, Role: "assistant", Timestamp: "2026-07-28T12:01:00Z", ToolCalls: []db.ToolCall{{ToolUseID: "t0", ToolName: "Read", RepositoryTouches: freshTouches}}},
		},
		ReplaceMessages:         true,
		IdentityObservation:     freshRepoObs,
		IdentitySnapshotProject: &otherProj,
	}})
	require.NoError(t, err)
	require.NoError(t, d.Reader().QueryRowContext(ctx,
		`SELECT repository_touches FROM tool_calls WHERE session_id = 'batch-fresh-touch'`,
	).Scan(&raw))
	stored, err = db.DecodeRepositoryTouches(raw)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.Equal(t, "example.com/org/other-new", stored[0].Identity.NormalizedRemote)
}
