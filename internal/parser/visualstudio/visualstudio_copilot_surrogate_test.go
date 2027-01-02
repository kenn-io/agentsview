package visualstudio

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVisualStudioCopilotSkipsDamagedConversationIDWithoutBlockingCleanConversations(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tracePath := filepath.Join(dir, "copilot.jsonl")
	raw := `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
		`{"traceId":"t1","spanId":"s1","name":"chat gpt-4","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000","attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-\ud83d"}},{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"First\"}]}]"}}]},` +
		`{"traceId":"t2","spanId":"s2","name":"chat gpt-4","startTimeUnixNano":"1700000002000000000","endTimeUnixNano":"1700000003000000000","attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-\ud83e"}},{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Second\"}]}]"}}]},` +
		`{"traceId":"t3","spanId":"s3","name":"chat gpt-4","startTimeUnixNano":"1700000004000000000","endTimeUnixNano":"1700000005000000000","attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-clean"}},{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Clean\"}]}]"}}]}` +
		`]}]}]}` + "\n"
	require.NoError(t, os.WriteFile(tracePath, []byte(raw), 0o644))

	ids, err := VisualStudioCopilotFileConversationIDs(tracePath)
	require.NoError(t, err)
	assert.Equal(t, []string{"conv-clean"}, ids)
}

func TestVisualStudioCopilotIsolatesDamagedOutputMessageToolCallID(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{
			name: "single-escaped outer surrogate",
			raw: `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
				`{"traceId":"t1","spanId":"s1","name":"chat gpt-4","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000","attributes":[` +
				`{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-1"}},` +
				`{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Ask 1\"}]}]"}},` +
				`{"key":"gen_ai.output.messages","value":{"stringValue":"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"tool_call\",\"id\":\"c-\ud83d\",\"name\":\"read\",\"arguments\":{}},{\"type\":\"tool_call\",\"id\":\"c-\ud83e\",\"name\":\"write\",\"arguments\":{}}]}]"}}` +
				`]}]}]}]}` + "\n",
		},
		{
			name: "double-escaped inner surrogate",
			raw: `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
				`{"traceId":"t1","spanId":"s1","name":"chat gpt-4","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000","attributes":[` +
				`{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-1"}},` +
				`{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Ask 1\"}]}]"}},` +
				`{"key":"gen_ai.output.messages","value":{"stringValue":"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"tool_call\",\"id\":\"c-\\ud83d\",\"name\":\"read\",\"arguments\":{}},{\"type\":\"tool_call\",\"id\":\"c-\\ud83e\",\"name\":\"write\",\"arguments\":{}}]}]"}}` +
				`]}]}]}]}` + "\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			trace1 := filepath.Join(dir, "20260612T194439_11111111_VSGitHubCopilot_traces.jsonl")
			trace2 := filepath.Join(dir, "20260612T194440_22222222_VSGitHubCopilot_traces.jsonl")
			require.NoError(t, os.WriteFile(trace1, []byte(tc.raw), 0o644))
			cleanRaw := `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
				`{"traceId":"t2","spanId":"s2","name":"chat gpt-4","startTimeUnixNano":"1700000002000000000","endTimeUnixNano":"1700000003000000000","attributes":[` +
				`{"key":"gen_ai.conversation.id","value":{"stringValue":"conv-other"}},` +
				`{"key":"gen_ai.input.messages","value":{"stringValue":"[{\"role\":\"user\",\"parts\":[{\"type\":\"text\",\"content\":\"Other ask\"}]}]"}},` +
				`{"key":"gen_ai.output.messages","value":{"stringValue":"[{\"role\":\"assistant\",\"parts\":[{\"type\":\"text\",\"content\":\"Other reply\"}]}]"}}` +
				`]}]}]}]}` + "\n"
			require.NoError(t, os.WriteFile(trace2, []byte(cleanRaw), 0o644))

			// Sibling conversation must archive cleanly despite the damaged span.
			otherSess, otherMsgs, err := parseVisualStudioCopilotConversation(t.Context(), trace2, "conv-other", "proj", "local")
			require.NoError(t, err)
			require.NotNil(t, otherSess)
			require.Len(t, otherMsgs, 2)
			assert.Equal(t, "Other reply", otherMsgs[1].Content)

			// Damaged conversation keeps its clean user prompt without collapsing tool IDs.
			sess, msgs, err := parseVisualStudioCopilotConversation(t.Context(), trace1, "conv-1", "proj", "local")
			require.NoError(t, err)
			require.NotNil(t, sess)
			for _, m := range msgs {
				assert.Empty(t, m.ToolCalls, "damaged tool call IDs must not collapse onto U+FFFD")
			}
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
