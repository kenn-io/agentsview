package cursor

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestCursorRetainsDialogueProjection(t *testing.T) {
	messages := parseCursorJSONL(t.Context(), `{"role":"assistant","message":{"content":`+parsertest.DialogueBlocks+`}}`)
	require.Len(t, messages, 1)
	parsertest.CheckDialogueText(t, messages[0])
}
