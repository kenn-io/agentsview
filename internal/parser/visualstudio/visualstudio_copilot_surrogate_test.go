package visualstudio

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestVisualStudioCopilotRejectsDamagedConversationID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tracePath := filepath.Join(dir, "copilot.jsonl")
	raw := `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
		`{"traceId":"t1","spanId":"s1","name":"chat","attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-\ud83d"}},{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"First\"}]}]"}}]},` +
		`{"traceId":"t2","spanId":"s2","name":"chat","attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-\ud83e"}},{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Second\"}]}]"}}]}` +
		`]}]}]}` + "\n"
	require.NoError(t, os.WriteFile(tracePath, []byte(raw), 0o644))

	_, err := VisualStudioCopilotFileConversationIDs(tracePath)
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}

func TestVisualStudioCopilotRejectsDamagedOutputMessageToolCallID(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{
			name: "single-escaped outer surrogate",
			raw: `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
				`{"traceId":"t1","spanId":"s1","name":"chat","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000","attributes":[` +
				`{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-1"}},` +
				`{"key":"gen_ai.output.messages","value":{"stringValue":"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"tool_call\",\"id\":\"c-\ud83d\",\"name\":\"read\",\"arguments\":{}},{\"type\":\"tool_call\",\"id\":\"c-\ud83e\",\"name\":\"write\",\"arguments\":{}}]}]"}}` +
				`]}]}]}]}` + "\n",
		},
		{
			name: "double-escaped inner surrogate",
			raw: `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
				`{"traceId":"t1","spanId":"s1","name":"chat","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000","attributes":[` +
				`{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-1"}},` +
				`{"key":"gen_ai.output.messages","value":{"stringValue":"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"tool_call\",\"id\":\"c-\\ud83d\",\"name\":\"read\",\"arguments\":{}}]}]"}}` +
				`]}]}]}]}` + "\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tracePath := filepath.Join(t.TempDir(), "copilot.jsonl")
			require.NoError(t, os.WriteFile(tracePath, []byte(tc.raw), 0o644))
			_, _, err := parseVisualStudioCopilotConversation(t.Context(), tracePath, "conv-1", "proj", "local")
			require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
		})
	}

	// Damaged text inside gen_ai.output.messages with a valid tool_call ID
	// must still recover cleanly.
	tracePath := filepath.Join(t.TempDir(), "copilot-ok.jsonl")
	rawOK := `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
		`{"traceId":"t1","spanId":"s1","name":"chat gpt-4","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000","attributes":[` +
		`{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-ok"}},` +
		`{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"hello \ud83d\"}]}]"}},` +
		`{"key":"gen_ai.output.messages","value":{"stringValue":"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"text\",\"content\":\"reply \ud83e\"},{\"type\":\"tool_call\",\"id\":\"call-1\",\"name\":\"read\",\"arguments\":{}}]}]"}}` +
		`]}]}]}]}` + "\n"
	require.NoError(t, os.WriteFile(tracePath, []byte(rawOK), 0o644))
	sess, msgs, err := parseVisualStudioCopilotConversation(t.Context(), tracePath, "conv-ok", "proj", "local")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.NotEmpty(t, msgs)
	assert.Contains(t, msgs[len(msgs)-1].Content, "\ufffd")
	require.Len(t, msgs[len(msgs)-1].ToolCalls, 1)
	assert.Equal(t, "call-1", msgs[len(msgs)-1].ToolCalls[0].ToolUseID)
}
