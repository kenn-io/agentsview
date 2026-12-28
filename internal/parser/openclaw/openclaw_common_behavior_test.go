package openclaw

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestOpenClawRetainsDialogueProjection(t *testing.T) {
	b := newOpenClawRecordBuilder()
	require.NoError(t, b.consume(t.Context(), `{"type":"message","message":{"role":"assistant","content":`+parsertest.DialogueBlocks+`}}`, false))
	require.Len(t, b.messages, 1)
	parsertest.CheckDialogueText(t, b.messages[0])
}

func TestQClawRetainsDialogueProjection(t *testing.T) {
	path, _ := writeQClawTestFile(t, "agent", `{"type":"session","id":"dialogue"}`, `{"type":"message","message":{"role":"assistant","content":`+parsertest.DialogueBlocks+`}}`)
	_, messages, err := parseQClawSessionForTest(t, path, "project", "local")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	parsertest.CheckDialogueText(t, messages[0])
}
