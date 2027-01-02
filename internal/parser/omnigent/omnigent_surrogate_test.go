package omnigent

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
)

func TestOmnigentSanitizesLoneSurrogateToolArguments(t *testing.T) {
	t.Parallel()

	var messages []parser.ParsedMessage
	callMsgIndex := map[string]int{}
	decodeOmnigentItem(
		0,
		omnigentTypeFuncCall,
		`{"call_id":"call-1","name":"bash","arguments":"{\"cmd\":\"echo \\ud83d\"}"}`,
		"",
		&messages,
		callMsgIndex,
	)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	got := messages[0].ToolCalls[0].InputJSON
	assert.True(t, jsontext.Value(got).IsValid(), "InputJSON must be strictly valid JSON: %s", got)
	assert.Contains(t, got, "\ufffd")
}
