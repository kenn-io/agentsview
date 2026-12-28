package searchdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestPromptImageSearchUsesTypedText(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "session", "project")
	content := "![image](asset://uniqueneedle.png)\n\nhello typedword"
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "session", Role: "user", Content: content, DialogueText: new("hello typedword")})
	for _, query := range []string{"uniqueneedle", "asset"} {
		page, err := d.Search(t.Context(), db.SearchFilter{Query: query})
		require.NoError(t, err)
		assert.Empty(t, page.Results)
		ordinals, err := d.SearchSession(t.Context(), "session", query)
		require.NoError(t, err)
		assert.Empty(t, ordinals)
	}
	page, err := d.Search(t.Context(), db.SearchFilter{Query: "typedword"})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.NotContains(t, page.Results[0].Snippet, "asset://")
}
