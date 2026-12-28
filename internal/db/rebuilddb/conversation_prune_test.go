package rebuilddb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestCompactPrunesConversationTombstones(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedConversationTombstones(t, d.DB)
	_, removed := coretest.ConversationTombstoneCounts(t, d.DB)
	require.Positive(t, removed)

	_, err := d.Compact(t.Context(), CompactOptions{StagingDir: t.TempDir()})
	require.NoError(t, err)

	live, removed := coretest.ConversationTombstoneCounts(t, d.DB)
	assert.Equal(t, 2, live)
	assert.Zero(t, removed)
}

func TestConversationChurnScanExcludedFromRebuild(t *testing.T) {
	t.Parallel()
	source := testDB(t)
	seedConversationTombstones(t, source.DB)
	_, err := conversationdb.New(source.DB).PruneChurnedConversationTombstones(t.Context())
	require.NoError(t, err)
	rebuilt := testDB(t)
	require.NoError(t, rebuilt.CopySessionMetadataFrom(t.Context(), source.Path()))
	var count int
	require.NoError(t, rebuilt.Reader().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM archive_metadata WHERE key = ?`, conversationdb.ConversationChurnScanKey).Scan(&count))
	assert.Zero(t, count)
}
