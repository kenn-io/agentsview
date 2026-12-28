package rebuilddb

import (
	"fmt"
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"go.kenn.io/agentsview/internal/db/artifactdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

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
	dest := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "dest.db"), "destination"))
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
	data, err := artifactdb.New(dest.DB).LoadArtifactExportData(ctx, "s", smallArtifactExportLoadLimits())
	require.NoError(t, err)
	require.Len(t, data.Messages, 1)
	require.Len(t, data.Messages[0].ToolCalls, 1)
	refs := data.Messages[0].ToolCalls[0].RepositoryTouches
	require.Len(t, refs, 1)
	require.NotNil(t, refs[0].Identity)
	assert.Equal(t, "example.com/team/app", refs[0].Identity.NormalizedRemote)
	assert.Empty(t, refs[0].Identity.RootKey, "exchange artifacts omit the checkout root")
}

func TestCopyRepositoryTouchesMatchesRepeatedAndMissingIDs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	sourcePath := filepath.Join(t.TempDir(), "source.db")
	source := coretest.OpenUnmanaged(t, sourcePath, "source")
	require.NoError(t, source.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local"}))
	calls := []db.Message{
		{SessionID: "s", Ordinal: 7, Role: "assistant", ToolCalls: []db.ToolCall{{ToolUseID: "unique", ToolName: "read", RepositoryTouches: coretest.TestTouch("saved")}}},
		{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{ToolUseID: "same", ToolName: "read", RepositoryTouches: coretest.TestTouch("app")}}},
		{SessionID: "s", Ordinal: 3, Role: "assistant", ToolCalls: []db.ToolCall{{ToolUseID: "same", ToolName: "read", RepositoryTouches: coretest.TestTouch("lib")}}},
		{SessionID: "s", Ordinal: 5, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "read", RepositoryTouches: coretest.TestTouch("third")}}},
	}
	require.NoError(t, source.ReplaceSessionMessages(ctx, "s", calls))
	require.NoError(t, source.Close())
	dest := testDB(t)
	dest.SetArchiveContent(config.ArchiveContentTranscripts)
	require.NoError(t, dest.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local"}))
	for i := range calls {
		calls[i].ToolCalls[0].RepositoryTouches = nil
	}
	calls[0].Ordinal = 9
	calls[0].ToolCalls[0].RepositoryTouches = coretest.TestTouch("different")
	require.NoError(t, dest.ReplaceSessionMessages(ctx, "s", calls))
	require.NoError(t, dest.CopySessionMetadataFrom(ctx, sourcePath))
	require.Equal(t, map[int]string{1: "app", 3: "lib", 5: "third", 9: "saved"}, coretest.SavedTouchLabels(t, dest.DB, "s"))
}

func TestUsageOnlyRebuildKeepsSavedTouchFromFullArchive(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("fresh=%t", fresh), func(t *testing.T) {
			ctx := t.Context()
			sourcePath := filepath.Join(t.TempDir(), "source.db")
			source := coretest.OpenUnmanaged(t, sourcePath, "source")
			require.NoError(t, artifactdb.New(source).ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
			require.NoError(t, source.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local"}))
			messages := []db.Message{{SessionID: "s", Ordinal: 0, Role: "user", Content: "private"}, {SessionID: "s", Ordinal: 1, Role: "assistant", Model: "model", TokenUsage: []byte(`{"output_tokens":10}`), ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "Read", RepositoryTouches: coretest.TestTouch("app")}}}}
			require.NoError(t, source.ReplaceSessionMessages(ctx, "s", messages))
			require.NoError(t, source.Close())
			dest := testDB(t)
			dest.SetArchiveContent(config.ArchiveContentUsage)
			require.NoError(t, projectdb.New(dest.DB).CopyArchiveIdentityFrom(ctx, sourcePath))
			require.NoError(t, dest.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local"}))
			scope, err := dest.RepositoryTouchScope(ctx)
			require.NoError(t, err)
			messages[1].ToolCalls[0].RepositoryTouches = nil
			if fresh {
				messages[1].ToolCalls[0].RepositoryTouches = coretest.TestTouch("changed")
			}
			db.PrepareUsageRepositoryTouchKey(&messages[1].ToolCalls[0], "s", scope.ArchiveSalt)
			db.KeepUsageRebuildTouch(&messages[1].ToolCalls[0])
			require.NoError(t, dest.ReplaceSessionMessages(ctx, "s", messages))
			require.NoError(t, dest.CopySessionMetadataFrom(ctx, sourcePath))
			assert.Equal(t, map[int]string{messages[1].Ordinal: "app"}, coretest.SavedTouchLabels(t, dest.DB, "s"))
		})
	}
}

func TestSavedTouchSurvivesLooseningUsagePolicy(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		for _, rebuild := range []bool{false, true} {
			t.Run(fmt.Sprintf("fresh=%t/rebuild=%t", fresh, rebuild), func(t *testing.T) {
				ctx := t.Context()
				path := filepath.Join(t.TempDir(), "source.db")
				source := coretest.OpenUnmanaged(t, path, "source")
				source.SetArchiveContent(config.ArchiveContentUsage)
				require.NoError(t, artifactdb.New(source).ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
				require.NoError(t, source.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local"}))
				scope, err := source.RepositoryTouchScope(ctx)
				require.NoError(t, err)
				call := db.ToolCall{ToolUseID: "call", ToolName: "Read", RepositoryTouches: coretest.TestTouch("app")}
				db.PrepareUsageRepositoryTouchKey(&call, "s", scope.ArchiveSalt)
				require.NoError(t, source.ReplaceSessionMessages(ctx, "s", []db.Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{call}}}))
				require.NoError(t, source.Close())
				var dest *Rebuild
				if rebuild {
					dest = testDB(t)
					require.NoError(t, projectdb.New(dest.DB).CopyArchiveIdentityFrom(ctx, path))
					require.NoError(t, dest.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local"}))
				} else {
					destReopened135, err := db.OpenIsolated(ctx, path)
					require.NoError(t, err)
					dest = New(destReopened135)
					t.Cleanup(func() { require.NoError(t, dest.Close()) })
				}
				dest.SetArchiveContent(config.ArchiveContentFull)
				call = db.ToolCall{ToolUseID: "call", ToolName: "Read"}
				if fresh {
					call.RepositoryTouches = coretest.TestTouch("changed")
				}
				require.NoError(t, dest.ReplaceSessionMessages(ctx, "s", []db.Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{call}}}))
				if rebuild {
					require.NoError(t, dest.CopySessionMetadataFrom(ctx, path))
				}
				assert.Equal(t, map[int]string{1: "app"}, coretest.SavedTouchLabels(t, dest.DB, "s"))
				messages, err := dest.GetAllMessages(ctx, "s")
				require.NoError(t, err)
				require.Len(t, messages, 1)
				require.Len(t, messages[0].ToolCalls, 1)
				assert.Equal(t, "call", messages[0].ToolCalls[0].ToolUseID)
			})
		}
	}
}

func TestUsageOnlyRebuildMatchesMovedCallsByOpaqueID(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	sourcePath := filepath.Join(t.TempDir(), "source.db")
	source := coretest.OpenUnmanaged(t, sourcePath, "source")
	require.NoError(t, artifactdb.New(source).ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
	require.NoError(t, source.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local"}))
	var messages []db.Message
	want := make(map[int]string)
	for i := range 32 {
		id := fmt.Sprintf("call-%d", i)
		messages = append(messages, db.Message{SessionID: "s", Ordinal: i + 1, Role: "assistant", ToolCalls: []db.ToolCall{{ToolUseID: id, ToolName: "Read", RepositoryTouches: coretest.TestTouch(id)}}})
		want[64-i] = id
	}
	require.NoError(t, source.ReplaceSessionMessages(ctx, "s", messages))
	require.NoError(t, source.Close())
	dest := testDB(t)
	dest.SetArchiveContent(config.ArchiveContentUsage)
	require.NoError(t, projectdb.New(dest.DB).CopyArchiveIdentityFrom(ctx, sourcePath))
	require.NoError(t, dest.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local"}))
	scope, err := dest.RepositoryTouchScope(ctx)
	require.NoError(t, err)
	for i := range messages {
		messages[i].Ordinal = 64 - i
		messages[i].ToolCalls[0].RepositoryTouches = nil
		if i == 0 {
			messages[i].ToolCalls[0].RepositoryTouches = coretest.TestTouch("changed")
		}
		db.PrepareUsageRepositoryTouchKey(&messages[i].ToolCalls[0], "s", scope.ArchiveSalt)
		db.KeepUsageRebuildTouch(&messages[i].ToolCalls[0])
	}
	blank := db.ToolCall{ToolName: "Read"}
	db.PrepareUsageRepositoryTouchKey(&blank, "s", scope.ArchiveSalt)
	db.KeepUsageRebuildTouch(&blank)
	messages = append(messages, db.Message{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{blank}})
	require.NoError(t, dest.ReplaceSessionMessages(ctx, "s", messages))
	require.NoError(t, dest.CopySessionMetadataFrom(ctx, sourcePath))
	assert.Equal(t, want, coretest.SavedTouchLabels(t, dest.DB, "s"))
}
