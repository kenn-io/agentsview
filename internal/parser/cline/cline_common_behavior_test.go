package cline

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestClinePatchEditPaths(t *testing.T) {
	messages, _, _, err := parseClineRawMessages(t.Context(), []clineRawMessage{
		{Role: "assistant", Content: []clineRawBlock{{Type: "tool_use", ID: "id", Name: "apply_patch", Input: jsontext.Value(parsertest.PatchInput)}}},
		{Role: "user", Content: []clineRawBlock{{Type: "tool_result", ToolUseID: "id", Content: jsontext.Value(`"done"`)}}},
	}, "", "")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	parsertest.CheckPatchCalls(t, messages[0])
}
