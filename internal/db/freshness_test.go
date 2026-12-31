package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestRestoreSessionStalesSourceAndClearsFreshness(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()
	path := "/sessions/project/transcript.jsonl"

	coretest.InsertSessionWithSourcePath(t, d, "restored", "claude", path)
	require.NoError(t, d.SetSessionDataVersion(ctx,
		"restored", db.CurrentDataVersion(),
	))
	require.NoError(t, d.UpsertProviderStatHash(
		ctx, parser.AgentClaude, path, 42,
	))
	require.NoError(t, d.SoftDeleteSession(ctx, "restored"))

	restored, err := d.RestoreSession(ctx, "restored")
	require.NoError(t, err)
	require.EqualValues(t, 1, restored)
	assert.Less(t, d.GetSessionDataVersion(ctx, "restored"), db.CurrentDataVersion(),
		"restoring a source member must force a source reparse")
	_, present, err := d.GetProviderStatHash(
		ctx, parser.AgentClaude, path,
	)
	require.NoError(t, err)
	assert.False(t, present,
		"restoring a source member must invalidate its source digest")
}
