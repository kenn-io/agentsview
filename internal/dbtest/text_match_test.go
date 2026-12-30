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

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func seedTextMatch(t *testing.T, d *archivedb.DB, id, name, content string) {
	t.Helper()
	dbtest.SeedSession(t, d, id, id, func(s *db.Session) {
		s.SessionName = &name
		s.UserMessageCount = 2
	})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{{
		SessionID: id, Role: "user", Content: content,
	}}))
}

func searchSnippets(t *testing.T, d *archivedb.DB, project, query string) []string {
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

	upgraded, err := archivedb.Wrap(db.Open(t.Context(), path))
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

func requireWordIndex(t *testing.T, d *archivedb.DB) {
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

func TestSearchContentFTSSnippetMatchesFoldedText(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	requireWordIndex(t, d)
	body := strings.Repeat("unrelated padding ", 15) + "Straße " + strings.Repeat("trailing text ", 10)
	dbtest.SeedSession(t, d, "strasse", "project", func(s *db.Session) { s.UserMessageCount = 2 })
	dbtest.SeedMessages(t, d, dbtest.UserMsg("strasse", 0, body))

	for _, pattern := range []string{`"strasse"`, `"strasse" OR "absent"`} {
		t.Run(pattern, func(t *testing.T) {
			t.Parallel()
			page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
				Mode: "fts", Pattern: pattern, Sources: []string{"messages"}, Limit: 1,
			})
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			assert.Contains(t, page.Matches[0].Snippet, "Straße")
		})
	}
}

// The CJK index holds folded text, matching messages_fts.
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

func TestSearchSnippetLiteralMarkup(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	requireWordIndex(t, d)
	dbtest.SeedSession(t, d, "short", "project")
	dbtest.SeedMessages(t, d, dbtest.UserMsg("short", 0, "<mark> \x01OPEN\x02 literal shortmarker </mark>"))
	short, err := d.Search(t.Context(), db.SearchFilter{Query: "shortmarker", Limit: 1})
	require.NoError(t, err)
	require.Len(t, short.Results, 1)
	assert.Equal(t, "<mark> \x01OPEN\x02 literal <mark>shortmarker</mark> </mark>", short.Results[0].Snippet)
}

func TestSearchOROperandDoesNotHighlightSubstringMiss(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	requireWordIndex(t, d)
	dbtest.SeedSession(t, d, "s1", "proj")
	dbtest.SeedMessages(t, d, dbtest.UserMsg("s1", 0, "fileserver "+strings.Repeat("x ", 300)+"zebra"))
	page, err := d.Search(t.Context(), db.SearchFilter{Query: `"files" OR "zebra"`, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.Contains(t, page.Results[0].Snippet, "<mark>zebra</mark>")
	assert.NotContains(t, page.Results[0].Snippet, "<mark>files</mark>")
}

func TestSearchSnippetBalancedMarkupWithEarlierMatch(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	requireWordIndex(t, d)
	dbtest.SeedSession(t, d, "s1", "proj")
	body := strings.Repeat("p ", 50) + "alpha " + strings.Repeat("q", 55) + " alpha beta " + strings.Repeat("z ", 300)
	dbtest.SeedMessages(t, d, dbtest.UserMsg("s1", 0, body))
	page, err := d.Search(t.Context(), db.SearchFilter{Query: "alpha beta", Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	snip := page.Results[0].Snippet
	assert.Equal(t, strings.Count(snip, "<mark>"), strings.Count(snip, "</mark>"), snip)
	plain := strings.NewReplacer("<mark>", "", "</mark>", "").Replace(snip)
	assert.NotContains(t, plain, ">", snip)
	assert.NotContains(t, plain, "<", snip)
}

func TestSearchReadOnlyUnfoldedArchiveHighlightsWithoutSubstringFallback(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	requireWordIndex(t, d)
	dbtest.SeedSession(t, d, "s1", "proj")
	dbtest.SeedMessages(t, d, dbtest.UserMsg("s1", 0, "fileserver "+strings.Repeat("x ", 300)+"Straße"))
	path := d.Path()
	require.NoError(t, d.Close())
	raw, err := sql.Open("agentsview_archive_sqlite3", path)
	require.NoError(t, err)
	for _, stmt := range []string{
		`UPDATE stats SET value = '2' WHERE key = 'message_search_corpus_version'`,
		`INSERT INTO messages_fts(messages_fts) VALUES('rebuild')`,
	} {
		_, err := raw.ExecContext(t.Context(), stmt)
		require.NoError(t, err, stmt)
	}
	require.NoError(t, raw.Close())

	ro, err := archivedb.Wrap(db.OpenReadOnly(t.Context(), path))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ro.Close() })

	page, err := ro.Search(t.Context(), db.SearchFilter{Query: `"files" OR "Straße"`, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.Contains(t, page.Results[0].Snippet, "<mark>Straße</mark>")
	assert.NotContains(t, page.Results[0].Snippet, "<mark>files</mark>")
}

func TestSearchSnippetOmitsEmptyTrailingMark(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	requireWordIndex(t, d)
	dbtest.SeedSession(t, d, "s1", "proj")
	body := "needle " + strings.Repeat("x", 475) + " needle " + strings.Repeat("y", 100)
	dbtest.SeedMessages(t, d, dbtest.UserMsg("s1", 0, body))

	page, err := d.Search(t.Context(), db.SearchFilter{Query: "needle", Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.NotContains(t, page.Results[0].Snippet, "<mark></mark>")
}

func seedPhraseWordSearch(t *testing.T, d *archivedb.DB, project string, entries ...[2]string) {
	t.Helper()
	for i, e := range entries {
		id, content := e[0], e[1]
		ended := fmt.Sprintf("2026-05-20T12:00:%02dZ", 59-i)
		dbtest.SeedSession(t, d, id, project, func(s *db.Session) {
			s.Agent = "claude"
			s.UserMessageCount = 2
			s.EndedAt = &ended
		})
		msg := db.Message{SessionID: id, Role: "assistant", Content: content, Timestamp: ended}
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{msg}))
	}
}

func TestSearchContentNaturalPhrasesMatchText(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	requireWordIndex(t, d)
	seedPhraseWordSearch(t, d, "proj",
		[2]string{"phrase", "rounding, of invoices decision"},
		[2]string{"stemmed", "round of invoice decision"},
		[2]string{"curly", "alpha beta gamma"},
		[2]string{"separated", "alpha beta then gamma"},
		[2]string{"both", "connection refused server.example"},
		[2]string{"partial", "connection refused"},
	)
	type wordHit struct {
		session, location string
		words             int
	}
	wordHits := func(page db.ContentSearchPage) []wordHit {
		out := make([]wordHit, len(page.Matches))
		for i, m := range page.Matches {
			out[i] = wordHit{m.SessionID, m.Location, m.MatchedWords}
		}
		return out
	}
	for _, tc := range []struct {
		pattern, mode string
		want          []wordHit
	}{
		{`decision "rounding of invoices"`, "", []wordHit{{"phrase", "message", 4}}},
		{`decision "rounding of invoices"`, "fts", []wordHit{{"phrase", "message", 4}}},
		{`decision "rounding of invoices"`, "hybrid", []wordHit{{"phrase", "message", 4}}},
		{`"rounding of invoices" decision`, "fts", []wordHit{{"phrase", "message", 4}}},
		{`"connection refused" server.example`, "fts", []wordHit{{"both", "message", 3}, {"partial", "message", 2}}},
		{`missing "rounding of invoices"`, "fts", []wordHit{{"phrase", "message", 3}}},
		{"alpha “beta gamma”", "", []wordHit{{"curly", "message", 3}}},
	} {
		page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: tc.pattern, Mode: tc.mode, KeywordOnly: tc.mode == "hybrid"})
		require.NoError(t, err)
		assert.Equal(t, tc.want, wordHits(page), "%s mode %q", tc.pattern, tc.mode)
	}
}

func TestSearchContentQuotedPhraseWithWordMatchesAccentedText(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	requireWordIndex(t, d)
	seedPhraseWordSearch(t, d, "proj",
		[2]string{"cafe", "café menu report"},
		[2]string{"muller", "Müller GmbH report"},
		[2]string{"strasse", "Straße sign report"},
	)
	for _, mode := range []string{"fts", "substring"} {
		for _, tc := range []struct {
			pattern string
			want    string
		}{
			{`"cafe menu" report`, "cafe"},
			{`"muller gmbh" report`, "muller"},
			{`"strasse sign" report`, "strasse"},
		} {
			t.Run(mode+"/"+tc.want, func(t *testing.T) {
				t.Parallel()
				page, err := d.SearchContent(t.Context(), db.ContentSearchFilter{
					Pattern: tc.pattern,
					Mode:    mode,
					Limit:   10,
				})
				require.NoError(t, err)
				require.Len(t, page.Matches, 1)
				assert.Equal(t, tc.want, page.Matches[0].SessionID)
			})
		}
	}
}
