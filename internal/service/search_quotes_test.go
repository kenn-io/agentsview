package service_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

func TestDirectSearchReadsOtherPhraseQuotes(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	for id, content := range map[string]string{
		"phrase": "drafted the release notes today",
		"apart":  "notes on the next release",
		"report": "sent the final report",
		"decoy":  "final other report",
	} {
		dbtest.SeedSessionWithMessages(t, d, id, "proj", []db.Message{
			dbtest.UserMsg(id, 0, content),
			dbtest.AsstMsg(id, 1, "understood"),
		}, dbtest.WithMessageCounts(3, 2))
	}
	be := service.NewDirectBackend(d, nil)
	sessions := func(query string) []string {
		res, err := be.Search(t.Context(), service.SearchRequest{Query: query})
		require.NoError(t, err, query)
		ids := []string{}
		for _, r := range res.Results {
			ids = append(ids, r.SessionID)
		}
		return ids
	}
	matches := func(query string) []string {
		res, err := be.SearchContent(t.Context(), service.ContentSearchRequest{Pattern: query, Mode: "fts"})
		require.NoError(t, err, query)
		ids := []string{}
		for _, m := range res.Matches {
			ids = append(ids, m.SessionID)
		}
		return ids
	}

	const straight = `"release notes"`
	require.Equal(t, []string{"phrase"}, sessions(straight))
	require.Equal(t, []string{"phrase"}, matches(straight))
	for _, query := range []string{`«release notes»`, `“release notes”`, "«\u00a0release notes\u202f»"} {
		assert.Equal(t, sessions(straight), sessions(query), query)
		assert.Equal(t, matches(straight), matches(query), query)
	}

	const escaped = `"""release""" OR "final report"`
	const mixed = `"""release""" OR «final report»`
	assert.ElementsMatch(t, sessions(escaped), sessions(mixed))
	assert.ElementsMatch(t, matches(escaped), matches(mixed))

	const either = `"release notes" OR "final report"`
	require.ElementsMatch(t, []string{"phrase", "report"}, sessions(either))
	require.ElementsMatch(t, []string{"phrase", "report"}, matches(either))
	for _, query := range []string{`"release notes" OR «final report»`, `«release notes» OR "final report"`} {
		assert.ElementsMatch(t, sessions(either), sessions(query), query)
		assert.ElementsMatch(t, matches(either), matches(query), query)
	}
}

// Curly marks inside a phrase are part of its text, whatever marks quote it.
func TestDirectSearchContentKeepsCurlyQuotesInPhraseBesideWords(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	for id, content := range map[string]string{
		"phrase": "他说“你好” 修复",
		"apart":  "他说 你好 修复",
	} {
		dbtest.SeedSessionWithMessages(t, d, id, "proj", []db.Message{
			dbtest.UserMsg(id, 0, content),
			dbtest.AsstMsg(id, 1, "understood"),
		}, dbtest.WithMessageCounts(3, 2))
	}
	be := service.NewDirectBackend(d, nil)
	matches := func(query string) []string {
		res, err := be.SearchContent(t.Context(), service.ContentSearchRequest{Pattern: query})
		require.NoError(t, err, query)
		ids := []string{}
		for _, m := range res.Matches {
			ids = append(ids, m.SessionID)
		}
		return ids
	}
	const straight = `"他说“你好”" 修复`
	require.Equal(t, []string{"phrase"}, matches(straight))
	assert.Equal(t, matches(straight), matches(`«他说“你好”» 修复`))
}
