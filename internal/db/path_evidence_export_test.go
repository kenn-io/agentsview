package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
)

func TestUnverifiedPathKeys(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	scope, err := d.RepositoryTouchScope(ctx)
	require.NoError(t, err)
	observations := map[string]export.ProjectIdentityObservation{}
	for _, item := range []struct {
		id, path string
		exact    bool
	}{
		{"legacy", "/work/collapsed", false},
		{"verified", "/work/collapsed", true},
		{"other", "/work/other", true},
		{"clean", "/work/clean", true},
	} {
		obs := export.ProjectIdentityObservation{SessionID: item.id, Project: item.id, Machine: "local", RootPath: item.path, RepositoryPath: item.path, WorktreeRelationship: export.WorktreeMain, PathExact: item.exact, ObservedAt: time.Now()}
		s := Session{ID: item.id, Project: item.id, Machine: "local", Agent: "codex", Cwd: item.path}
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, s, obs, item.id))
		observations[item.id] = obs
	}
	// A verified cwd says nothing about the history of another repository touch.
	touch := resolveExportProjectRef(observations["other"], scope, nil)
	require.NoError(t, d.ReplaceSessionMessages(ctx, "verified", []Message{{SessionID: "verified", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{{ToolUseID: "call", ToolName: "Read", RepositoryTouches: []export.ProjectReference{touch}}}}}))
	unknown, err := unverifiedPathKeys(ctx, d.getReader(), scope, nil)
	require.NoError(t, err)
	for _, id := range []string{"legacy", "verified", "other"} {
		require.False(t, pathReferenceVerified(resolveExportProjectRef(observations[id], scope, nil), unknown), id)
	}
	require.True(t, pathReferenceVerified(resolveExportProjectRef(observations["clean"], scope, nil), unknown))
}
