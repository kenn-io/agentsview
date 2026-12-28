package db

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/export"
)

func TestArtifactRepositoryTouchesWithholdExactPath(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	require.NoError(t, d.ConfigureArtifactLocalMachine(t.Context(), testLocalInstallation))
	refs := repositoryTouchRefs(t, d, export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", RepositoryPath: "/workspace/app"})
	refs[0].PathExact = true
	raw, err := json.Marshal(refs)
	require.NoError(t, err)
	shared, err := decodeArtifactRepositoryTouches(string(raw))
	require.NoError(t, err)
	require.Len(t, shared, 1)
	assert.False(t, shared[0].PathExact)
	assert.Nil(t, shared[0].Identity)
	assert.Equal(t, export.ProjectResolutionUnknown, shared[0].Resolution)
}

// testTouch returns a valid catalog-safe reference for a remote repository.
func testTouch(name string) []export.ProjectReference {
	digest := sha256.Sum256([]byte(name))
	key := hex.EncodeToString(digest[:])
	return []export.ProjectReference{{DisplayLabel: name, Resolution: export.ProjectResolutionResolved, Identity: &export.ProjectIdentity{Key: "p1:sha256:" + key, RepositoryKey: "repo1:sha256:" + key, Kind: export.ProjectKindGitRemote, NormalizedRemote: "example.com/" + name}}}
}

func TestMergeRepositoryTouchEvidencePreservesFreshOrderAndAmbiguity(t *testing.T) {
	t.Parallel()
	a, b := testTouch("a")[0], testTouch("b")[0]
	a.Identity.RootKey, b.Identity.RootKey = "root-a", "root-b"
	ambiguous := a
	identity := *a.Identity
	identity.RootKey = "root-child"
	ambiguous.Identity, ambiguous.Resolution = &identity, export.ProjectResolutionAmbiguous
	ambiguous.LocalAncestorRootKeys = []string{"root-a"}
	assert.Equal(t, []export.ProjectReference{a, b}, MergeRepositoryTouchEvidence([]export.ProjectReference{b}, []export.ProjectReference{a, b}))
	assert.Equal(t, []export.ProjectReference{ambiguous}, MergeRepositoryTouchEvidence([]export.ProjectReference{a}, []export.ProjectReference{ambiguous}))
	rootless := testTouch("saved")[0]
	assert.Equal(t, []export.ProjectReference{a, rootless}, MergeRepositoryTouchEvidence([]export.ProjectReference{a, rootless}, []export.ProjectReference{a}))
	assert.Equal(t, []export.ProjectReference{rootless, a}, MergeRepositoryTouchEvidence([]export.ProjectReference{rootless}, []export.ProjectReference{a}))
	local := a
	localIdentity := *a.Identity
	localIdentity.Kind = export.ProjectKindMachineRoot
	local.Identity = &localIdentity
	assert.Equal(t, []export.ProjectReference{a, b}, MergeRepositoryTouchEvidence([]export.ProjectReference{local, b}, []export.ProjectReference{a}))
	assert.Equal(t, []export.ProjectReference{a, b}, MergeRepositoryTouchEvidence([]export.ProjectReference{a, b}, []export.ProjectReference{a}))
}

// savedTouchLabels returns the final touch label of each call with evidence,
// keyed by message ordinal.
func savedTouchLabels(t *testing.T, d *DB, sessionID string) map[int]string {
	t.Helper()
	rows, err := d.getReader().QueryContext(t.Context(), `SELECT m.ordinal,COALESCE(t.tool_use_id,''),t.tool_name,COALESCE(t.input_json,''),COALESCE(t.file_path,''),t.repository_touches FROM tool_calls t JOIN messages m ON m.id=t.message_id WHERE t.session_id=? AND t.repository_touches IS NOT NULL`, sessionID)
	require.NoError(t, err)
	defer rows.Close()
	labels := map[int]string{}
	for rows.Next() {
		var ordinal int
		var call ToolCall
		var raw string
		require.NoError(t, rows.Scan(&ordinal, &call.ToolUseID, &call.ToolName, &call.InputJSON, &call.FilePath, &raw))
		refs, err := decodeRepositoryTouches(raw)
		require.NoError(t, err)
		if len(refs) > 0 {
			labels[ordinal] = refs[len(refs)-1].DisplayLabel
		}
	}
	require.NoError(t, rows.Err())
	return labels
}

func TestRepositoryTouchesFollowUniqueCalls(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "session", Agent: "codex", Machine: "local"}))
	original := []Message{{SessionID: "session", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "read", InputJSON: `{"path":"file"}`, RepositoryTouches: testTouch("app")}}}}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "session", original))
	assert.Equal(t, map[int]string{1: "app"}, savedTouchLabels(t, d, "session"))
	moved := []Message{{SessionID: "session", Ordinal: 3, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "read", InputJSON: `{"path":"file"}`}}}}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "session", moved))
	assert.Equal(t, map[int]string{3: "app"}, savedTouchLabels(t, d, "session"))
	// Tool identity and index retain the saved touch across input changes.
	moved[0].ToolCalls[0].InputJSON = `{"path":"other"}`
	moved[0].ToolCalls[0].RepositoryTouches = nil
	require.NoError(t, d.ReplaceSessionMessages(ctx, "session", moved))
	assert.Equal(t, map[int]string{3: "app"}, savedTouchLabels(t, d, "session"))
	t.Run("without tool ID", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
		call := ToolCall{ToolName: "Read", FilePath: "/workspace/app/file", RepositoryTouches: testTouch("app")}
		msgs := []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{call}}}
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
		msgs[0].Ordinal = 2
		msgs[0].ToolCalls[0].RepositoryTouches = nil
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
		assert.Empty(t, savedTouchLabels(t, d, "s"))
		msgs[0].ToolCalls[0].RepositoryTouches = testTouch("app")
		msgs = append(msgs, Message{SessionID: "s", Ordinal: 3, Role: "assistant", ToolCalls: []ToolCall{{ToolName: "Read"}}})
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
		assert.Equal(t, map[int]string{2: "app"}, savedTouchLabels(t, d, "s"))
		msgs[0].ToolCalls[0].RepositoryTouches = nil
		msgs[0].Ordinal, msgs[1].Ordinal = 4, 5
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
		assert.Empty(t, savedTouchLabels(t, d, "s"))
	})
	t.Run("repeated ID with moved ordinals", func(t *testing.T) {
		d := testDB(t)
		require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "s", Agent: "codex", Machine: "local"}))
		msgs := []Message{
			{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "same", ToolName: "Read", RepositoryTouches: testTouch("app")}}},
			{SessionID: "s", Ordinal: 2, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "same", ToolName: "Read", RepositoryTouches: testTouch("lib")}}},
		}
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), "s", msgs))
		for i := range msgs {
			msgs[i].Ordinal += 2
			msgs[i].ToolCalls[0].RepositoryTouches = nil
		}
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), "s", msgs))
		assert.Empty(t, savedTouchLabels(t, d, "s"))
	})
	t.Run("saved identity wins", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
		call := ToolCall{ToolUseID: "call", ToolName: "Read", InputJSON: `{"path":"file"}`, RepositoryTouches: testTouch("child")}
		msgs := []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{call}}}
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
		msgs[0].Content = "rewritten"
		msgs[0].ToolCalls[0].RepositoryTouches = testTouch("parent")
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
		assert.Equal(t, map[int]string{1: "child"}, savedTouchLabels(t, d, "s"))
	})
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
			seedArtifactOrigin(t, d)
			ctx := t.Context()
			require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
			msgs := []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", Content: "unchanged", ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "Read"}}}}
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
			clearArtifactExportQueue(t, d)
			msgs[0].ToolCalls[0].RepositoryTouches = testTouch("app")
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
			assert.Equal(t, map[int]string{1: "app"}, savedTouchLabels(t, d, "s"))
			assert.Equal(t, []string{"s"}, artifactExportQueueIDs(t, d))
		}},
		{name: "remote promotion", run: func(t *testing.T) {
			t.Helper()
			d := testDB(t)
			seedArtifactOrigin(t, d)
			ctx := t.Context()
			require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
			observation := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", RepositoryPath: "/workspace/app", WorktreeRootPath: "/workspace/app", WorktreeRelationship: export.WorktreeMain}
			local := repositoryTouchRefs(t, d, observation)
			savedRemote := testTouch("original")[0]
			msgs := []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", Content: "unchanged", ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "Read", RepositoryTouches: []export.ProjectReference{local[0], savedRemote}}}}}
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
			clearArtifactExportQueue(t, d)
			scope, err := d.RepositoryTouchScope(ctx)
			require.NoError(t, err)
			observation.GitRemote = "https://example.com/team/app.git"
			remote, ok := export.RepositoryTouchReference(observation, scope)
			require.True(t, ok)
			resolved := export.ResolveProjectReferenceFromObservation(observation, scope)
			remote.Identity.RootKey = resolved.Identity.RootKey
			msgs[0].ToolCalls[0].RepositoryTouches = []export.ProjectReference{remote, testTouch("changed")[0]}
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
			assert.Equal(t, []string{"s"}, artifactExportQueueIDs(t, d))
			data, err := d.LoadArtifactExportData(ctx, "s", smallArtifactExportLoadLimits())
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

func TestCopyRepositoryTouchesPromotesSameCheckout(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := testDBAtPath(t, sourcePath, "source")
	require.NoError(t, source.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	require.NoError(t, source.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	observation := export.ProjectIdentityObservation{Project: "app", Machine: "local", RootPath: "/workspace/app", RepositoryPath: "/workspace/app", WorktreeRootPath: "/workspace/app", WorktreeRelationship: export.WorktreeMain}
	local := repositoryTouchRefs(t, source, observation)
	require.Equal(t, export.ProjectKindMachineRoot, local[0].Identity.Kind)
	call := ToolCall{ToolUseID: "call", ToolName: "Read", RepositoryTouches: local}
	require.NoError(t, source.ReplaceSessionMessages(ctx, "s", []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{call}}}))
	require.NoError(t, source.Close())
	dest := testDBAtPath(t, filepath.Join(dir, "dest.db"), "destination")
	t.Cleanup(func() { _ = dest.Close() })
	require.NoError(t, dest.CopyArchiveIdentityFrom(ctx, sourcePath))
	require.NoError(t, dest.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	scope, err := dest.RepositoryTouchScope(ctx)
	require.NoError(t, err)
	observation.GitRemote = "https://example.com/team/app.git"
	remote, ok := export.RepositoryTouchReference(observation, scope)
	require.True(t, ok)
	resolved := export.ResolveProjectReferenceFromObservation(observation, scope)
	remote.Identity.RootKey = resolved.Identity.RootKey
	require.Equal(t, local[0].Identity.RootKey, remote.Identity.RootKey)
	call.RepositoryTouches = []export.ProjectReference{remote}
	require.NoError(t, dest.ReplaceSessionMessages(ctx, "s", []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{call}}}))
	require.NoError(t, dest.CopySessionMetadataFrom(ctx, sourcePath))
	data, err := dest.LoadArtifactExportData(ctx, "s", smallArtifactExportLoadLimits())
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
	source := testDBAtPath(t, sourcePath, "source")
	require.NoError(t, source.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	calls := []Message{
		{SessionID: "s", Ordinal: 7, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "unique", ToolName: "read", RepositoryTouches: testTouch("saved")}}},
		{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "same", ToolName: "read", RepositoryTouches: testTouch("app")}}},
		{SessionID: "s", Ordinal: 3, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "same", ToolName: "read", RepositoryTouches: testTouch("lib")}}},
		{SessionID: "s", Ordinal: 5, Role: "assistant", ToolCalls: []ToolCall{{ToolName: "read", RepositoryTouches: testTouch("third")}}},
	}
	require.NoError(t, source.ReplaceSessionMessages(ctx, "s", calls))
	require.NoError(t, source.Close())
	dest := testDB(t)
	dest.SetArchiveContent(config.ArchiveContentTranscripts)
	require.NoError(t, dest.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	for i := range calls {
		calls[i].ToolCalls[0].RepositoryTouches = nil
	}
	calls[0].Ordinal = 9
	calls[0].ToolCalls[0].RepositoryTouches = testTouch("different")
	require.NoError(t, dest.ReplaceSessionMessages(ctx, "s", calls))
	require.NoError(t, dest.CopySessionMetadataFrom(ctx, sourcePath))
	require.Equal(t, map[int]string{1: "app", 3: "lib", 5: "third", 9: "saved"}, savedTouchLabels(t, dest, "s"))
}

func TestUsageOnlyRebuildKeepsSavedTouchFromFullArchive(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("fresh=%t", fresh), func(t *testing.T) {
			ctx := t.Context()
			sourcePath := filepath.Join(t.TempDir(), "source.db")
			source := testDBAtPath(t, sourcePath, "source")
			require.NoError(t, source.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
			require.NoError(t, source.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
			messages := []Message{{SessionID: "s", Ordinal: 0, Role: "user", Content: "private"}, {SessionID: "s", Ordinal: 1, Role: "assistant", Model: "model", TokenUsage: []byte(`{"output_tokens":10}`), ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "Read", RepositoryTouches: testTouch("app")}}}}
			require.NoError(t, source.ReplaceSessionMessages(ctx, "s", messages))
			require.NoError(t, source.Close())
			dest := testDB(t)
			dest.SetArchiveContent(config.ArchiveContentUsage)
			require.NoError(t, dest.CopyArchiveIdentityFrom(ctx, sourcePath))
			require.NoError(t, dest.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
			scope, err := dest.RepositoryTouchScope(ctx)
			require.NoError(t, err)
			messages[1].ToolCalls[0].RepositoryTouches = nil
			if fresh {
				messages[1].ToolCalls[0].RepositoryTouches = testTouch("changed")
			}
			PrepareUsageRepositoryTouchKey(&messages[1].ToolCalls[0], "s", scope.ArchiveSalt)
			KeepUsageRebuildTouch(&messages[1].ToolCalls[0])
			require.NoError(t, dest.ReplaceSessionMessages(ctx, "s", messages))
			require.NoError(t, dest.CopySessionMetadataFrom(ctx, sourcePath))
			assert.Equal(t, map[int]string{messages[1].Ordinal: "app"}, savedTouchLabels(t, dest, "s"))
		})
	}
}

func TestSavedTouchSurvivesLooseningUsagePolicy(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		for _, rebuild := range []bool{false, true} {
			t.Run(fmt.Sprintf("fresh=%t/rebuild=%t", fresh, rebuild), func(t *testing.T) {
				ctx := t.Context()
				path := filepath.Join(t.TempDir(), "source.db")
				source := testDBAtPath(t, path, "source")
				source.SetArchiveContent(config.ArchiveContentUsage)
				require.NoError(t, source.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
				require.NoError(t, source.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
				scope, err := source.RepositoryTouchScope(ctx)
				require.NoError(t, err)
				call := ToolCall{ToolUseID: "call", ToolName: "Read", RepositoryTouches: testTouch("app")}
				PrepareUsageRepositoryTouchKey(&call, "s", scope.ArchiveSalt)
				require.NoError(t, source.ReplaceSessionMessages(ctx, "s", []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{call}}}))
				require.NoError(t, source.Close())
				var dest *DB
				if rebuild {
					dest = testDB(t)
					require.NoError(t, dest.CopyArchiveIdentityFrom(ctx, path))
					require.NoError(t, dest.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
				} else {
					dest, err = OpenIsolated(ctx, path)
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, dest.Close()) })
				}
				dest.SetArchiveContent(config.ArchiveContentFull)
				call = ToolCall{ToolUseID: "call", ToolName: "Read"}
				if fresh {
					call.RepositoryTouches = testTouch("changed")
				}
				require.NoError(t, dest.ReplaceSessionMessages(ctx, "s", []Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{call}}}))
				if rebuild {
					require.NoError(t, dest.CopySessionMetadataFrom(ctx, path))
				}
				assert.Equal(t, map[int]string{1: "app"}, savedTouchLabels(t, dest, "s"))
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
	source := testDBAtPath(t, sourcePath, "source")
	require.NoError(t, source.ConfigureArtifactLocalMachine(ctx, testLocalInstallation))
	require.NoError(t, source.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	var messages []Message
	want := make(map[int]string)
	for i := range 32 {
		id := fmt.Sprintf("call-%d", i)
		messages = append(messages, Message{SessionID: "s", Ordinal: i + 1, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: id, ToolName: "Read", RepositoryTouches: testTouch(id)}}})
		want[64-i] = id
	}
	require.NoError(t, source.ReplaceSessionMessages(ctx, "s", messages))
	require.NoError(t, source.Close())
	dest := testDB(t)
	dest.SetArchiveContent(config.ArchiveContentUsage)
	require.NoError(t, dest.CopyArchiveIdentityFrom(ctx, sourcePath))
	require.NoError(t, dest.UpsertSession(ctx, Session{ID: "s", Agent: "codex", Machine: "local"}))
	scope, err := dest.RepositoryTouchScope(ctx)
	require.NoError(t, err)
	for i := range messages {
		messages[i].Ordinal = 64 - i
		messages[i].ToolCalls[0].RepositoryTouches = nil
		if i == 0 {
			messages[i].ToolCalls[0].RepositoryTouches = testTouch("changed")
		}
		PrepareUsageRepositoryTouchKey(&messages[i].ToolCalls[0], "s", scope.ArchiveSalt)
		KeepUsageRebuildTouch(&messages[i].ToolCalls[0])
	}
	blank := ToolCall{ToolName: "Read"}
	PrepareUsageRepositoryTouchKey(&blank, "s", scope.ArchiveSalt)
	KeepUsageRebuildTouch(&blank)
	messages = append(messages, Message{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{blank}})
	require.NoError(t, dest.ReplaceSessionMessages(ctx, "s", messages))
	require.NoError(t, dest.CopySessionMetadataFrom(ctx, sourcePath))
	assert.Equal(t, want, savedTouchLabels(t, dest, "s"))
}

func TestReplacementCheckoutTouchRemainsUnknown(t *testing.T) {
	old, replacement := testTouch("original")[0], testTouch("replacement")[0]
	old.Identity.RootKey, replacement.Identity.RootKey = "same-checkout-path", "same-checkout-path"
	merged := MergeRepositoryTouchEvidence([]export.ProjectReference{old}, []export.ProjectReference{replacement})
	require.Len(t, merged, 1)
	require.Equal(t, "example.com/replacement", merged[0].Identity.NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionUnknown, merged[0].Resolution)
	merged = MergeRepositoryTouchEvidence(merged, []export.ProjectReference{replacement})
	require.Len(t, merged, 1)
	assert.Equal(t, export.ProjectResolutionUnknown, merged[0].Resolution)
	t.Run("remote removed then replaced", func(t *testing.T) {
		local := old
		identity := *old.Identity
		identity.Kind, identity.Key, identity.NormalizedRemote = export.ProjectKindMachineRoot, "local-key", ""
		local.Identity = &identity
		merged := MergeRepositoryTouchEvidence([]export.ProjectReference{old}, []export.ProjectReference{local})
		require.Len(t, merged, 1)
		require.Equal(t, export.ProjectResolutionUnknown, merged[0].Resolution)
		merged = MergeRepositoryTouchEvidence(merged, []export.ProjectReference{replacement})
		require.Len(t, merged, 1)
		assert.Equal(t, export.ProjectResolutionUnknown, merged[0].Resolution)
	})
	t.Run("unknown parent replaced by nested checkout", func(t *testing.T) {
		parent := old
		parent.Resolution = export.ProjectResolutionUnknown
		nested := replacement
		identity := *replacement.Identity
		identity.RootKey = "nested-checkout-path"
		nested.Identity = &identity
		nested.LocalAncestorRootKeys = []string{parent.Identity.RootKey}
		merged := MergeRepositoryTouchEvidence([]export.ProjectReference{parent}, []export.ProjectReference{nested})
		require.Len(t, merged, 1)
		assert.Equal(t, export.ProjectResolutionUnknown, merged[0].Resolution)
	})
	t.Run("changed legacy root key", func(t *testing.T) {
		fresh := replacement
		identity := *replacement.Identity
		identity.RootKey = "corrected-checkout-path"
		fresh.Identity = &identity
		merged := MergeRepositoryTouchEvidence([]export.ProjectReference{old}, []export.ProjectReference{fresh})
		require.Len(t, merged, 2)
		assert.Equal(t, export.ProjectResolutionUnknown, merged[1].Resolution)
		identity.Kind, identity.Key, identity.NormalizedRemote = export.ProjectKindMachineRoot, "local-key", ""
		merged = MergeRepositoryTouchEvidence([]export.ProjectReference{old}, []export.ProjectReference{fresh})
		require.Len(t, merged, 2)
		assert.Equal(t, export.ProjectResolutionResolved, merged[1].Resolution)
	})
}

func TestMergeRepositoryTouchEvidenceAfterWorkdirDeleted(t *testing.T) {
	t.Parallel()
	workdir, payments := testTouch("workdir")[0], testTouch("payments")[0]
	workdir.Identity.RootKey, payments.Identity.RootKey = "worktree", "payments"
	payments.Shell = true
	saved := []export.ProjectReference{workdir}
	fresh := []export.ProjectReference{payments}
	want := []export.ProjectReference{workdir, payments}
	assert.Equal(t, want, MergeRepositoryTouchEvidence(saved, fresh))
	payments.LocalAncestorRootKeys = []string{"worktree"}
	assert.Equal(t, []export.ProjectReference{workdir, payments}, MergeRepositoryTouchEvidence(saved, []export.ProjectReference{payments}))
}
