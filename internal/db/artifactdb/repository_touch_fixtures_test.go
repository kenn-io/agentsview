package artifactdb

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

// repositoryTouchRefs resolves observations as sync does for this archive.
func repositoryTouchRefs(t *testing.T, d *Artifact, observations ...export.ProjectIdentityObservation) []export.ProjectReference {
	t.Helper()
	scope, err := d.RepositoryTouchScope(t.Context())
	require.NoError(t, err)
	refs := make([]export.ProjectReference, 0, len(observations))
	for _, obs := range observations {
		ref, ok := export.RepositoryTouchReference(obs, scope)
		require.True(t, ok)
		refs = append(refs, ref)
	}
	return refs
}

func repositoryTouchRefsWithRoot(t *testing.T, d *Artifact, observations ...export.ProjectIdentityObservation) []export.ProjectReference {
	t.Helper()
	scope, err := d.RepositoryTouchScope(t.Context())
	require.NoError(t, err)
	refs := repositoryTouchRefs(t, d, observations...)
	for i, obs := range observations {
		if refs[i].Identity != nil && refs[i].Identity.Kind == export.ProjectKindGitRemote {
			if original := export.ResolveProjectReferenceFromObservation(obs, scope); original.Identity != nil {
				refs[i].Identity.RootKey = original.Identity.RootKey
			}
		}
	}
	return refs
}

func seedTouchSession(t *testing.T, d *Artifact, id, agent, project, cwd string, snap export.ProjectIdentityObservation, turns [][]export.ProjectReference) {
	t.Helper()
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, id, project, func(s *db.Session) {
		s.Agent, s.Machine, s.Cwd = agent, "local", cwd
		s.StartedAt, s.EndedAt = new("2026-07-28T12:00:00Z"), new("2026-07-28T12:05:00Z")
	})
	snap.SessionID, snap.Machine = id, "local"
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, snap))
	msgs := make([]db.Message, 0, len(turns)*2)
	for i, touches := range turns {
		uOrd, aOrd := i*2, i*2+1
		uTS := fmt.Sprintf("2026-07-28T12:%02d:00Z", uOrd)
		aTS := fmt.Sprintf("2026-07-28T12:%02d:00Z", aOrd)
		msgs = append(msgs, db.Message{SessionID: id, Ordinal: uOrd, Role: "user", Timestamp: uTS})
		m := db.Message{
			SessionID: id, Ordinal: aOrd, Role: "assistant", Timestamp: aTS,
			Model: "model-a", TokenUsage: jsontext.Value(fmt.Sprintf(`{"output_tokens":%d}`, (i+1)*10)),
		}
		if len(touches) > 0 {
			m.ToolCalls = []db.ToolCall{{ToolUseID: fmt.Sprintf("t%d", i), ToolName: "Edit", Category: "Edit", RepositoryTouches: touches}}
		}
		msgs = append(msgs, m)
	}
	require.NoError(t, d.ReplaceSessionMessages(ctx, id, msgs))
}

func TestReportingLiveSnapshotRemoteChangeLeavesStoredTouches(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	parentObs := export.ProjectIdentityObservation{
		Project: "parent-repo", Machine: "local", RootPath: "/workspace/parent", RepositoryPath: "/workspace/parent",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/parent.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}
	parentTouch := repositoryTouchRefsWithRoot(t, d, parentObs)[0]
	parentRootKey := parentTouch.Identity.RootKey

	childOld := export.ProjectIdentityObservation{
		SessionID: "nested-live", Project: "child-repo", Machine: "local",
		RootPath: "/workspace/parent/child", RepositoryPath: "/workspace/parent/child",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/child-old.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}
	childTouch := repositoryTouchRefsWithRoot(t, d, childOld)[0]
	childTouch.DisplayLabel = "captured-child-label"
	childTouch.LocalAncestorRootKeys = []string{parentRootKey}

	seedTouchSession(t, d, "nested-live", "grok", "child-repo", "/workspace/parent/child", childOld, [][]export.ProjectReference{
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
