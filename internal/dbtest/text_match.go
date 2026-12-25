package dbtest

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/kit/search/textmatch/textmatchtest"
)

// ligatureText has a character ClickHouse's fold keeps and textmatch expands.
const ligatureText = "the o\ufb03ce door"

// SeedTextMatch writes, for each textmatch example, a session holding its text
// as a message and another holding it as the session's name. It also writes a
// session holding ligatureText.
func SeedTextMatch(t *testing.T, d *db.DB) {
	t.Helper()
	for i, e := range textmatchtest.Examples() {
		for _, s := range []struct{ id, name, content string }{
			{fmt.Sprintf("tm-text-%d", i), "example", e.Text},
			{fmt.Sprintf("tm-name-%d", i), e.Text, "filler"},
		} {
			SeedSession(t, d, s.id, s.id, func(session *db.Session) {
				session.SessionName = &s.name
				session.UserMessageCount = 2
			})
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), s.id, []db.Message{{
				SessionID: s.id, Role: "user", Content: s.content,
			}}))
		}
	}
	SeedSession(t, d, "tm-typed", "tm-typed", func(session *db.Session) {
		session.UserMessageCount = 2
	})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "tm-typed", []db.Message{{
		SessionID: "tm-typed", Role: "user", Content: ligatureText,
	}}))
}

// AssertTextMatch checks in-session search, session name search, and content
// search in each of modes against every textmatch example, and that regex,
// literal, and tool output search find ligatureText as typed.
func AssertTextMatch(t *testing.T, store db.Store, modes ...string) {
	t.Helper()
	for _, mode := range []string{"regex", "literal"} {
		page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
			Pattern: "o\ufb03ce", Mode: mode, Project: "tm-typed", Limit: 5,
		})
		require.NoError(t, err, "%s as typed", mode)
		assert.Len(t, page.Matches, 1, "%s as typed", mode)
	}
	page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "o\ufb03ce", Project: "tm-typed", Sources: []string{"messages", "tool_result"}, Limit: 5,
	})
	require.NoError(t, err, "substring with tool output, as typed")
	assert.Len(t, page.Matches, 1, "substring with tool output, as typed")
	for i, e := range textmatchtest.Examples() {
		name := fmt.Sprintf("example %d %+q in %+q", i, e.Query, e.Text)
		text, named := fmt.Sprintf("tm-text-%d", i), fmt.Sprintf("tm-name-%d", i)
		want := 0
		if e.Match {
			want = 1
		}
		for _, mode := range modes {
			page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
				Pattern: e.Query, Mode: mode, Project: text, Limit: 5,
			})
			require.NoError(t, err, "%s %s", mode, name)
			assert.Len(t, page.Matches, want, "%s %s", mode, name)
		}
		ordinals, err := store.SearchSession(t.Context(), text, e.Query)
		require.NoError(t, err, "in session %s", name)
		assert.Len(t, ordinals, want, "in session %s", name)
		page, err := store.Search(t.Context(), db.SearchFilter{Query: e.Query, Project: named, Limit: 5})
		require.NoError(t, err, "session name %s", name)
		assert.Len(t, page.Results, want, "session name %s", name)
	}
}
