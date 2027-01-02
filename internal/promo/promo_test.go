package promo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/testutil"
)

func TestClaimSucceedsOncePerDataDir(t *testing.T) {
	testutil.IsolateUserConfigDir(t)
	dir := t.TempDir()
	assert.True(t, Claim(dir))
	assert.False(t, Claim(dir))
	assert.True(t, Claim(t.TempDir()), "another install has its own flag")
}

func TestClaimFailsWhenFlagCannotBeWritten(t *testing.T) {
	testutil.IsolateUserConfigDir(t)
	assert.False(t, Claim(filepath.Join(t.TempDir(), "missing")))
}

func TestClaimSkipsWhenKennDesktopIsInstalled(t *testing.T) {
	profile := filepath.Join(testutil.IsolateUserConfigDir(t), "Kenn")
	require.NoError(t, os.MkdirAll(profile, 0o700))
	dir := t.TempDir()
	assert.False(t, Claim(dir))
	require.NoError(t, os.Remove(profile))
	assert.True(t, Claim(dir), "the skipped notice stays unseen")
}
