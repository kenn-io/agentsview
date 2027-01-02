package omnigent

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
)

func TestOmnigentSanitizesLoneSurrogateToolArguments(t *testing.T) {
	t.Parallel()

	var messages []parser.ParsedMessage
	callMsgIndex := map[string]int{}
	err := decodeOmnigentItem(
		0,
		omnigentTypeFuncCall,
		`{"call_id":"call-1","name":"bash","arguments":"{\"cmd\":\"echo \\ud83d\"}"}`,
		"",
		&messages,
		callMsgIndex,
	)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	got := messages[0].ToolCalls[0].InputJSON
	assert.True(t, jsontext.Value(got).IsValid(), "InputJSON must be strictly valid JSON: %s", got)
	assert.Contains(t, got, "\ufffd")
}

func TestOmnigentRejectsDamagedToolCallIDs(t *testing.T) {
	t.Parallel()

	var messages []parser.ParsedMessage
	callMsgIndex := map[string]int{}
	err := decodeOmnigentItem(
		0,
		omnigentTypeFuncCall,
		`{"call_id":"call-\ud83d","name":"bash","arguments":"{}"}`,
		"",
		&messages,
		callMsgIndex,
	)
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)

	err = decodeOmnigentItem(
		1,
		omnigentTypeFuncOutput,
		`{"call_id":"call-\ud83e","output":"done"}`,
		"",
		&messages,
		callMsgIndex,
	)
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}
