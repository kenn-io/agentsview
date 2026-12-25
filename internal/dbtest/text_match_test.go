package dbtest_test

import (
	"database/sql"
	"fmt"
	"strings"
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
	seedTextMatch(t, d, "text", "example", "die Straße ist lang")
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
	// Search reads every session when the title index is missing, so check the
	// index itself.
	raw, err = sql.Open("agentsview_archive_sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	var titles int
	require.NoError(t, raw.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM session_name_trigram_fts WHERE session_name_trigram_fts MATCH '"mul" AND "lle" AND "ler"'`,
	).Scan(&titles))
	assert.Equal(t, 1, titles)
	assert.Equal(t, []string{"die <mark>Straße</mark> ist lang"}, searchSnippets(t, upgraded, "text", "strasse"))
	assert.Len(t, searchSnippets(t, upgraded, "name", "muller"), 1)
}

// A snippet marks the words the index matched, not a longer word that happens
// to start with the query.
func TestSearchSnippetMarksIndexedWords(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	filler := strings.Repeat("filler ", 200)
	for _, tc := range []struct {
		id, body, query, want, reject string
	}{
		{
			"first", "fileserver " + filler + "read the file", "files",
			"<mark>file</mark>", "<mark>files</mark>erver",
		},
		{
			"forms", "file and files", "files",
			"<mark>file</mark> and <mark>files</mark>", "",
		},
		{
			"phrase", "read fileserver " + filler + "read the file", "read files",
			"<mark>file</mark>", "<mark>files</mark>erver",
		},
		{
			"accented", "Müllerstraße " + filler + "ask Müller", "mullers",
			"<mark>Müller</mark>", "<mark>Müllers</mark>",
		},
	} {
		seedTextMatch(t, d, tc.id, tc.id, tc.body)
		snippets := searchSnippets(t, d, tc.id, tc.query)
		require.Len(t, snippets, 1, tc.id)
		assert.Contains(t, snippets[0], tc.want, tc.id)
		if tc.reject != "" {
			assert.NotContains(t, snippets[0], tc.reject, tc.id)
		}
	}
}

// A project name matches like a session name, including for sessions the title
// index doesn't list.
func TestSearchMatchesProjectNames(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	seedTextMatch(t, d, "other", "example", "filler")
	name := "example"
	dbtest.SeedSession(t, d, "s", "Müller_GmbH", func(s *db.Session) {
		s.SessionName = &name
		s.UserMessageCount = 2
	})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "s", []db.Message{{
		SessionID: "s", Role: "user", Content: "filler",
	}}))
	for _, f := range []db.SearchFilter{
		{Query: "muller"},
		{Query: "muller", Sort: "recency"},
		{Query: "muller", Project: "Müller_GmbH"},
	} {
		page, err := d.Search(t.Context(), f)
		require.NoError(t, err)
		require.Len(t, page.Results, 1, "%+v", f)
		assert.Equal(t, "s", page.Results[0].SessionID)
		assert.Equal(t, -1, page.Results[0].Ordinal)
	}
}
