package dbtest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/docbank/document/ocr"
)

const outputSession = "standalone-output"

func SeedToolOutput(t *testing.T, d *db.DB) {
	t.Helper()
	const id = outputSession
	const image = "![image](data:image/png;base64,iVBORw0KGgpzaGFyZWQ=)"
	SeedSession(t, d, id, id, func(s *db.Session) {
		s.UserMessageCount = 2
		s.MessageCount = 5
		s.StartedAt = new("2026-06-01T00:00:00Z")
		s.EndedAt = new("2026-06-01T00:01:00Z")
	})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{
		{SessionID: id, Ordinal: 0, Role: "user", Content: "amber " + image},
		{SessionID: id, Ordinal: 1, Role: "assistant", Content: "violet zircon", SourceSubtype: parser.SourceSubtypeToolResult},
		{SessionID: id, Ordinal: 2, Role: "user", Content: "violet cobalt " + image, SourceSubtype: parser.SourceSubtypeToolResult},
		{SessionID: id, Ordinal: 3, Role: "assistant", Content: "approved"},
		{SessionID: id, Ordinal: 4, Role: "assistant", Content: "hidden", DialogueText: new(""), SourceSubtype: parser.SourceSubtypeToolResult},
	}))
	require.NoError(t, d.BackfillImageTextOccurrences(t.Context()))
	images := db.MarkdownAssetImages(image)
	require.Len(t, images, 1)
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(t.Context(), images[0].SHA256, identity, "screenshottext", false))
}

func AssertToolOutput(t *testing.T, store db.Store) {
	t.Helper()
	messages, results := []string{"messages"}, []string{"tool_result"}
	for _, mode := range []string{"substring", "regex", "fts", "hybrid"} {
		t.Run("standalone/"+mode, func(t *testing.T) {
			search := func(f db.ContentSearchFilter) []db.ContentMatch {
				t.Helper()
				f.Project = outputSession
				f.ExcludeSystem = true
				page, err := store.SearchContent(t.Context(), f)
				require.NoError(t, err, "%+v", f)
				return page.Matches
			}
			f := db.ContentSearchFilter{Pattern: "zircon", Mode: mode, Sources: messages, KeywordOnly: mode == "hybrid"}
			assert.Empty(t, search(f))
			f.Pattern = "approved"
			assert.Len(t, search(f), 1)
			if mode != "regex" {
				f.Pattern = "zircon violet"
				assert.Empty(t, search(f))
			}
			if mode == "fts" || mode == "hybrid" {
				f.Pattern = `"zircon"`
				assert.Empty(t, search(f))
				return
			}
			for _, sources := range [][]string{results, nil} {
				f.Sources = sources
				f.Pattern = "zircon"
				matches := search(f)
				require.Len(t, matches, 1)
				assert.Equal(t, "tool_result", matches[0].Location)
				assert.Equal(t, "assistant", matches[0].Role)
				assert.Equal(t, "violet zircon", matches[0].Snippet)
				f.Pattern = "violet"
				f.Limit = 1
				for cursor, role := range []string{"assistant", "user"} {
					f.Cursor = cursor
					page := search(f)
					require.Len(t, page, 1)
					assert.Equal(t, cursor+1, page[0].Ordinal)
					assert.Equal(t, role, page[0].Role)
					assert.Equal(t, "tool_result", page[0].Location)
				}
				f.Cursor = 2
				assert.Empty(t, search(f))
				f.Cursor = 0
			}
			f.FailedOnly = true
			assert.Empty(t, search(f))
			f.FailedOnly = false
			f.Tool = "Bash"
			assert.Empty(t, search(f))
			f.Tool = ""
			f.Pattern = "screenshottext"
			f.Sources = messages
			assert.Len(t, search(f), 1)
			f.Sources = results
			hits := search(f)
			require.Len(t, hits, 1)
			assert.Equal(t, 2, hits[0].Ordinal)
			assert.Equal(t, "tool_result", hits[0].Location)
			if mode == "regex" {
				f.Pattern = "^$"
				assert.Empty(t, search(f))
			} else {
				f.Pattern = "zircon violet"
				f.Sources = nil
				assert.Empty(t, search(f))
			}
		})
	}
}

func AssertToolOutputTerms(t *testing.T, store db.Store) {
	t.Helper()
	f := db.ContentSearchFilter{Mode: "terms", Pattern: "amber approved", Scope: "all", Project: outputSession}
	page, err := store.SearchContent(t.Context(), f)
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	assert.NotContains(t, page.Matches[0].Snippet, "violet")
	f.Pattern = "amber zircon"
	page, err = store.SearchContent(t.Context(), f)
	require.NoError(t, err)
	assert.Empty(t, page.Matches)
}
