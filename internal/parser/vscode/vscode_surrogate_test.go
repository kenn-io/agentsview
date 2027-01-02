package vscode

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
)

func TestVSCodeCopilotRejectsDamagedRequestAndToolCallIDs(t *testing.T) {
	t.Parallel()

	t.Run("request_id", func(t *testing.T) {
		t.Parallel()
		data := []byte(`{"version":3,"sessionId":"s1","requests":[{"requestId":"req-\ud83d","message":{"text":"Hi"},"response":[{"value":"Hello"}]}]}`)
		_, _, err := ParseVSCodeCopilotData(data, "s1.json", "proj", "local", parser.AgentVSCodeCopilot)
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})

	t.Run("tool_call_id", func(t *testing.T) {
		t.Parallel()
		data := []byte(`{"version":3,"sessionId":"s1","requests":[{"requestId":"req-1","message":{"text":"Hi"},"response":[{"kind":"toolInvocationSerialized","toolId":"read","toolCallId":"call-\ud83d"}]}]}`)
		_, _, err := ParseVSCodeCopilotData(data, "s1.json", "proj", "local", parser.AgentVSCodeCopilot)
		require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
	})
}

func TestReconstructJSONLRejectsDamagedRequestAndToolCallIDs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		lines string
	}{
		{
			name: "initial_tool_call_ids",
			lines: `{"kind":0,"v":{"version":3,"sessionId":"s1","requests":[{"requestId":"req-1","message":{"text":"Hi"},"response":[` +
				`{"kind":"toolInvocationSerialized","toolId":"read","toolCallId":"c-\ud83d"},` +
				`{"kind":"toolInvocationSerialized","toolId":"write","toolCallId":"c-\ud83e"}]}]}}` + "\n",
		},
		{
			name: "push_tool_call_ids",
			lines: `{"kind":0,"v":{"version":3,"sessionId":"s1","requests":[{"requestId":"req-1","message":{"text":"Hi"},"response":[]}]}}` + "\n" +
				`{"kind":2,"k":["requests",0,"response"],"v":[` +
				`{"kind":"toolInvocationSerialized","toolId":"read","toolCallId":"c-\ud83d"},` +
				`{"kind":"toolInvocationSerialized","toolId":"write","toolCallId":"c-\ud83e"}]}` + "\n",
		},
		{
			name: "set_tool_call_id",
			lines: `{"kind":0,"v":{"version":3,"sessionId":"s1","requests":[{"requestId":"req-1","message":{"text":"Hi"},"response":[{"kind":"toolInvocationSerialized","toolId":"read","toolCallId":"c-1"}]}]}}` + "\n" +
				`{"kind":1,"k":["requests",0,"response",0,"toolCallId"],"v":"c-\ud83d"}` + "\n",
		},
		{
			name: "initial_and_push_request_ids",
			lines: `{"kind":0,"v":{"version":3,"sessionId":"s1","requests":[{"requestId":"req-\ud83d","message":{"text":"One"},"response":[{"value":"A"}]}]}}` + "\n" +
				`{"kind":2,"k":["requests"],"v":[{"requestId":"req-\ud83e","message":{"text":"Two"},"response":[{"value":"B"}]}]}` + "\n",
		},
		{
			name: "set_request_id",
			lines: `{"kind":0,"v":{"version":3,"sessionId":"s1","requests":[{"requestId":"req-1","message":{"text":"Hi"},"response":[{"value":"Ok"}]}]}}` + "\n" +
				`{"kind":1,"k":["requests",0,"requestId"],"v":"req-\ud83d"}` + "\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), tc.name+".jsonl")
			require.NoError(t, os.WriteFile(path, []byte(tc.lines), 0o644))
			_, err := ReconstructJSONL(path)
			require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
		})
	}

	t.Run("overwritten_or_deleted_damaged_ids_recover", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "recover.jsonl")
		lines := `{"kind":0,"v":{"version":3,"sessionId":"s-\ud83d","requests":[{"requestId":"r-\ud83d","message":{"text":"Hi \ud83d"},"response":[{"kind":"toolInvocationSerialized","toolId":"read","toolCallId":"c-\ud83d"}]}]}}` + "\n" +
			`{"kind":3,"k":["sessionId"]}` + "\n" +
			`{"kind":1,"k":["requests",0,"requestId"],"v":"r-clean"}` + "\n" +
			`{"kind":1,"k":["requests",0,"response",0,"toolCallId"],"v":"c-clean"}` + "\n"
		require.NoError(t, os.WriteFile(path, []byte(lines), 0o644))
		data, err := ReconstructJSONL(path)
		require.NoError(t, err)
		sess, msgs, err := ParseVSCodeCopilotData(data, path, "proj", "local", parser.AgentVSCodeCopilot)
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.Len(t, msgs, 2)
		assert.Equal(t, "Hi \ufffd", msgs[0].Content)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.Equal(t, "c-clean", msgs[1].ToolCalls[0].ToolUseID)
	})
}
