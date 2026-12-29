package rebuilddb

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// TestBackfillFixesOrphanCopyClassificationGap reproduces
// the production bug where ResyncAll's orphan-copied rows kept
// stale is_automated values forever. The sequence:
//
//  1. Old DB has a single-turn roborev session marked
//     is_automated=0 (e.g. it predates a classifier change, or
//     was synced from a remote with a stale binary).
//  2. ResyncAll opens an empty temp DB. Its at-Open backfill
//     runs on zero rows and stamps the *current* classifier
//     hash, so future Opens skip backfill.
//  3. CopyOrphanedDataFrom imports the orphan row verbatim,
//     including is_automated=0.
//  4. The stamped hash still matches. A regular backfill must
//     nevertheless audit rows and repair the imported flag.
//
// This guards against treating the classifier hash as a complete
// integrity marker.
func TestBackfillFixesOrphanCopyClassificationGap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// 1. Old DB with a misclassified single-turn roborev session.
	srcPath := filepath.Join(dir, "old.db")
	srcDB, err := db.Open(t.Context(), srcPath)
	require.NoError(t, err, "Open src")
	coretest.InsertSession(t, srcDB, "stale-orphan", "proj", func(s *db.Session) {
		fm := "You are a code reviewer. Review the code."
		s.FirstMessage = &fm
		s.MessageCount = 3
		s.UserMessageCount = 1
	})
	_, err = srcDB.Writer().Exec(t.Context(),
		"UPDATE sessions SET is_automated = 0 WHERE id = 'stale-orphan'",
	)
	require.NoError(t, err, "force orphan to is_automated=0")
	srcDB.Close()

	// 2. Fresh dst DB (Open's at-Open backfill ran on an empty
	// table and stamped the current classifier hash).
	dstPath := filepath.Join(dir, "new.db")
	dstDBCore, err := db.Open(t.Context(), dstPath)
	require.NoError(t, err, "Open dst")
	dstDB := New(dstDBCore)
	defer dstDB.Close()

	// 3. Copy orphan rows (mirrors ResyncAll line ~954).
	count, err := dstDB.CopyOrphanedDataFrom(t.Context(), srcPath)
	require.NoError(t, err, "CopyOrphanedDataFrom")
	require.Equal(t, 1, count, "expected 1 orphan")

	ctx := t.Context()
	got, err := dstDB.GetSession(ctx, "stale-orphan")
	require.NoError(t, err, "get orphan after copy")
	require.False(t, got.IsAutomated,
		"precondition: orphan row should carry stale is_automated=0")

	// 4. A regular backfill must still repair the row even
	// though the stored classifier hash already matches.
	dstDB.Mu.Lock()
	err = dstDB.BackfillIsAutomatedLocked(ctx, dstDB.Writer())
	dstDB.Mu.Unlock()
	require.NoError(t, err, "backfill")
	got, err = dstDB.GetSession(ctx, "stale-orphan")
	require.NoError(t, err, "get orphan after backfill")
	assert.True(t, got.IsAutomated,
		"backfill must reclassify orphan-copied rows so they don't keep stale is_automated values")
}
