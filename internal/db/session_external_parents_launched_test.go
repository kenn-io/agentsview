package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSaveLaunchedRunsSkip(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	for _, id := range []string{"claude:p", "claude:a", "claude:b", "claude:c", "claude:other"} {
		coretest.InsertSession(t, d, id, "project")
	}
	_, err := d.SetSessionExternalParent(t.Context(), "claude:c", "claude:other")
	require.NoError(t, err)
	moved, err := d.SaveLaunchedRuns(t.Context(), "claude:p", []string{"claude:a", "claude:b", "claude:c"},
		func(id string) bool { return id == "claude:a" })
	require.NoError(t, err)
	assert.True(t, moved)
	_, err = d.GetSessionExternalParent(t.Context(), "claude:a")
	require.Error(t, err, "a skipped run stays unlinked")
	link, err := d.GetSessionExternalParent(t.Context(), "claude:b")
	require.NoError(t, err)
	assert.Equal(t, "claude:p", link.ParentSessionID)
	kept, err := d.GetSessionExternalParent(t.Context(), "claude:c")
	require.NoError(t, err)
	assert.Equal(t, "claude:other", kept.ParentSessionID, "a stored link is kept")
}
