package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

func TestMergeRepositoryTouchEvidencePreservesFreshOrderAndAmbiguity(t *testing.T) {
	t.Parallel()
	a, b := coretest.TestTouch("a")[0], coretest.TestTouch("b")[0]
	a.Identity.RootKey, b.Identity.RootKey = "root-a", "root-b"
	ambiguous := a
	identity := *a.Identity
	identity.RootKey = "root-child"
	ambiguous.Identity, ambiguous.Resolution = &identity, export.ProjectResolutionAmbiguous
	ambiguous.LocalAncestorRootKeys = []string{"root-a"}
	assert.Equal(t, []export.ProjectReference{a, b}, db.MergeRepositoryTouchEvidence([]export.ProjectReference{b}, []export.ProjectReference{a, b}))
	assert.Equal(t, []export.ProjectReference{ambiguous}, db.MergeRepositoryTouchEvidence([]export.ProjectReference{a}, []export.ProjectReference{ambiguous}))
	rootless := coretest.TestTouch("saved")[0]
	assert.Equal(t, []export.ProjectReference{a, rootless}, db.MergeRepositoryTouchEvidence([]export.ProjectReference{a, rootless}, []export.ProjectReference{a}))
	assert.Equal(t, []export.ProjectReference{rootless, a}, db.MergeRepositoryTouchEvidence([]export.ProjectReference{rootless}, []export.ProjectReference{a}))
	local := a
	localIdentity := *a.Identity
	localIdentity.Kind = export.ProjectKindMachineRoot
	local.Identity = &localIdentity
	assert.Equal(t, []export.ProjectReference{a, b}, db.MergeRepositoryTouchEvidence([]export.ProjectReference{local, b}, []export.ProjectReference{a}))
	assert.Equal(t, []export.ProjectReference{a, b}, db.MergeRepositoryTouchEvidence([]export.ProjectReference{a, b}, []export.ProjectReference{a}))

	workdir, payments := coretest.TestTouch("workdir")[0], coretest.TestTouch("payments")[0]
	workdir.Identity.RootKey, payments.Identity.RootKey = "worktree", "payments"
	payments.Shell = true
	saved := []export.ProjectReference{workdir}
	fresh := []export.ProjectReference{payments}
	want := []export.ProjectReference{workdir, payments}
	assert.Equal(t, want, db.MergeRepositoryTouchEvidence(saved, fresh))
	payments.LocalAncestorRootKeys = []string{"worktree"}
	assert.Equal(t, []export.ProjectReference{workdir, payments}, db.MergeRepositoryTouchEvidence(saved, []export.ProjectReference{payments}))
}

func TestRepositoryTouchesFollowUniqueCalls(t *testing.T) {
	d := coretest.Open(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "session", Agent: "codex", Machine: "local"}))
	original := []db.Message{{SessionID: "session", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "read", InputJSON: `{"path":"file"}`, RepositoryTouches: coretest.TestTouch("app")}}}}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "session", original))
	assert.Equal(t, map[int]string{1: "app"}, coretest.SavedTouchLabels(t, d, "session"))
	moved := []db.Message{{SessionID: "session", Ordinal: 3, Role: "assistant", ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "read", InputJSON: `{"path":"file"}`}}}}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "session", moved))
	assert.Equal(t, map[int]string{3: "app"}, coretest.SavedTouchLabels(t, d, "session"))
	// Tool identity and index retain the saved touch across input changes.
	moved[0].ToolCalls[0].InputJSON = `{"path":"other"}`
	moved[0].ToolCalls[0].RepositoryTouches = nil
	require.NoError(t, d.ReplaceSessionMessages(ctx, "session", moved))
	assert.Equal(t, map[int]string{3: "app"}, coretest.SavedTouchLabels(t, d, "session"))
	t.Run("without tool ID", func(t *testing.T) {
		d := coretest.Open(t)
		ctx := t.Context()
		require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local"}))
		call := db.ToolCall{ToolName: "Read", FilePath: "/workspace/app/file", RepositoryTouches: coretest.TestTouch("app")}
		msgs := []db.Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{call}}}
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
		msgs[0].Ordinal = 2
		msgs[0].ToolCalls[0].RepositoryTouches = nil
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
		assert.Empty(t, coretest.SavedTouchLabels(t, d, "s"))
		msgs[0].ToolCalls[0].RepositoryTouches = coretest.TestTouch("app")
		msgs = append(msgs, db.Message{SessionID: "s", Ordinal: 3, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read"}}})
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
		assert.Equal(t, map[int]string{2: "app"}, coretest.SavedTouchLabels(t, d, "s"))
		msgs[0].ToolCalls[0].RepositoryTouches = nil
		msgs[0].Ordinal, msgs[1].Ordinal = 4, 5
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
		assert.Empty(t, coretest.SavedTouchLabels(t, d, "s"))
	})
	t.Run("repeated ID with moved ordinals", func(t *testing.T) {
		d := coretest.Open(t)
		require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "s", Agent: "codex", Machine: "local"}))
		msgs := []db.Message{
			{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{ToolUseID: "same", ToolName: "Read", RepositoryTouches: coretest.TestTouch("app")}}},
			{SessionID: "s", Ordinal: 2, Role: "assistant", ToolCalls: []db.ToolCall{{ToolUseID: "same", ToolName: "Read", RepositoryTouches: coretest.TestTouch("lib")}}},
		}
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), "s", msgs))
		for i := range msgs {
			msgs[i].Ordinal += 2
			msgs[i].ToolCalls[0].RepositoryTouches = nil
		}
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), "s", msgs))
		assert.Empty(t, coretest.SavedTouchLabels(t, d, "s"))
	})
	t.Run("saved identity wins", func(t *testing.T) {
		d := coretest.Open(t)
		ctx := t.Context()
		require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "s", Agent: "codex", Machine: "local"}))
		call := db.ToolCall{ToolUseID: "call", ToolName: "Read", InputJSON: `{"path":"file"}`, RepositoryTouches: coretest.TestTouch("child")}
		msgs := []db.Message{{SessionID: "s", Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{call}}}
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
		msgs[0].Content = "rewritten"
		msgs[0].ToolCalls[0].RepositoryTouches = coretest.TestTouch("parent")
		require.NoError(t, d.ReplaceSessionMessages(ctx, "s", msgs))
		assert.Equal(t, map[int]string{1: "child"}, coretest.SavedTouchLabels(t, d, "s"))
	})
}

func TestReplacementCheckoutTouchRemainsUnknown(t *testing.T) {
	old, replacement := coretest.TestTouch("original")[0], coretest.TestTouch("replacement")[0]
	old.Identity.RootKey, replacement.Identity.RootKey = "same-checkout-path", "same-checkout-path"
	merged := db.MergeRepositoryTouchEvidence([]export.ProjectReference{old}, []export.ProjectReference{replacement})
	require.Len(t, merged, 1)
	require.Equal(t, "example.com/replacement", merged[0].Identity.NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionUnknown, merged[0].Resolution)
	merged = db.MergeRepositoryTouchEvidence(merged, []export.ProjectReference{replacement})
	require.Len(t, merged, 1)
	assert.Equal(t, export.ProjectResolutionUnknown, merged[0].Resolution)
	t.Run("remote removed then replaced", func(t *testing.T) {
		local := old
		identity := *old.Identity
		identity.Kind, identity.Key, identity.NormalizedRemote = export.ProjectKindMachineRoot, "local-key", ""
		local.Identity = &identity
		merged := db.MergeRepositoryTouchEvidence([]export.ProjectReference{old}, []export.ProjectReference{local})
		require.Len(t, merged, 1)
		require.Equal(t, export.ProjectResolutionUnknown, merged[0].Resolution)
		merged = db.MergeRepositoryTouchEvidence(merged, []export.ProjectReference{replacement})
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
		merged := db.MergeRepositoryTouchEvidence([]export.ProjectReference{parent}, []export.ProjectReference{nested})
		require.Len(t, merged, 1)
		assert.Equal(t, export.ProjectResolutionUnknown, merged[0].Resolution)
	})
	t.Run("changed legacy root key", func(t *testing.T) {
		fresh := replacement
		identity := *replacement.Identity
		identity.RootKey = "corrected-checkout-path"
		fresh.Identity = &identity
		merged := db.MergeRepositoryTouchEvidence([]export.ProjectReference{old}, []export.ProjectReference{fresh})
		require.Len(t, merged, 2)
		assert.Equal(t, export.ProjectResolutionUnknown, merged[1].Resolution)
		identity.Kind, identity.Key, identity.NormalizedRemote = export.ProjectKindMachineRoot, "local-key", ""
		merged = db.MergeRepositoryTouchEvidence([]export.ProjectReference{old}, []export.ProjectReference{fresh})
		require.Len(t, merged, 2)
		assert.Equal(t, export.ProjectResolutionResolved, merged[1].Resolution)
	})
}
