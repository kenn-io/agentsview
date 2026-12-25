package db_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestSearchFollowsTextMatchExamples(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	dbtest.SeedTextMatch(t, d)
	dbtest.AssertTextMatch(t, d, "substring", "terms")
}

// An archive indexed before the text matching rule reindexes on open.
func TestSearchReindexesOlderArchive(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	dbtest.SeedTextMatch(t, d)
	path := d.Path()
	require.NoError(t, d.Close())
	raw, err := sql.Open("agentsview_archive_sqlite3", path)
	require.NoError(t, err)
	// Empty each index and record its earlier version, so that only a rebuild
	// finds anything.
	for _, stmt := range []string{
		`INSERT INTO messages_fts(messages_fts) VALUES('delete-all')`,
		`UPDATE stats SET value = '2' WHERE key = 'message_search_corpus_version'`,
		`INSERT INTO message_trigram_fts(message_trigram_fts) VALUES('delete-all')`,
		`DELETE FROM stats WHERE key = 'substring_index_version'`,
		`INSERT INTO session_name_trigram_fts(session_name_trigram_fts) VALUES('delete-all')`,
		`UPDATE stats SET value = '1:ready' WHERE key = 'session_name_index_ready'`,
	} {
		_, err := raw.ExecContext(t.Context(), stmt)
		require.NoError(t, err, stmt)
	}
	require.NoError(t, raw.Close())

	upgraded, err := db.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, upgraded.Close()) })
	dbtest.AssertTextMatch(t, upgraded, "substring", "terms")
}
