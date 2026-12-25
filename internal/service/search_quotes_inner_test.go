package service_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

// Curly marks inside a phrase are part of its text, whatever marks quote it.
func TestDirectSearchContentKeepsCurlyQuotesInPhrase(t *testing.T) {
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
	ids := func(mode, query string) []string {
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
	palette := func(query string) []string {
		res, err := be.Search(t.Context(), service.SearchRequest{Query: query})
		require.NoError(t, err, query)
		ids := []string{}
		for _, r := range res.Results {
			ids = append(ids, r.SessionID)
		}
		return ids
	}
	const straight, guillemets = `"他说“你好”"`, `«他说“你好”»`
	require.Equal(t, []string{"phrase"}, ids("", straight))
	assert.Equal(t, ids("", straight), ids("", guillemets))
	// Indexed search matches words across punctuation, so it finds both.
	for _, mode := range []string{"fts", "hybrid"} {
		require.Contains(t, ids(mode, straight), "phrase", mode)
		assert.ElementsMatch(t, ids(mode, straight), ids(mode, guillemets), mode)
	}
	require.NotEmpty(t, palette(straight))
	assert.ElementsMatch(t, palette(straight), palette(guillemets))
}
