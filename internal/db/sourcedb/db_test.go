package sourcedb

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSessionFileInfo(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "s1", "p", func(s *db.Session) {
		s.FileSize = new(int64(1024))
		s.FileMtime = new(int64(1700000000))
		s.FileHash = new("abc123def456")
	})

	gotSize, gotMtime, ok := d.GetSessionFileInfo(t.Context(), "s1")
	require.True(t, ok, "expected ok")
	assert.Equal(t, int64(1024), gotSize, "got size=")
	assert.Equal(t, int64(1700000000), gotMtime, "got mtime=")

	_, _, ok = d.GetSessionFileInfo(t.Context(), "nonexistent")
	assert.False(t, ok, "expected !ok for nonexistent")
}

func TestSoftDeleteKeepsSourceMissingStateIndependent(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	paths := map[string]string{
		"single": filepath.Join(t.TempDir(), "single.jsonl"),
		"batch":  filepath.Join(t.TempDir(), "batch.jsonl"),
	}
	for id, path := range paths {
		coretest.InsertSession(t, d.DB, id, "proj", func(s *db.Session) {
			s.Agent = "claude"
			s.FilePath = &path
		})
		coretest.BaselineSessionSource(t, d, coretest.DefaultMachine, "claude", path)
		changed, err := d.MarkSessionSourceMissing(
			ctx, coretest.DefaultMachine, "claude", id, path,
		)
		require.NoError(t, err)
		require.True(t, changed)
	}

	require.NoError(t, d.SoftDeleteSession(ctx, "single"))
	count, err := d.SoftDeleteSessions(ctx, []string{"batch"})
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	for id := range paths {
		full, err := d.GetSessionFull(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, full)
		assert.NotNil(t, full.SourceMissingAt)
		assert.Nil(t, full.DeletionCause)
		assert.True(t, d.IsSessionTrashed(ctx, id))
	}
}
