package dbtest_test

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/search/textmatch/textmatchtest"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func seedTextMatch(t *testing.T, d *db.DB, id, name, content string) {
	t.Helper()
	dbtest.SeedSession(t, d, id, id, func(s *db.Session) {
		s.SessionName = &name
		s.UserMessageCount = 2
	})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{{
		SessionID: id, Role: "user", Content: content,
	}}))
}

func searchSnippets(t *testing.T, d *db.DB, project, query string) []string {
	t.Helper()
	page, err := d.Search(t.Context(), db.SearchFilter{Query: query, Project: project, Limit: 5})
	require.NoError(t, err)
	var snippets []string
	for _, r := range page.Results {
		snippets = append(snippets, r.Snippet)
	}
	return snippets
}

func TestSearchSessionNamesFollowTextMatchExamples(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	for i, e := range textmatchtest.Examples() {
		id := fmt.Sprintf("tm-%d", i)
		seedTextMatch(t, d, id, e.Text, "filler")
		want := 0
		if e.Match {
			want = 1
		}
		assert.Len(t, searchSnippets(t, d, id, e.Query), want, "%+q in %+q", e.Query, e.Text)
	}
}

// Marks come from the text as stored, where a folded token position would point
// at another word.
func TestSearchSnippetMarksOriginalText(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	seedTextMatch(t, d, "s", "example", "go\u0332od target")
	assert.Equal(t, []string{"go\u0332od <mark>target</mark>"}, searchSnippets(t, d, "s", "target"))
}

// An archive indexed before the rule reindexes on open.
func TestSearchReindexesOlderArchive(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	seedTextMatch(t, d, "text", "example", "ask Müller today")
	seedTextMatch(t, d, "name", "Müller", "filler")
	path := d.Path()
	require.NoError(t, d.Close())
	raw, err := sql.Open("agentsview_archive_sqlite3", path)
	require.NoError(t, err)
	// Empty each index and record its earlier version, so that only a rebuild
	// finds anything.
	for _, stmt := range []string{
		`INSERT INTO messages_fts(messages_fts) VALUES('delete-all')`,
		`UPDATE stats SET value = '2' WHERE key = 'message_search_corpus_version'`,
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
	assert.Equal(t, []string{"ask <mark>Müller</mark> today"}, searchSnippets(t, upgraded, "text", "muller"))
	assert.Len(t, searchSnippets(t, upgraded, "name", "muller"), 1)
}
