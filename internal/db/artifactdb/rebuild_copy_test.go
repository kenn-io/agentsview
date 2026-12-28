package artifactdb_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/artifactdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
	"go.kenn.io/agentsview/internal/export"
)

func TestCopySyncStatePreservesArtifactImportAuthority(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := coretest.OpenUnmanaged(t, sourcePath, "source")
	work := artifactdb.ArtifactImportTestWork("peer-a1b2c3", 2)
	require.NoError(t, artifactdb.New(source).EnqueueArtifactImport(ctx, work))
	attempt, err := artifactdb.New(source).ReserveArtifactImportAttemptGeneration(ctx)
	require.NoError(t, err)
	pending, err := artifactdb.New(source).PendingArtifactImports(
		ctx,
		attempt,
		10,
	)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	marked, err := artifactdb.New(source).MarkArtifactImportAttempted(
		ctx, pending[0], attempt,
	)
	require.NoError(t, err)
	require.True(t, marked)
	marked, err = artifactdb.New(source).MarkArtifactImportQuarantinePending(ctx, pending[0])
	require.NoError(t, err)
	require.True(t, marked)

	head := artifactdb.ArtifactPeerCheckpointHead{
		Origin:           work.Origin,
		Sequence:         2,
		CheckpointSHA256: strings.Repeat("d", 64),
		CheckpointSize:   99,
	}
	_, err = artifactdb.New(source).RecordArtifactPeerCheckpointHead(ctx, head)
	require.NoError(t, err)
	landing := artifactdb.ArtifactCheckpointLanding(head)
	sessionMap := map[string]string{
		head.Origin + "~one": strings.Repeat("e", 64),
	}
	imported := artifactdb.ArtifactImportedSession{
		Origin:            head.Origin,
		GID:               head.Origin + "~one",
		ManifestHash:      sessionMap[head.Origin+"~one"],
		ImportedSessionID: head.Origin + "~one",
	}
	require.NoError(t, artifactdb.New(source).RecordArtifactImportedSession(ctx, imported))
	require.NoError(t, artifactdb.New(source).BeginArtifactCheckpointStage(ctx, landing, 1))
	require.NoError(t, artifactdb.New(source).StageArtifactCheckpointSessions(
		ctx, landing, []artifactdb.ArtifactCheckpointSession{{
			GID: imported.GID, ManifestHash: imported.ManifestHash,
		}},
	))
	require.NoError(t, artifactdb.New(source).CompleteArtifactCheckpointStage(
		ctx, landing, 1,
	))
	require.NoError(t, artifactdb.New(source).RecordArtifactCheckpointLandingFromStage(
		ctx, landing,
	))
	partial := artifactdb.ArtifactCheckpointLanding{
		Origin: "peer-b2c3d4", Sequence: 1,
		CheckpointSHA256: strings.Repeat("f", 64),
		CheckpointSize:   88,
	}
	_, err = artifactdb.New(source).RecordArtifactPeerCheckpointHead(
		ctx, artifactdb.ArtifactPeerCheckpointHead(partial),
	)
	require.NoError(t, err)
	require.NoError(t, artifactdb.New(source).BeginArtifactCheckpointStage(ctx, partial, 2))
	require.NoError(t, artifactdb.New(source).StageArtifactCheckpointSessionPage(
		ctx, partial,
		[]artifactdb.ArtifactCheckpointSession{{
			GID:          partial.Origin + "~partial",
			ManifestHash: strings.Repeat("1", 64),
		}},
		0, 42,
	))
	require.NoError(t, source.Close())

	destination := rebuilddb.New(coretest.OpenUnmanaged(
		t, filepath.Join(dir, "destination.db"), "destination",
	))
	defer destination.Close()
	require.NoError(t, destination.CopySyncStateFrom(t.Context(), sourcePath))

	nextAttempt, err := artifactdb.New(destination.DB).ReserveArtifactImportAttemptGeneration(ctx)
	require.NoError(t, err)
	assert.Greater(t, nextAttempt, attempt)
	pending, err = artifactdb.New(destination.DB).PendingArtifactImports(
		ctx,
		nextAttempt,
		10,
	)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, work.Name, pending[0].Name)
	assert.True(t, pending[0].QuarantinePending)

	gotHead, found, err := artifactdb.New(destination.DB).GetArtifactPeerCheckpointHead(
		ctx, head.Origin,
	)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, head, gotHead)
	gotLanding, gotMap, found, err := artifactdb.New(destination.DB).GetArtifactCheckpointLanding(ctx, head.Origin)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, landing, gotLanding)
	assert.Equal(t, sessionMap, gotMap)
	gotProvenance, err := artifactdb.New(destination.DB).ArtifactImportedManifestHashes(
		ctx, head.Origin, []string{imported.GID},
	)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		imported.GID: imported.ManifestHash,
	}, gotProvenance)
	require.NoError(t, artifactdb.New(destination.DB).BeginArtifactCheckpointStage(ctx, partial, 2))
	progress, err := artifactdb.New(destination.DB).ArtifactCheckpointStageProgress(ctx, partial)
	require.NoError(t, err)
	assert.False(t, progress.Complete)
	assert.Equal(t, 1, progress.DecodedCount)
	assert.Equal(t, int64(42), progress.DecodeOffset)
}

func TestCopySyncStateRejectsIncompatibleCheckpointStages(t *testing.T) {
	tests := []struct {
		name               string
		sourceEntries      []artifactdb.ArtifactCheckpointSession
		destinationEntries []artifactdb.ArtifactCheckpointSession
		sourceOffset       int64
		destinationOffset  int64
		complete           bool
	}{
		{
			name: "complete stages have different session sets",
			sourceEntries: []artifactdb.ArtifactCheckpointSession{
				{GID: "peer-a1b2c3~one", ManifestHash: strings.Repeat("1", 64)},
				{GID: "peer-a1b2c3~two", ManifestHash: strings.Repeat("2", 64)},
			},
			destinationEntries: []artifactdb.ArtifactCheckpointSession{
				{GID: "peer-a1b2c3~one", ManifestHash: strings.Repeat("1", 64)},
				{GID: "peer-a1b2c3~three", ManifestHash: strings.Repeat("3", 64)},
			},
			complete: true,
		},
		{
			name: "partial stages have different decoded prefixes",
			sourceEntries: []artifactdb.ArtifactCheckpointSession{
				{GID: "peer-a1b2c3~one", ManifestHash: strings.Repeat("1", 64)},
			},
			destinationEntries: []artifactdb.ArtifactCheckpointSession{
				{GID: "peer-a1b2c3~two", ManifestHash: strings.Repeat("2", 64)},
			},
			sourceOffset:      10,
			destinationOffset: 10,
		},
		{
			name: "partial stage count and cursor progress cross",
			sourceEntries: []artifactdb.ArtifactCheckpointSession{
				{GID: "peer-a1b2c3~one", ManifestHash: strings.Repeat("1", 64)},
				{GID: "peer-a1b2c3~two", ManifestHash: strings.Repeat("2", 64)},
			},
			destinationEntries: []artifactdb.ArtifactCheckpointSession{
				{GID: "peer-a1b2c3~one", ManifestHash: strings.Repeat("1", 64)},
			},
			sourceOffset:      10,
			destinationOffset: 20,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sourcePath := filepath.Join(dir, "source.db")
			source := coretest.OpenUnmanaged(t, sourcePath, "source")
			landing := artifactdb.ArtifactCheckpointLanding{
				Origin:           "peer-a1b2c3",
				Sequence:         4,
				CheckpointSHA256: strings.Repeat("a", 64),
				CheckpointSize:   91,
			}
			artifactdb.StageCheckpointForCopyTest(
				t, artifactdb.New(source), landing, tc.sourceEntries,
				tc.sourceOffset, tc.complete,
			)
			require.NoError(t, source.Close())

			destination := rebuilddb.New(coretest.OpenUnmanaged(
				t, filepath.Join(dir, "destination.db"), "destination",
			))
			defer destination.Close()
			artifactdb.StageCheckpointForCopyTest(
				t, artifactdb.New(destination.DB), landing, tc.destinationEntries,
				tc.destinationOffset, tc.complete,
			)

			err := destination.CopySyncStateFrom(t.Context(), sourcePath)
			require.ErrorIs(t, err, artifactdb.ErrArtifactImportConflict)
		})
	}
}

func TestCopySyncStateMergesCompatibleCheckpointStagePrefix(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := coretest.OpenUnmanaged(t, sourcePath, "source")
	landing := artifactdb.ArtifactCheckpointLanding{
		Origin:           "peer-a1b2c3",
		Sequence:         4,
		CheckpointSHA256: strings.Repeat("a", 64),
		CheckpointSize:   91,
	}
	one := artifactdb.ArtifactCheckpointSession{
		GID: landing.Origin + "~one", ManifestHash: strings.Repeat("1", 64),
	}
	two := artifactdb.ArtifactCheckpointSession{
		GID: landing.Origin + "~two", ManifestHash: strings.Repeat("2", 64),
	}
	artifactdb.StageCheckpointForCopyTest(
		t, artifactdb.New(source), landing, []artifactdb.ArtifactCheckpointSession{one, two}, 20, false,
	)
	require.NoError(t, source.Close())

	destination := rebuilddb.New(coretest.OpenUnmanaged(
		t, filepath.Join(dir, "destination.db"), "destination",
	))
	defer destination.Close()
	artifactdb.StageCheckpointForCopyTest(
		t, artifactdb.New(destination.DB), landing, []artifactdb.ArtifactCheckpointSession{one}, 10, false,
	)

	require.NoError(t, destination.CopySyncStateFrom(t.Context(), sourcePath))
	progress, err := artifactdb.New(destination.DB).ArtifactCheckpointStageProgress(ctx, landing)
	require.NoError(t, err)
	assert.False(t, progress.Complete)
	assert.Equal(t, 2, progress.DecodedCount)
	assert.Equal(t, int64(20), progress.DecodeOffset)
	var stagedCount int
	require.NoError(t, destination.Reader().QueryRowContext(ctx, `
		SELECT count(*)
		FROM artifact_checkpoint_stage_sessions
		WHERE origin = ? AND sequence = ?`,
		landing.Origin, landing.Sequence,
	).Scan(&stagedCount))
	assert.Equal(t, 2, stagedCount)
}

func TestCopyRepositoryTouchesPromotesSameCheckout(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := coretest.OpenUnmanaged(t, sourcePath, "source")
	require.NoError(t, artifactdb.New(source).ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
	require.NoError(t, source.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local"}))
	observation := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", RepositoryPath: "/workspace/app", WorktreeRootPath: "/workspace/app", WorktreeRelationship: export.WorktreeMain}
	local := coretest.RepositoryTouchRefs(t, source, observation)
	require.Equal(t, export.ProjectKindMachineRoot, local[0].Identity.Kind)
	call := db.ToolCall{ToolUseID: "call", ToolName: "Read", RepositoryTouches: local}
	require.NoError(t, source.ReplaceSessionMessages(ctx, "s", []db.Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{call}}}))
	require.NoError(t, source.Close())
	dest := rebuilddb.New(coretest.OpenUnmanaged(t, filepath.Join(dir, "dest.db"), "destination"))
	t.Cleanup(func() { _ = dest.Close() })
	require.NoError(t, projectdb.New(dest.DB).CopyArchiveIdentityFrom(ctx, sourcePath))
	require.NoError(t, dest.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local"}))
	scope, err := dest.RepositoryTouchScope(ctx)
	require.NoError(t, err)
	observation.GitRemote = "https://example.com/team/app.git"
	remote, ok := export.RepositoryTouchReference(observation, scope)
	require.True(t, ok)
	resolved := export.ResolveProjectReferenceFromObservation(observation, scope)
	remote.Identity.RootKey = resolved.Identity.RootKey
	require.Equal(t, local[0].Identity.RootKey, remote.Identity.RootKey)
	call.RepositoryTouches = []export.ProjectReference{remote}
	require.NoError(t, dest.ReplaceSessionMessages(ctx, "s", []db.Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{call}}}))
	require.NoError(t, dest.CopySessionMetadataFrom(ctx, sourcePath))
	data, err := artifactdb.New(dest.DB).LoadArtifactExportData(ctx, "s", artifactdb.SmallArtifactExportLoadLimits())
	require.NoError(t, err)
	require.Len(t, data.Messages, 1)
	require.Len(t, data.Messages[0].ToolCalls, 1)
	refs := data.Messages[0].ToolCalls[0].RepositoryTouches
	require.Len(t, refs, 1)
	require.NotNil(t, refs[0].Identity)
	assert.Equal(t, "example.com/team/app", refs[0].Identity.NormalizedRemote)
	assert.Empty(t, refs[0].Identity.RootKey, "exchange artifacts omit the checkout root")
}
