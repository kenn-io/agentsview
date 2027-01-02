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

func TestOmnigentRejectsDamagedUsageModelKeys(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		payload []byte
	}{
		{
			name:    "surrogate_then_replacement",
			payload: []byte(`{"by_model":{"m-\ud83d":{"output_tokens":30},"m-\ufffd":{"output_tokens":40}}}`),
		},
		{
			name:    "replacement_then_surrogate",
			payload: []byte(`{"by_model":{"m-\ufffd":{"output_tokens":40},"m-\ud83d":{"output_tokens":30}}}`),
		},
		{
			name:    "raw_invalid_utf8_then_replacement",
			payload: append(append([]byte(`{"by_model":{"m-`), 0xff), []byte(`":{"output_tokens":30},"m-\ufffd":{"output_tokens":40}}}`)...),
		},
		{
			name:    "replacement_then_raw_invalid_utf8",
			payload: append(append([]byte(`{"by_model":{"m-\ufffd":{"output_tokens":40},"m-`), 0xff), []byte(`":{"output_tokens":30}}}`)...),
		},
		{
			name:    "single_damaged_model_key",
			payload: []byte(`{"by_model":{"m-\ud83d":{"output_tokens":30}}}`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			events, err := omnigentUsageEvents("omnigent:s1", "fallback", tc.payload)
			require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
			assert.Nil(t, events)
		})
	}

	t.Run("valid_utf8_models_sum_all_tokens", func(t *testing.T) {
		t.Parallel()
		events, err := omnigentUsageEvents(
			"omnigent:s1",
			"fallback",
			[]byte(`{"by_model":{"m-a":{"output_tokens":30},"m-b":{"output_tokens":40}}}`),
		)
		require.NoError(t, err)
		require.Len(t, events, 2)
		assert.Equal(t, 70, events[0].OutputTokens+events[1].OutputTokens)
	})
}
