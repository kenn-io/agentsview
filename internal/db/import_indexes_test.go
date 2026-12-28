package db

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
)

func openDaemonArchive(t *testing.T, path string) *DB {
	t.Helper()
	d, err := OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func archiveSchema(t *testing.T, d *DB) map[string]string {
	t.Helper()
	rows, err := d.getReader().Query(t.Context(),
		`SELECT type || ' ' || name, COALESCE(sql, '') FROM sqlite_master`)
	require.NoError(t, err)
	defer rows.Close()
	schema := map[string]string{}
	for rows.Next() {
		var name, sql string
		require.NoError(t, rows.Scan(&name, &sql))
		schema[name] = strings.NewReplacer(`"`, "", "'", "").Replace(sql) // A rename changes the quotes.
	}
	require.NoError(t, rows.Err())
	return schema
}

func TestImportIndexesReturnAfterFirstImport(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*testing.T, *DB) *DB{
		"finished": func(t *testing.T, d *DB) *DB {
			t.Helper()
			require.NoError(t, d.ResumeImportIndexes(t.Context()))
			return d
		},
		"killed": func(t *testing.T, d *DB) *DB {
			t.Helper()
			require.NoError(t, d.Close())
			return openDaemonArchive(t, d.path)
		},
		"writer closed at the end": func(t *testing.T, d *DB) *DB {
			t.Helper()
			require.NoError(t, d.CloseWriter())
			require.ErrorIs(t, d.ResumeImportIndexes(t.Context()), ErrWriterClosed)
			require.NoError(t, d.ReopenWriter())
			return d
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d := openDaemonArchive(t, filepath.Join(t.TempDir(), "archive.db"))
			require.NoError(t, d.RepairMessageFTS(ctx))
			before := archiveSchema(t, d)

			require.NoError(t, d.SuspendImportIndexes(ctx))
			seedSearchSession(t, d, "s", "project", [][2]string{{"user", "find the needleword"}})
			require.False(t, d.hasSubstringIndex(ctx, d.getReader()))
			filter := ContentSearchFilter{Pattern: "eedlewor", Sources: []string{"messages"}, Limit: 10}
			assert.Len(t, substringHits(t, d, filter), 1, "search scans while the index is missing")

			d = end(t, d)
			require.True(t, d.SearchRepairPending())
			require.NoError(t, d.RepairMessageFTS(ctx))
			assert.Equal(t, before, archiveSchema(t, d))
			requireSubstringIndexMatchesMessages(t, d)
			assert.Len(t, substringHits(t, d, filter), 1)
			assert.Equal(t, defaultWALAutocheckpoint, writerPragma(t, d, "wal_autocheckpoint"))
			assert.Equal(t, sqliteCacheSizeKiB, writerPragma(t, d, "cache_size"))
		})
	}
}

func TestFirstImportKeepsMessageIndexOfExistingArchive(t *testing.T) {
	t.Parallel()
	d := openDaemonArchive(t, filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, d.RepairMessageFTS(t.Context()))
	seedSearchSession(t, d, "s", "project", [][2]string{{"user", "find the needleword"}})
	require.NoError(t, d.SuspendImportIndexes(t.Context()))
	assert.True(t, d.hasSubstringIndex(t.Context(), d.getReader()))
	require.NoError(t, d.ResumeImportIndexes(t.Context()))
	require.NoError(t, d.RepairMessageFTS(t.Context()))
	requireSubstringIndexMatchesMessages(t, d)
}

// requireSubstringIndexMatchesMessages compares every index entry with the
// stored text, in both directions.
func requireSubstringIndexMatchesMessages(t *testing.T, d *DB) {
	t.Helper()
	for _, table := range []string{"message_trigram_fts", "thinking_trigram_fts"} {
		_, err := d.getWriter().Exec(t.Context(),
			fmt.Sprintf("INSERT INTO %[1]s(%[1]s, rank) VALUES('integrity-check', 1)", table))
		require.NoError(t, err, table)
	}
}

func TestSubstringIndexBuildSurvivesChangesBetweenBatches(t *testing.T) {
	t.Cleanup(SetToolSubstringBatchRowsForTest(40))
	const rows = 3 * 40
	for name, reopen := range map[string]bool{"one run": false, "stopped after the first batch": true} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "archive.db")
			d := openDaemonArchive(t, path)
			require.NoError(t, d.RepairMessageFTS(ctx))
			require.NoError(t, d.SuspendImportIndexes(ctx))
			insertSession(t, d, "s", "project")
			exec := func(d *DB, query string, args ...any) {
				_, err := d.getWriter().Exec(ctx, query, args...)
				require.NoError(t, err, query)
			}
			const insert = `INSERT INTO messages(id, session_id, ordinal, role, content, thinking_text, content_length)
				VALUES(?1, 's', ?1, 'assistant', 'content ' || hex(?1 * 7919), CASE ?1 % 3 WHEN 0 THEN 'thought ' || ?1 ELSE '' END, 20)`
			for id := range rows {
				exec(d, insert, id+1)
			}
			// Each change touches one message that is indexed and one that is not.
			change := func(d *DB, batch int) {
				done, waiting := batch*5+3, rows-batch*5
				exec(d, `UPDATE messages SET content='changed needle', thinking_text='new thought' WHERE id IN (?, ?)`, done, waiting)
				exec(d, `UPDATE messages SET dialogue_text='shown text' WHERE id IN (?, ?)`, done+1, waiting-1)
				exec(d, `DELETE FROM messages WHERE id IN (?, ?)`, done+2, waiting-2)
				exec(d, insert, done+2) // SQLite can reuse the ID of a deleted message.
				exec(d, insert, rows+batch)
			}
			require.NoError(t, d.ResumeImportIndexes(ctx))
			if reopen {
				done, err := buildSubstringIndexBatch(ctx, d.getWriter())
				require.NoError(t, err)
				require.False(t, done)
				change(d, 1)
				require.NoError(t, d.Close())
				d = openDaemonArchive(t, path)
				require.True(t, d.SearchRepairPending())
			}
			batches := 1
			d.SetRepairBatchHookForTest(func() {
				if !d.searchIndexRepairPending.Load() {
					return
				}
				assert.False(t, d.hasSubstringIndex(ctx, d.getReader()), "an unfinished index must stay hidden")
				if batches++; batches <= 3 {
					change(d, batches)
				}
			})
			require.NoError(t, d.RepairMessageFTS(ctx))
			assert.GreaterOrEqual(t, batches, 4)
			requireSubstringIndexMatchesMessages(t, d)
			for object := range archiveSchema(t, d) {
				assert.NotContains(t, object, "trigram_build")
			}
			exec(d, `DELETE FROM sessions WHERE id = 's'`)
			requireSubstringIndexMatchesMessages(t, d)
		})
	}
}

func TestOpenRemovesBuildBesideCompleteIndex(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := openDaemonArchive(t, path)
	require.NoError(t, d.RepairMessageFTS(t.Context()))
	want := archiveSchema(t, d)
	for _, stmt := range []string{"INSERT INTO stats(key, value) VALUES('" + substringBuildCursorKey + "', 0)", substringBuildSchema} {
		_, err := d.getWriter().Exec(t.Context(), stmt)
		require.NoError(t, err)
	}
	require.NoError(t, d.Close())
	d = openDaemonArchive(t, path)
	assert.Equal(t, want, archiveSchema(t, d))
}
