package rebuilddb

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestOrphanCopyFromArchiveWithoutFrictionTables(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	srcPath := filepath.Join(dir, "old.db")
	src, err := db.Open(ctx, srcPath)
	require.NoError(t, err)
	coretest.InsertSession(t, src, "s1", "proj")
	coretest.InsertMessages(t, src, coretest.UserMsg("s1", 0, "hello"))
	require.NoError(t, src.Close())
	coretest.ExecRawSQLite(t, srcPath, "DROP TABLE friction_findings")
	coretest.ExecRawSQLite(t, srcPath, "DROP INDEX idx_sessions_friction_rules_version")
	for _, c := range []string{"friction_count", "friction_rules_version", "friction_hash"} {
		coretest.ExecRawSQLite(t, srcPath, "ALTER TABLE sessions DROP COLUMN "+c)
	}

	dstCore, err := db.Open(ctx, filepath.Join(dir, "new.db"))
	require.NoError(t, err)
	dst := New(dstCore)
	defer dst.Close()
	count, err := dst.CopyOrphanedDataFrom(t.Context(), srcPath)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	s, err := dst.GetSessionFull(ctx, "s1")
	require.NoError(t, err)
	assert.Empty(t, s.FrictionRulesVersion, "an old source leaves the session stale for backfill")
}
