package parser

import (
	"encoding/json/jsontext"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestApplyPatchSectionRepeatedPath(t *testing.T) {
	t.Parallel()
	patch := "*** Begin Patch\n*** Delete File: a\n*** Add File: b\n+other\n*** Add File: a\n+replacement\n*** End Patch"
	assert.Equal(t, "*** Delete File: a\n*** Add File: a\n+replacement", ApplyPatchSection(patch, "a"))
}

func TestApplyPatchSection(t *testing.T) {
	t.Parallel()
	patch := "*** Begin Patch\n*** Update File: a\n-old a\n+new a\n*** Move to: moved\n*** Add File: b\n+new b\n*** End Patch"
	assert.Equal(t, []string{"a", "moved", "b"}, ExtractPatchedFiles(patch))
	assert.Equal(t, "*** Update File: a\n-old a\n+new a\n*** Move to: moved", ApplyPatchSection(patch, "a"))
	assert.Equal(t, "*** Update File: a\n-old a\n+new a\n*** Move to: moved", ApplyPatchSection(patch, "moved"))
	assert.Equal(t, "*** Add File: b\n+new b", ApplyPatchSection(patch, "b"))
	assert.Empty(t, ApplyPatchSection(patch, "missing"))
}

func TestPatchEditPaths(t *testing.T) {
	const input = `{"input":"*** Begin Patch\n*** Update File: a\n-old\n+new\n*** Delete File: b\n*** End Patch"}`
	want := []string{"a", "b"}
	assert.Equal(t, want, codexApplyPatchFiles(gjson.Parse(`{"arguments":`+strconv.Quote(input)+`}`)))
	part := openCodePartRow{data: `{"type":"tool","tool":"apply_patch","callID":"id","state":{"status":"completed","time":{"start":1000,"end":2000},"input":` + strings.Replace(input, "input", "patchText", 1) + `}}`}
	message, _ := buildOpenCodeMessage(t.Context(), 0, "msg", RoleAssistant, 1000, []openCodePartRow{part}, "")
	messages, _, _ := parseClineRawMessages(t.Context(), []clineRawMessage{
		{Role: "assistant", Content: []clineRawBlock{{Type: "tool_use", ID: "id", Name: "apply_patch", Input: jsontext.Value(input)}}},
		{Role: "user", Content: []clineRawBlock{{Type: "tool_result", ToolUseID: "id", Content: jsontext.Value(`"done"`)}}},
	}, "", "")
	require.Len(t, messages, 2)
	for _, msg := range []ParsedMessage{message, messages[0]} {
		require.Len(t, msg.ToolCalls, 2)
		for i, call := range msg.ToolCalls {
			assert.Equal(t, want[i], call.FilePath)
			assert.Equal(t, "id", call.ToolUseID)
			assert.Equal(t, "Edit", call.Category)
			require.NotEmpty(t, call.ResultEvents)
			assert.Equal(t, "completed", call.ResultEvents[len(call.ResultEvents)-1].Status)
		}
	}
}

func TestGooseEditorView(t *testing.T) {
	call, ok := gooseParseToolCall(t.Context(), gjson.Parse(`{"id":"read","toolCall":{"status":"success","value":{"name":"developer__text_editor","arguments":{"command":"view","path":"a.go"}}}}`))
	require.True(t, ok)
	assert.Equal(t, "Read", call.Category)
}
