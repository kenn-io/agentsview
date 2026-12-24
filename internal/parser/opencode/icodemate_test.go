package opencode

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseIcodemateSQLiteVirtualPath(t *testing.T) {
	t.Parallel()
	wantDBPath := filepath.Join(t.TempDir(), "icodemate.db")
	virtual := wantDBPath + "#ses_icode"
	dbPath, sessionID, ok := ParseIcodemateSQLiteVirtualPath(virtual)
	require.True(t, ok)
	assert.Equal(t, wantDBPath, dbPath)
	assert.Equal(t, "ses_icode", sessionID)

	_, _, ok = ParseIcodemateSQLiteVirtualPath(
		filepath.Join(t.TempDir(), "opencode.db") + "#ses_icode",
	)
	assert.False(t, ok)
}
