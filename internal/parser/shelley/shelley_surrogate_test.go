package shelley

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeShelleyMessageSanitizesLoneSurrogateToolInput(t *testing.T) {
	t.Parallel()

	row := shelleyMessageRow{
		sequenceID: 1,
		msgType:    shelleyTypeAgent,
		createdAt:  "2026-10-01T10:00:00Z",
		llmData:    `{"Content":[{"Type":5,"ID":"t1","ToolName":"read","ToolInput":{"path":"a\ud83db"}}]}`,
	}
	msg, ok, malformed := decodeShelleyMessage(row, "")
	require.True(t, ok)
	assert.False(t, malformed)
	require.Len(t, msg.ToolCalls, 1)
	assert.True(t, jsontext.Value(msg.ToolCalls[0].InputJSON).IsValid(), "got %q", msg.ToolCalls[0].InputJSON)
}

func TestDecodeShelleyMessageRejectsDamagedToolCallAndResultIDs(t *testing.T) {
	t.Parallel()

	callRow := shelleyMessageRow{
		sequenceID: 1,
		msgType:    shelleyTypeAgent,
		createdAt:  "2026-10-01T10:00:00Z",
		llmData:    `{"Content":[{"Type":5,"ID":"c-\ud83d","ToolName":"read","ToolInput":{}},{"Type":5,"ID":"c-\ud83e","ToolName":"write","ToolInput":{}}]}`,
	}
	msg, _, malformed := decodeShelleyMessage(callRow, "")
	assert.True(t, malformed)
	assert.Empty(t, msg.ToolCalls)

	resRow := shelleyMessageRow{
		sequenceID: 2,
		msgType:    shelleyTypeTool,
		createdAt:  "2026-10-01T10:00:01Z",
		llmData:    `{"Content":[{"Type":6,"ToolUseID":"c-\ud83d","ToolResult":[{"Type":2,"Text":"READ OUTPUT"}]}]}`,
	}
	resMsg, _, resMalformed := decodeShelleyMessage(resRow, "")
	assert.True(t, resMalformed)
	assert.Empty(t, resMsg.ToolResults)
}
