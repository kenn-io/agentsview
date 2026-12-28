package cursor

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestCursorRetainsDialogueProjection(t *testing.T) {
	messages, _ := parseCursorJSONL(t.Context(), `{"role":"assistant","message":{"content":`+parsertest.DialogueBlocks+`}}`)
	require.Len(t, messages, 1)
	parsertest.CheckDialogueText(t, messages[0])
}

func TestCursorIDEReadsHalfASurrogatePair(t *testing.T) {
	t.Parallel()
	raw := `{"bubbleId":"b1","type":1,"text":"cut \ud83d","createdAt":"2026-06-21T07:27:29.606Z"}`
	provider, ok := newTestProvider(parser.AgentCursorIDE, parser.ProviderConfig{Roots: []string{filepath.Dir(createCursorIDEDB(t, []cursorIDETestComposer{{
		id: "composer-1", name: "chat", createdAt: 1782026756842, updatedAt: 1782026791522,
		bubbles: []cursorIDETestBubble{{id: "b1", bubbleType: cursorIDEBubbleTypeUser, raw: []byte(raw)}},
	}}))}, Machine: "m"})
	require.True(t, ok)
	parsertest.CheckReadsHalfSurrogatePair(t, provider)
}
