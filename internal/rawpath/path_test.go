package rawpath

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The planner reuses the claim after a rejection, so a rejected claim must not
// leave partial state behind.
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

// ValidateRootAlias carries the error text NormalizeRootAliases puts on the
// wire, so each rejection keeps its own message.
func TestValidateRootAlias(t *testing.T) {
	t.Parallel()

	for _, alias := range []string{"/sessions", `C:\sessions`, "c:/sessions"} {
		require.NoError(t, ValidateRootAlias(alias, DefaultMaxBytes), alias)
	}
	for _, tc := range []struct{ alias, want string }{
		{"/odd\nlink", "invalid manifest root alias"},
		{"", "invalid manifest root alias"},
		{"sessions", "manifest root alias must be absolute"},
		{`C:\sessions\..\archive`, "manifest root alias is not normalized"},
	} {
		assert.EqualError(t, ValidateRootAlias(tc.alias, DefaultMaxBytes), tc.want, tc.alias)
	}
}
