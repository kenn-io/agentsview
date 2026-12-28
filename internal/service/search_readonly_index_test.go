package service_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

// A read-only open cannot rebuild the word indexes of an archive written before
// they held folded text, so queries must still match the text they do hold.
func TestSearchReadOnlyUnfoldedWordIndexes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := dbtest.OpenTestDBAt(t, path)
	if !d.HasFTS(ctx) {
		t.Skip("no FTS support")
	}
	dbtest.SeedSession(t, d, "s", "proj", func(s *db.Session) { s.UserMessageCount = 2 })
	dbtest.SeedMessages(t, d, db.Message{SessionID: "s", Role: "user", Content: "Die Straße ist lang"})
	// 'rebuild' indexes the text as stored, as earlier versions did.
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO messages_fts(messages_fts) VALUES('rebuild');
			UPDATE stats SET value = '2' WHERE key = 'message_search_corpus_version';`)
		return err
	}))
	require.NoError(t, d.Close())
	ro, err := archivedb.Wrap(db.OpenReadOnly(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ro.Close()) })

	t.Run("search", func(t *testing.T) {
		t.Parallel()
		page, err := ro.Search(t.Context(), db.SearchFilter{Query: "Straße"})
		require.NoError(t, err)
		assert.Len(t, page.Results, 1)
	})
	for _, tc := range []struct{ name, mode, pattern string }{
		{"content word", "fts", "Straße"},
		{"content words", "substring", "missing Straße"},
		{"content expression", "fts", `"Straße" NOT absent`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			page, err := ro.SearchContent(t.Context(), db.ContentSearchFilter{
				Pattern: tc.pattern, Mode: tc.mode, Sources: []string{"messages"}, Limit: 10,
			})
			require.NoError(t, err)
			assert.Len(t, page.Matches, 1)
		})
	}
}

// A read-only backend has no local archive to ask about a pending rebuild.
func TestSearchReadOnlyBackendWithoutWordIndex(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	require.NoError(t, d.DropFTS(t.Context()))

	result, err := service.NewReadOnlyBackend(d).Search(t.Context(), service.SearchRequest{Query: "word"})

	require.ErrorIs(t, err, service.ErrSearchUnavailable)
	assert.Nil(t, result)
}
