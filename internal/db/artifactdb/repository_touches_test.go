package artifactdb

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/export"
)

func TestArtifactRepositoryTouchesWithholdExactPath(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	require.NoError(t, d.ConfigureArtifactLocalMachine(t.Context(), coretest.TestLocalInstallation))
	refs := coretest.RepositoryTouchRefs(t, d.DB, export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", RepositoryPath: "/workspace/app"})
	refs[0].PathExact = true
	raw, err := json.Marshal(refs)
	require.NoError(t, err)
	shared, err := projectdb.DecodeArtifactRepositoryTouches(string(raw))
	require.NoError(t, err)
	require.Len(t, shared, 1)
	assert.False(t, shared[0].PathExact)
	assert.Nil(t, shared[0].Identity)
	assert.Equal(t, export.ProjectResolutionUnknown, shared[0].Resolution)
}

func TestRepositoryTouchesUnchangedTranscriptQueuesArtifact(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{
		{name: "new touch", run: func(t *testing.T) {
			t.Helper()
			d := testDB(t)
			coretest.SeedArtifactOrigin(t, d.DB)
			ctx := t.Context()
			require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local"}))
			msgs := []db.Message{{SessionID: "s", Ordinal: 1, Role: "assistant", Content: "unchanged", ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "Read"}}}}
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
			coretest.ClearArtifactExportQueue(t, d.DB)
			msgs[0].ToolCalls[0].RepositoryTouches = coretest.TestTouch("app")
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
			assert.Equal(t, map[int]string{1: "app"}, coretest.SavedTouchLabels(t, d.DB, "s"))
			assert.Equal(t, []string{"s"}, coretest.ArtifactExportQueueIDs(t, d.DB))
		}},
		{name: "remote promotion", run: func(t *testing.T) {
			t.Helper()
			d := testDB(t)
			coretest.SeedArtifactOrigin(t, d.DB)
			ctx := t.Context()
			require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local"}))
			observation := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", RepositoryPath: "/workspace/app", WorktreeRootPath: "/workspace/app", WorktreeRelationship: export.WorktreeMain}
			local := coretest.RepositoryTouchRefs(t, d.DB, observation)
			savedRemote := coretest.TestTouch("original")[0]
			msgs := []db.Message{{SessionID: "s", Ordinal: 1, Role: "assistant", Content: "unchanged", ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "Read", RepositoryTouches: []export.ProjectReference{local[0], savedRemote}}}}}
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
			coretest.ClearArtifactExportQueue(t, d.DB)
			scope, err := d.RepositoryTouchScope(ctx)
			require.NoError(t, err)
			observation.GitRemote = "https://example.com/team/app.git"
			remote, ok := export.RepositoryTouchReference(observation, scope)
			require.True(t, ok)
			resolved := export.ResolveProjectReferenceFromObservation(observation, scope)
			remote.Identity.RootKey = resolved.Identity.RootKey
			msgs[0].ToolCalls[0].RepositoryTouches = []export.ProjectReference{remote, coretest.TestTouch("changed")[0]}
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
			assert.Equal(t, []string{"s"}, coretest.ArtifactExportQueueIDs(t, d.DB))
			data, err := d.LoadArtifactExportData(ctx, "s", SmallArtifactExportLoadLimits())
			require.NoError(t, err)
			require.Len(t, data.Messages, 1)
			require.Len(t, data.Messages[0].ToolCalls, 1)
			refs := data.Messages[0].ToolCalls[0].RepositoryTouches
			require.Len(t, refs, 2)
			assert.Equal(t, "example.com/team/app", refs[0].Identity.NormalizedRemote)
			assert.Empty(t, refs[0].Identity.RootKey)
			assert.Equal(t, "example.com/original", refs[1].Identity.NormalizedRemote)
		}},
	} {
		t.Run(tc.name, tc.run)
	}
}
