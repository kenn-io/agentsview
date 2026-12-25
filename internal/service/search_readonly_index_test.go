package service_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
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
	for _, e := range []db.RecallEntry{
		{ID: "folded", Title: "Die Straße", Body: "saved detail"},
		{ID: "plain", Title: "A needle", Body: "saved detail"},
		{
			ID: "quoted", Title: "An ordinary note", Body: "saved detail",
			Evidence: []db.RecallEvidence{{SessionID: "s", Snippet: "Die Straße ist lang"}},
		},
		{
			ID: "cited", Title: "Another note", Body: "saved detail",
			Evidence: []db.RecallEvidence{{SessionID: "s", Snippet: "A needle"}},
		},
	} {
		e.Type, e.Scope, e.Status, e.SourceSessionID = "fact", "project", "accepted", "s"
		_, err := d.InsertRecallEntry(ctx, e)
		require.NoError(t, err)
	}
	// 'rebuild' indexes the text as stored, as earlier versions did.
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO messages_fts(messages_fts) VALUES('rebuild');
			INSERT INTO recall_entries_fts(recall_entries_fts) VALUES('rebuild');
			INSERT INTO recall_evidence_fts(recall_evidence_fts) VALUES('rebuild');
			UPDATE stats SET value = '2' WHERE key = 'message_search_corpus_version';
			DELETE FROM stats WHERE key = 'recall_fts_version';`)
		return err
	}))
	require.NoError(t, d.Close())
	ro, err := db.OpenReadOnly(ctx, path)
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
		{"content words", "substring", "lang Straße"},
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
	t.Run("recall", func(t *testing.T) {
		t.Parallel()
		// "needle" hits each recall index, so an empty result cannot be
		// what sends the other term to the full-text scan.
		entries, err := ro.ListRecallEntryTextCandidates(t.Context(), db.RecallQuery{Text: "Straße needle"})
		require.NoError(t, err)
		var ids []string
		for _, e := range entries {
			ids = append(ids, e.ID)
		}
		assert.Subset(t, ids, []string{"folded", "plain", "quoted", "cited"})
	})
}
