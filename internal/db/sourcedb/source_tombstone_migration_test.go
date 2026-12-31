package sourcedb

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSessionPushEnumerationKeepsSourceStateLocal(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	path := filepath.Join(t.TempDir(), "session.jsonl")
	coretest.InsertSessionWithSourcePath(t, d.DB, "session", "claude", path)
	coretest.BaselineSessionSource(t, d, coretest.DefaultMachine, "claude", path)
	changed, err := d.MarkSessionSourceMissing(
		t.Context(), coretest.DefaultMachine, "claude", "session", path,
	)
	require.NoError(t, err)
	require.True(t, changed)

	full, err := d.GetSessionFull(t.Context(), "session")
	require.NoError(t, err)
	require.NotNil(t, full)
	require.NotNil(t, full.SourceMissingAt)
	assert.Nil(t, full.DeletionCause)

	sessions, err := d.ListSessionsModifiedBetween(
		t.Context(), "", "", nil, nil,
	)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	require.NotNil(t, sessions[0].SourceMissingAt)
	assert.Nil(t, sessions[0].DeletionCause)
}
