package searchdb

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/docbank/document/ocr"
)

func TestImageTextSearchPaginationByRelevance(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	content := coretest.TestInlineImageContent()
	for _, id := range []string{"message-a", "message-b", "message-c", "message-d"} {
		coretest.InsertSession(t, d.DB, id, "demo")
		require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: id, Ordinal: 1, Role: "assistant", Content: "needle response"}}))
	}
	for _, id := range []string{"image-a", "image-b"} {
		coretest.InsertSession(t, d.DB, id, "demo")
		require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: id, Ordinal: 1, Role: "assistant", Content: "answer", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: content}}}}))
	}
	coretest.InsertSession(t, d.DB, "name", "demo")
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "name", Ordinal: 1, Role: "assistant", Content: "answer"}}))
	_, err := d.Writer().Exec(ctx, `UPDATE sessions SET display_name='needle' WHERE id IN ('name','image-b')`)
	require.NoError(t, err)
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, db.RetainedToolResultImages(content)[0].SHA256, identity, "needle", false))
	var ids []string
	ordinals := map[string]int{}
	for cursor := 0; ; {
		page, err := d.Search(ctx, db.SearchFilter{Query: "needle", Limit: 2, Cursor: cursor})
		require.NoError(t, err)
		for _, result := range page.Results {
			ids = append(ids, result.SessionID)
			ordinals[result.SessionID] = result.Ordinal
		}
		if page.NextCursor == 0 {
			break
		}
		cursor = page.NextCursor
	}
	require.Len(t, ids, 7)
	require.ElementsMatch(t, []string{"message-a", "message-b", "message-c", "message-d", "image-a", "image-b"}, ids[:6])
	require.Equal(t, "name", ids[6])
	require.Equal(t, 1, ordinals["image-b"])
	require.Equal(t, -1, ordinals["name"])
}

func TestImageAndMissingPhraseTie(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	image := coretest.TestInlineImageContent()
	coretest.InsertSession(t, d.DB, "a-message", "demo")
	coretest.InsertSession(t, d.DB, "z-image", "demo")
	require.NoError(t, d.InsertMessages(ctx, []db.Message{
		{SessionID: "a-message", Role: "assistant", Content: "violet amber"},
		{SessionID: "z-image", Role: "assistant", Content: "other words", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: image}}},
	}))
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, db.RetainedToolResultImages(image)[0].SHA256, identity, "violet amber other words", false))
	page, err := d.Search(ctx, db.SearchFilter{Query: "amber violet", Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Results, 2)
	require.InDelta(t, page.Results[0].Rank, page.Results[1].Rank, 1e-12)
	require.Equal(t, "a-message", page.Results[0].SessionID)
}

func TestImageTextCanOutrankMessageInSameSession(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	for i := range 50 {
		id := fmt.Sprintf("background-%02d", i)
		coretest.InsertSession(t, d.DB, id, "demo")
		require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: id, Role: "assistant", Content: "ordinary background"}}))
	}
	image := `[{"type":"input_image","image_url":"data:image/png;base64,AQID"}]`
	coretest.InsertSession(t, d.DB, "image-only", "control")
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "image-only", Ordinal: 1, Role: "assistant", Content: "screenshot", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: image}}}}))
	coretest.InsertSession(t, d.DB, "both", "demo")
	require.NoError(t, d.InsertMessages(ctx, []db.Message{
		{SessionID: "both", Ordinal: 0, Role: "assistant", Content: strings.Repeat("background ", 200) + "invoice"},
		{SessionID: "both", Ordinal: 1, Role: "assistant", Content: "screenshot", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: image}}},
	}))
	coretest.InsertSession(t, d.DB, "weaker", "demo")
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "weaker", Role: "assistant", Content: strings.Repeat("background ", 100) + "invoice"}}))
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	require.NoError(t, d.SaveImageText(ctx, db.RetainedToolResultImages(image)[0].SHA256, identity, "invoice invoice invoice", false))
	control, err := d.Search(ctx, db.SearchFilter{Query: "invoice", Project: "control", Limit: 1})
	require.NoError(t, err)
	require.Len(t, control.Results, 1)
	firstPage, err := d.Search(ctx, db.SearchFilter{Query: "invoice", Limit: 2})
	require.NoError(t, err)
	require.Len(t, firstPage.Results, 2)
	require.ElementsMatch(t, []string{"both", "image-only"}, []string{firstPage.Results[0].SessionID, firstPage.Results[1].SessionID})
	for _, project := range []string{"", "demo"} {
		t.Run("project="+project, func(t *testing.T) {
			page, err := d.Search(ctx, db.SearchFilter{Query: "invoice", Project: project, Limit: 10})
			require.NoError(t, err)
			var result SearchResult
			for _, candidate := range page.Results {
				if candidate.SessionID == "both" {
					result = candidate
				}
			}
			require.Equal(t, "both", result.SessionID)
			require.Equal(t, 1, result.Ordinal)
			require.InDelta(t, control.Results[0].Rank, result.Rank, 1e-12)
			require.Equal(t, 3, strings.Count(result.Snippet, "<mark>invoice</mark>"))
		})
	}
}
