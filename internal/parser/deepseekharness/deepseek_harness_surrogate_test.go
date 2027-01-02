package deepseekharness

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeepSeekHarnessRejectsDamagedParentAndSanitizesToolArgs(t *testing.T) {
	t.Parallel()

	_, err := parseDeepSeekHarnessHeader([]byte(`{"version":4,"type":"session","id":"s1","createdAt":1700000000000,"delegationDepth":1,"isSeeded":false,"parentSession":"p-\ud83d"}`))
	require.Error(t, err)

	msg, err := parseDeepSeekHarnessContent(
		jsontext.Value(`[{"type":"tool-call","id":"call-1","name":"bash","arguments":"{\"cmd\":\"echo \\ud83d\"}"}]`),
		1700000000000,
		false,
	)
	require.NoError(t, err)
	require.Len(t, msg.ToolCalls, 1)
	assert.True(t, jsontext.Value(msg.ToolCalls[0].InputJSON).IsValid(), "InputJSON must be valid JSON: %s", msg.ToolCalls[0].InputJSON)
	assert.Contains(t, msg.ToolCalls[0].InputJSON, "\ufffd")
}

func TestDeepSeekHarnessRejectsDamagedStreamedCallAndResultIDs(t *testing.T) {
	t.Parallel()

	resp := &deepSeekHarnessResponse{Blocks: map[int64]*deepSeekHarnessBlockState{}}
	err := applyDeepSeekHarnessChunk(
		resp,
		jsontext.Value(`{"type":"tool-call-delta","index":0,"id":"c-\ud83d","name":"read","argumentsDelta":"{}"}`),
		1700000000000,
	)
	require.Error(t, err)

	_, _, _, _, err = deepSeekHarnessToolResultData(deepSeekHarnessEvent{
		Type: "tool/result",
		Seq:  1,
		Time: 1700000000000,
		Data: jsontext.Value(`{"turn":1,"step":1,"message":{"id":"m1","role":"tool","toolCallId":"c-\ud83d","source":{"kind":"tool","callId":"c-\ud83d"},"content":[{"type":"text","text":"READ OUTPUT"}]}}`),
	})
	require.Error(t, err)

	_, err = normalizeDeepSeekHarnessContentImages(
		jsontext.Value(`[{"type":"tool-result","toolCallId":"c-\ud83d","content":[{"type":"text","text":"READ OUTPUT"}]}]`),
	)
	require.Error(t, err)
}
