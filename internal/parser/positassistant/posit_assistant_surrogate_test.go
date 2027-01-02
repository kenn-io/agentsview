package positassistant

import (
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestPositAssistantRejectsDamagedParentTreeIDAndSanitizesToolInput(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	convPath := filepath.Join(dir, positAssistantConversationFile)
	require.NoError(t, os.WriteFile(convPath, []byte(`{"schemaVersion":"3","root":{"id":"c1","metadata":{"kind":"subagent","parentTreeId":"p-\ud83d"}},"messages":[]}`), 0o644))

	_, _, _, err := parsePositAssistantConversation(t.Context(), positAssistantSource{Path: convPath, Project: "proj"}, "local")
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)

	part := gjson.Parse(`{"type":"tool-call","toolCallId":"call-1","toolName":"bash","input":{"cmd":"echo \ud83d"}}`)
	tc, ok, err := positAssistantToolCall(part)
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, jsontext.Value(tc.InputJSON).IsValid(), "InputJSON must be valid JSON: %s", tc.InputJSON)
	assert.Contains(t, tc.InputJSON, "\ufffd")

	// Damaged toolCallId values in lm-messages.jsonl must be rejected instead
	// of collapsing to duplicate U+FFFD IDs.
	convDir := t.TempDir()
	convFile := filepath.Join(convDir, positAssistantConversationFile)
	require.NoError(t, os.WriteFile(convFile, []byte(`{"schemaVersion":"3","root":{"id":"c1","timestamp":1700000000000},"messages":[{"id":"m1","isActive":true,"lmMessageIds":[1],"timestamp":1700000001000}]}`), 0o644))
	lmFile := filepath.Join(convDir, positAssistantLMMessagesFile)
	require.NoError(t, os.WriteFile(lmFile, []byte(
		`{"id":1,"message":{"role":"assistant","content":[`+
			`{"type":"tool-call","toolCallId":"c-\ud83d","toolName":"read","input":{"path":"a.go"}},`+
			`{"type":"tool-call","toolCallId":"c-\ud83e","toolName":"read","input":{"path":"b.go"}}`+
			`]}}`+"\n"), 0o644))
	_, _, _, err = parsePositAssistantConversation(t.Context(), positAssistantSource{Path: convFile, Project: "proj"}, "local")
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}
