package analyticsdb_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestTrendsSQLiteRestoreAndResync(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	path := filepath.Join(t.TempDir(), "archive.db")
	open := func() *archivedb.DB {
		d, err := archivedb.Wrap(db.Open(t.Context(), path))
		require.NoError(t, err)
		return d
	}
	seeded := open()
	dbtest.SeedTrendsWindow(t, seeded)
	require.NoError(t, seeded.Close())
	backup, err := os.ReadFile(path)
	require.NoError(t, err)
	terms, err := analyticsdb.ParseTrendTerms([]string{"fallback"})
	require.NoError(t, err)
	filter := db.AnalyticsFilter{From: "2025-03-10", To: "2025-03-10", Timezone: "UTC"}
	// An append after restoring reuses the transcript revision the lost append had.
	write := func(content string) string {
		d := open()
		message := db.Message{SessionID: "trends-window-fallback", Ordinal: 1, Role: "user", Content: content, ContentLength: len(content)}
		require.NoError(t, d.InsertMessages(t.Context(), []db.Message{message}))
		revision, err := d.TranscriptRevision(t.Context(), message.SessionID)
		require.NoError(t, err)
		require.NoError(t, d.Close())
		return revision
	}
	read := func() int {
		d := open()
		got, err := d.GetTrendsTerms(t.Context(), filter, terms, "day")
		require.NoError(t, err)
		require.NoError(t, d.Close())
		return got.Series[0].Total
	}
	firstRevision := write("fallback fallback")
	require.Equal(t, 3, read())
	require.NoError(t, os.WriteFile(path, backup, 0o600))
	require.Equal(t, firstRevision, write("orange"))
	require.Equal(t, 1, read())
}
