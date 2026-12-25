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
		"report": "sent the final report",
	} {
		dbtest.SeedSessionWithMessages(t, d, id, "proj", []db.Message{
			dbtest.UserMsg(id, 0, content),
			dbtest.AsstMsg(id, 1, "understood"),
		})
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
	matches := func(mode, query string) []string {
		res, err := be.SearchContent(t.Context(), service.ContentSearchRequest{
			Pattern: query, Mode: mode, KeywordFallback: mode == "hybrid", IncludeOneShot: true,
		})
		require.NoError(t, err, query)
		ids := []string{}
		for _, m := range res.Matches {
			ids = append(ids, m.SessionID)
		}
		return ids
	}

	const straight = `"release notes" OR "final report"`
	const guillemets = `«release notes» OR "final report"`
	require.ElementsMatch(t, []string{"phrase", "report"}, sessions(straight))
	assert.ElementsMatch(t, sessions(straight), sessions(guillemets))
	for _, mode := range []string{"fts", "hybrid"} {
		require.ElementsMatch(t, []string{"phrase", "report"}, matches(mode, straight), mode)
		assert.ElementsMatch(t, matches(mode, straight), matches(mode, guillemets), mode)
	}
}

// Default content search reads phrase quotes in more than one place.
func TestDirectSearchContentReadsPhraseQuotesAlike(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	for id, content := range map[string]string{
		"words":    "release v2 has a bug",
		"notes":    "bug release v2 notes",
		"quoted":   `say a "b" now`,
		"apart":    "a then b",
		"unpaired": "typed ”a„ by mistake",
	} {
		dbtest.SeedSessionWithMessages(t, d, id, "proj", []db.Message{
			dbtest.UserMsg(id, 0, content),
			dbtest.AsstMsg(id, 1, "understood"),
		})
	}
	be := service.NewDirectBackend(d, nil)
	matches := func(query string) []string {
		res, err := be.SearchContent(t.Context(), service.ContentSearchRequest{Pattern: query, IncludeOneShot: true})
		require.NoError(t, err, query)
		ids := []string{}
		for _, m := range res.Matches {
			ids = append(ids, m.SessionID)
		}
		return ids
	}
	for want, query := range map[string]string{
		`"release “v2” notes" bug`: `«release “v2” notes» bug`,
		`“a "b"”`:                  `”a "b"”`,
	} {
		found := matches(want)
		require.NotEmpty(t, found, want)
		assert.ElementsMatch(t, found, matches(query), query)
	}
	// Marks that do not pair up are text to find, not phrase quotes.
	assert.Equal(t, []string{"unpaired"}, matches(`”a„`))
}
