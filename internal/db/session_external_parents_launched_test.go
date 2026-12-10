package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSaveLaunchedRunsSkip(t *testing.T) {
	d := testDB(t)
	for _, id := range []string{"claude:p", "claude:a", "claude:b"} {
		insertSession(t, d, id, "project")
	}
	moved, err := d.SaveLaunchedRuns(t.Context(), "claude:p", []string{"claude:a", "claude:b"},
		func(id string) bool { return id == "claude:a" })
	require.NoError(t, err)
	assert.True(t, moved)
	_, err = d.GetSessionExternalParent(t.Context(), "claude:a")
	require.Error(t, err, "a skipped run stays unlinked")
	link, err := d.GetSessionExternalParent(t.Context(), "claude:b")
	require.NoError(t, err)
	assert.Equal(t, "claude:p", link.ParentSessionID)
}
