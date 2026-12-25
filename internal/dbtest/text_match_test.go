package dbtest_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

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

func requireWordIndex(t *testing.T, d *db.DB) {
	t.Helper()
	if !d.HasFTS(t.Context()) {
		t.Skip("no FTS support")
	}
}

// noVectorHits is a vector index that matches nothing, which leaves hybrid
// search its keyword leg.
type noVectorHits struct{}

func (noVectorHits) PrepareSemanticSearch(context.Context, string) (db.VectorSearchPage, int, error) {
	return func(context.Context, int) ([]db.VectorHit, bool, error) { return nil, true, nil }, 0, nil
}

func (noVectorHits) ResolveMessageUnits(_ context.Context, refs []db.MessageRef) ([]db.UnitRef, error) {
	return make([]db.UnitRef, len(refs)), nil
}

// A snippet shows the passage that best matches the query and marks the words
// the index matched there, including other forms of a typed word.
func TestSearchSnippetPassage(t *testing.T) {
	t.Parallel()
	filler := strings.Repeat("unrelated padding ", 110)
	for _, tc := range []struct{ name, query, content, contains string }{
		{"stem of a longer query", "connected", filler + "the connection dropped", "the <mark>connection</mark> dropped"},
		{"stem of an adverb", "generously", filler + "a generous offer", "a <mark>generous</mark> offer"},
		{"stem beside accents", "organization", filler + "Müller can organize it", "can <mark>organize</mark> it"},
		{"word inside a longer word", "generous", "ungenerous " + filler + "give generously", "give <mark>generously</mark>"},
		{"full phrase", "dinner menu", "lunch menu " + filler + "the dinner menu", "<mark>dinner</mark> <mark>menu</mark>"},
		{"most terms", "dinner menu", "lunch menu " + filler + "menu for dinner", "<mark>menu</mark> for <mark>dinner</mark>"},
		{"phrase join", `"dinner" + "menu"`, filler + "the dinner menu", "<mark>dinner menu</mark>"},
		{"column filter", `"dinner" AND CONTENT : menu`, filler + "the dinner menu", "<mark>dinner</mark> <mark>menu</mark>"},
		{"most stemmed terms", "connected dropping", "a connection " + filler + "it dropped the connection", "<mark>dropped</mark> the <mark>connection</mark>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := dbtest.OpenTestDB(t)
			requireWordIndex(t, d)
			dbtest.SeedSession(t, d, "passage", "project")
			dbtest.SeedMessages(t, d, dbtest.UserMsg("passage", 0, tc.content))
			page, err := d.Search(t.Context(), db.SearchFilter{Query: tc.query, Limit: 1})
			require.NoError(t, err)
			require.Len(t, page.Results, 1)
			assert.Contains(t, page.Results[0].Snippet, tc.contains)
			assert.LessOrEqual(t, len(page.Results[0].Snippet), 512)
		})
	}
}

// A stem-only preview centers on the matched word, even where folding joins
// words that the stored text splits.
func TestSearchContentStemSnippetAfterFoldedText(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	requireWordIndex(t, d)
	body := strings.Repeat("go\u0332od ", 80) + strings.Repeat("unrelated padding ", 40) +
		"we are organizing schedules " + strings.Repeat("trailing text ", 60)
	dbtest.SeedSession(t, d, "stem", "project", func(s *db.Session) { s.UserMessageCount = 2 })
	dbtest.SeedMessages(t, d, dbtest.UserMsg("stem", 0, body))
	d.SetVectorSearcher(noVectorHits{})

	for _, tc := range []struct{ mode, pattern string }{
		{"fts", "organization absentword"},
		{"substring", "organization absentword"},
		{"hybrid", "organization absentword"},
		{"hybrid", `"organization" NOT absentword`},
	} {
		t.Run(tc.mode+" "+tc.pattern, func(t *testing.T) {
			t.Parallel()
			page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
				Mode: tc.mode, Pattern: tc.pattern, Sources: []string{"messages"}, Limit: 1,
			})
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			assert.Contains(t, page.Matches[0].Snippet, "organizing schedules")
		})
	}
}

// The CJK index holds text as typed, so its queries must not be folded.
func TestCJKFTSFindsAccentedAndFullWidthText(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	if !d.HasCJKFTS(t.Context()) {
		t.Skip("simple FTS5 runtime is not installed for this test process")
	}
	dbtest.SeedSession(t, d, "match", "proj", func(s *db.Session) { s.UserMessageCount = 2 })
	dbtest.SeedMessages(t, d, dbtest.UserMsg("match", 0, "中文 Café 报告 ２０２４"))

	for _, query := range []string{`中文 Café`, `"中文" AND "Café"`, `"中文" AND "２０２４"`} {
		page, err := d.Search(t.Context(), db.SearchFilter{Query: query})
		require.NoError(t, err)
		assert.Len(t, page.Results, 1, "session search %q", query)

		content, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
			Pattern: query, Mode: "fts", Sources: []string{"messages"}, Limit: 20,
		})
		require.NoError(t, err)
		assert.Len(t, content.Matches, 1, "content search %q", query)
	}
}

func TestSearchLongTokenSnippet(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	requireWordIndex(t, d)
	dbtest.SeedSession(t, d, "long-snippet", "project", func(s *db.Session) {
		s.EndedAt = new("2024-06-01T12:00:00Z")
	})
	dbtest.SeedMessages(t, d,
		dbtest.UserMsg("long-snippet", 0, "Find the marker"),
		dbtest.UserMsg("long-snippet", 1, "quartzmark "+strings.Repeat("x", 100000)+" tailmarker"),
	)
	for _, query := range []string{"quartzmark", "tailmarker"} {
		t.Run(query, func(t *testing.T) {
			page, err := d.Search(t.Context(), db.SearchFilter{Query: query, Limit: 1})
			require.NoError(t, err)
			require.Len(t, page.Results, 1)
			hit := page.Results[0]
			assert.LessOrEqual(t, len(hit.Snippet), 512)
			assert.Contains(t, hit.Snippet, "<mark>"+query+"</mark>")
			assert.Equal(t, 1, hit.Ordinal)
			assert.True(t, utf8.ValidString(hit.Snippet))
			assert.Equal(t, 1, strings.Count(hit.Snippet, "<mark>"))
			assert.Equal(t, 1, strings.Count(hit.Snippet, "</mark>"))
			if query == "quartzmark" {
				assert.True(t, strings.HasSuffix(hit.Snippet, "..."))
			} else {
				assert.True(t, strings.HasPrefix(hit.Snippet, "..."))
			}
		})
	}
}

func TestSearchSnippetName(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	requireWordIndex(t, d)
	dbtest.SeedSession(t, d, "message", "project")
	dbtest.SeedMessages(t, d, dbtest.UserMsg("message", 0, "<mark> "+strings.Repeat("x", 1000)+" tailmarker"))
	name := strings.Repeat("x", 1000) + " tailmarker"
	dbtest.SeedSession(t, d, "name", "project", func(s *db.Session) { s.SessionName = &name })
	dbtest.SeedMessages(t, d, dbtest.UserMsg("name", 0, "unrelated message"))
	ordinals := make([]int, 0, 2)
	for cursor := range 2 {
		page, err := d.Search(t.Context(), db.SearchFilter{Query: "tailmarker", Limit: 1, Cursor: cursor})
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		hit := page.Results[0]
		ordinals = append(ordinals, hit.Ordinal)
		if hit.Ordinal == -1 {
			assert.Equal(t, name, hit.Snippet)
		} else {
			assert.LessOrEqual(t, len(hit.Snippet), 512)
			assert.Contains(t, hit.Snippet, "<mark>tailmarker</mark>")
			assert.Equal(t, strings.Count(hit.Snippet, "<mark>"), strings.Count(hit.Snippet, "</mark>"))
		}
	}
	assert.ElementsMatch(t, []int{-1, 0}, ordinals)
}
