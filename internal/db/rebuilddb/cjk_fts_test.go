package rebuilddb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/searchdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// TestCJKFTSSurvivesCompaction pins that staged archive compaction keeps
// the optional CJK index queryable. Compaction rebuilds the archive into a
// candidate file through maintenance connections that do not load the
// tokenizer sidecar, and then swaps that candidate in, so the index surviving
// the round trip is worth holding still.
func TestCJKFTSSurvivesCompaction(t *testing.T) {
	t.Parallel()
	if !db.SimpleFTSRuntimeConfig.Available() {
		t.Skip("simple FTS5 runtime is not installed for this test process")
	}
	d := testDB(t)
	coretest.SeedSearchSession(t, d.DB, "compact-cn", "proj", [][2]string{
		{"user", "压缩之后中文索引必须继续可用。"},
	})
	require.True(t, d.HasCJKFTS(t.Context()), "CJK FTS live before compaction")

	_, err := d.Compact(t.Context(), CompactOptions{
		StagingDir: t.TempDir(),
	})
	require.NoError(t, err, "compaction must not fail on an archive with a CJK index")

	assert.True(t, d.HasCJKFTS(t.Context()), "CJK FTS still live after compaction")
	page, err := searchdb.New(d.DB).SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "中文索引",
		Mode:    "fts",
		Sources: []string{"messages"},
		Limit:   20,
	})
	require.NoError(t, err)
	require.NotEmpty(t, page.Matches, "Chinese search still returns after compaction")
	assert.Equal(t, "compact-cn", page.Matches[0].SessionID)
}
