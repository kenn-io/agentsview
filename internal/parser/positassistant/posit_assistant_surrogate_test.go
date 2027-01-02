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
	tc, ok := positAssistantToolCall(part)
	require.True(t, ok)
	assert.True(t, jsontext.Value(tc.InputJSON).IsValid(), "InputJSON must be valid JSON: %s", tc.InputJSON)
	assert.Contains(t, tc.InputJSON, "\ufffd")
}
