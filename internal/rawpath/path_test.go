package rawpath

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The planner reuses the claim maps after a rejection, so a rejected claim must
// not leave partial state behind.
func TestClaimEntryRejectionLeavesClaimsUnchanged(t *testing.T) {
	t.Parallel()

	files, dirs := map[string]string{}, map[string]string{}
	require.NoError(t, ClaimEntry("Logs", files, dirs))
	wantFiles, wantDirs := map[string]string{"logs": "Logs"}, map[string]string{}
	require.Equal(t, wantFiles, files)
	require.Equal(t, wantDirs, dirs)

	// A rejected claim under an existing file must not record its own key or
	// any directory between it and the conflicting ancestor.
	require.Error(t, ClaimEntry("LOGS/deep/er/session.jsonl", files, dirs))
	assert.Equal(t, wantFiles, files)
	assert.Equal(t, wantDirs, dirs)
}
