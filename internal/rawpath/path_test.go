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

func TestValidatePortablePaths(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{
		"sessions/a<b.jsonl", "sessions/a>b.jsonl", `sessions/a"b.jsonl`,
		"sessions/a|b.jsonl", "sessions/a?b.jsonl", "sessions/a*b.jsonl",
		"sessions/CON .jsonl", "sessions/nul   .txt", "com1 .d/session.jsonl", "LPT9  .log",
		"sessions/COM¹.log", "sessions/a\u0085b", "sessions//file", "sessions/../file",
	} {
		require.ErrorIs(t, Validate(bad, DefaultMaxBytes), ErrInvalid, bad)
	}
	for _, good := range []string{"sessions/my file .jsonl", "sessions/console.jsonl", "sessions/com10.jsonl"} {
		require.NoError(t, Validate(good, DefaultMaxBytes), good)
	}
}
