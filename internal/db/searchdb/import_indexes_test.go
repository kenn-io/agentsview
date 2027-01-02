package searchdb

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestImportIndexesReturnAfterFirstImport(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*testing.T, *Searcher) *Searcher{
		"finished": func(t *testing.T, d *Searcher) *Searcher {
			t.Helper()
			require.NoError(t, d.ResumeImportIndexes(t.Context()))
			return d
		},
		"killed": func(t *testing.T, d *Searcher) *Searcher {
			t.Helper()
			require.NoError(t, d.Close())
			return New(coretest.OpenDaemonArchive(t, d.Path()))
		},
		"writer closed at the end": func(t *testing.T, d *Searcher) *Searcher {
			t.Helper()
			require.NoError(t, d.CloseWriter())
			require.ErrorIs(t, d.ResumeImportIndexes(t.Context()), db.ErrWriterClosed)
			require.NoError(t, d.ReopenWriter())
			return d
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d := coretest.OpenDaemonArchive(t, filepath.Join(t.TempDir(), "archive.db"))
			require.NoError(t, d.RepairMessageFTS(ctx))
			before := coretest.ArchiveSchema(t, d)

			require.NoError(t, d.SuspendImportIndexes(ctx))
			coretest.SeedSearchSession(t, d, "s", "project", [][2]string{{"user", "find the needleword"}})
			require.False(t, d.HasSubstringIndex(ctx, d.Reader()))
			filter := db.ContentSearchFilter{Pattern: "eedlewor", Sources: []string{"messages"}, Limit: 10}
			assert.Len(t, substringHits(t, New(d), filter), 1, "search scans while the index is missing")

			d = end(t, New(d)).DB
			require.True(t, d.SearchRepairPending())
			require.NoError(t, d.RepairMessageFTS(ctx))
			assert.Equal(t, before, coretest.ArchiveSchema(t, d))
			coretest.RequireSubstringIndexMatchesMessages(t, d)
			assert.Len(t, substringHits(t, New(d), filter), 1)
			assert.Equal(t, db.DefaultWALAutocheckpoint, coretest.WriterPragma(t, d, "wal_autocheckpoint"))
			assert.Equal(t, db.SQLiteCacheSizeKiB, coretest.WriterPragma(t, d, "cache_size"))
		})
	}
}
