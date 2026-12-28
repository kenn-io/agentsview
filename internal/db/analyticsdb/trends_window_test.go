package analyticsdb_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"

	"go.kenn.io/agentsview/internal/dbtest"
)

func TestTrendsPartsSkipUnchangedWindowMiss(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("CACHE_DIRECTORY", cache)
	d := dbtest.OpenTestDB(t)
	dbtest.SeedTrendsWindow(t, d)
	terms, err := analyticsdb.ParseTrendTerms([]string{"fallback"})
	require.NoError(t, err)
	filter := db.AnalyticsFilter{From: "2025-03-10", To: "2025-03-10", Timezone: "UTC"}
	first, err := d.GetTrendsTerms(t.Context(), filter, terms, "day")
	require.NoError(t, err)
	require.Equal(t, 1, first.Series[0].Total)
	files, err := filepath.Glob(filepath.Join(cache, "sqlite-trends", "*", "*.gob"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	file, err := os.Open(files[0])
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })
	before, err := file.Stat()
	require.NoError(t, err)
	second, err := d.GetTrendsTerms(t.Context(), filter, terms, "week")
	require.NoError(t, err)
	require.Equal(t, 1, second.Series[0].Total)
	after, err := os.Stat(files[0])
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "an unchanged out-of-window session must not rewrite the parts file")
}
