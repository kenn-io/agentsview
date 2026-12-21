//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestLiteralSearch(t *testing.T) {
	t.Parallel()
	syncer, local, _, ctx := newSessionProvenancePushSync(t, "agentsview")
	dbtest.SeedLiteralSearch(t, local)
	_, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	store, err := NewStore(t.Context(), testPGURL(t), syncer.schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	dbtest.AssertLiteralSearch(t, store)
	dbtest.AssertLiteralSnippets(t, store)
}

func TestLiteralSearchNULDefaultSources(t *testing.T) {
	t.Parallel()
	syncer, local, _, ctx := newSessionProvenancePushSync(t, "agentsview")
	dbtest.SeedSession(t, local, "literal-nul", "literal-nul", func(s *db.Session) { s.MessageCount = 2 })
	require.NoError(t, local.ReplaceSessionMessages(ctx, "literal-nul", []db.Message{
		{SessionID: "literal-nul", Ordinal: 0, Role: "user", Content: "beforeafter"},
		{SessionID: "literal-nul", Ordinal: 1, Role: "assistant", Content: "beforeafter", HasToolUse: true, ToolCalls: []db.ToolCall{
			{ToolName: "exec", InputJSON: `{"command":"before\u0000after"}`, ResultContent: `{"output":"before\u0000after"}`},
		}},
	}))
	_, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	store, err := NewStore(ctx, testPGURL(t), syncer.schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	for _, sources := range [][]string{nil, {"messages"}, {"thinking"}, {"messages", "thinking", "tool_input", "tool_result"}} {
		page, err := store.SearchContent(ctx, db.ContentSearchFilter{
			Mode: "literal", Pattern: "before\x00after", Sources: sources,
			SessionID: "literal-nul", IncludeOneShot: true, RevealSecrets: true, Limit: 50,
		})
		require.NoError(t, err, "sources %v", sources)
		if len(sources) == 1 {
			require.Empty(t, page.Matches)
			continue
		}
		require.Len(t, page.Matches, 2)
		for _, match := range page.Matches {
			require.Contains(t, match.Snippet, "before\x00after")
		}
	}
}
