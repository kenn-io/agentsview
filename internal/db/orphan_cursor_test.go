package db

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCopyOrphanedSessionAppendCursor(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")
	src := testDBAtPath(t, path, "src")
	insertSession(t, src, "session", "project")
	_, err := src.getWriter().Exec(t.Context(), `UPDATE sessions SET file_size = 123, next_ordinal = 7, last_entry_uuid = 'last', claude_linear_parse = 1 WHERE id = 'session'`)
	require.NoError(t, err)
	require.NoError(t, src.Close())
	dst := testDBAtPath(t, filepath.Join(dir, "new.db"), "dst")
	t.Cleanup(func() { dst.Close() })
	_, err = dst.CopyOrphanedDataFromExcluding(t.Context(), path, nil)
	require.NoError(t, err)
	var size, ordinal, linear int
	var uuid string
	err = dst.getReader().QueryRow(t.Context(), `SELECT file_size, next_ordinal, last_entry_uuid, claude_linear_parse FROM sessions WHERE id = 'session'`).Scan(&size, &ordinal, &uuid, &linear)
	require.NoError(t, err)
	assert.Equal(t, 123, size)
	assert.Equal(t, 7, ordinal)
	assert.Equal(t, "last", uuid)
	assert.Equal(t, 1, linear)
}
