package openhands

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestOpenHandsRetainsDialogueProjection(t *testing.T) {
	message, ok, _ := parseOpenHandsActionEvent(t.Context(), gjson.Parse(`{"thought":[{"type":"text","text":"Literal [Read: quokka.txt] [Thinking] quotation"}],"thinking_dialogueBlocks":[{"type":"thinking","thinking":"reasoningneedle"},{"type":"thinking","thinking":"actionreasoningneedle"}],"tool_name":"terminal","tool_call_id":"call_a","tool_call":{"id":"call_a","name":"terminal","arguments":"{\"command\":\"tail -40 /tmp/server.log\"}"},"action":{"command":"tail -40 /tmp/server.log","kind":"TerminalAction"}}`), 0, "", time.Time{})
	require.True(t, ok)
	parsertest.CheckDialogueText(t, message)
	message, ok, _ = parseOpenHandsMessageEvent(t.Context(), gjson.Parse(`{"llm_message":{"role":"assistant","content":`+parsertest.DialogueBlocks+`}}`), 0, "", time.Time{})
	require.True(t, ok)
	parsertest.CheckDialogueText(t, message)
}
