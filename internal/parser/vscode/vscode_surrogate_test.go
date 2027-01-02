package vscode

import (
	"testing"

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
