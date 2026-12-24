package parser

import (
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

func TestGooseEditorView(t *testing.T) {
	call, ok := gooseParseToolCall(t.Context(), gjson.Parse(`{"id":"read","toolCall":{"status":"success","value":{"name":"developer__text_editor","arguments":{"command":"view","path":"a.go"}}}}`))
	require.True(t, ok)
	assert.Equal(t, "Read", call.Category)
}
