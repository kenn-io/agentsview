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
