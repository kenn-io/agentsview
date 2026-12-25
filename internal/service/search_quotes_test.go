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
	matches := func(mode, query string) []string {
		res, err := be.SearchContent(t.Context(), service.ContentSearchRequest{
			Pattern: query, Mode: mode, KeywordFallback: mode == "hybrid",
		})
		require.NoError(t, err, query)
		ids := []string{}
		for _, m := range res.Matches {
			ids = append(ids, m.SessionID)
		}
		return ids
	}

	const straight = `"release notes" OR "final report"`
	queries := []string{`«release notes» OR "final report"`, `“release notes” OR "final report"`}
	require.ElementsMatch(t, []string{"phrase", "report"}, sessions(straight))
	for _, query := range queries {
		assert.ElementsMatch(t, sessions(straight), sessions(query), query)
	}
	for _, mode := range []string{"fts", "hybrid"} {
		require.ElementsMatch(t, []string{"phrase", "report"}, matches(mode, straight), mode)
		for _, query := range queries {
			assert.ElementsMatch(t, matches(mode, straight), matches(mode, query), "%s %s", mode, query)
		}
	}
}

// Default content search reads phrase quotes in more than one place.
func TestDirectSearchContentReadsPhraseQuotesAlike(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	for id, content := range map[string]string{
		"words":  "release v2 has a bug",
		"phrase": "修复 login page",
		"split":  "修复 login on page",
		"quoted": `say a "b" now`,
		"apart":  "a then b",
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
	for want, query := range map[string]string{
		`"release “v2”" bug`: `«release “v2”» bug`,
		`"login page" 修复`:    `”login page” 修复`,
		`“a "b"”`:            `”a "b"”`,
		`“a„`:                `”a„`,
	} {
		assert.ElementsMatch(t, matches(want), matches(query), query)
	}
}
