package db

import (
	"encoding/json/v2"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOperationBodyFileChangeContainingPatch(t *testing.T) {
	input, err := json.Marshal(map[string]string{
		"path": "fixture.txt",
		"kind": "update",
		"diff": "+*** Begin Patch\n+fixture content",
	})
	require.NoError(t, err)
	body, err := json.Marshal(map[string]string{"input": string(input), "path": "fixture.txt"})
	require.NoError(t, err)

	m := ContentMatch{ToolName: "apply_patch"}
	got, _, _, ok := RegexMatcher(regexp.MustCompile("fixture content")).Match(ContentSearchFilter{Operation: "write"}, &m, 1, string(body))
	require.True(t, ok)
	assert.Equal(t, "fixture.txt", m.FilePath)
	assert.Contains(t, got, "+*** Begin Patch\n+fixture content")
}

func TestOperationLiteralsKeepTextJSONLeavesAlone(t *testing.T) {
	literals := []RegexText{{Text: "plain-text_1"}, {Text: `say "hi"`}, {Text: `C:\dir`}, {Text: "a/b"}, {Text: "<tag>"}, {Text: "tab\tstop"}, {Text: "café"}, {Text: "Folded", Fold: true}}
	got := OperationLiterals(ContentSearchFilter{Operation: "write"}, literals)
	assert.Equal(t, []RegexText{{Text: "plain-text_1"}, {Text: "say "}, {Text: "dir"}, {Text: "tag"}, {Text: "tab"}, {Text: "stop"}, {Text: "caf"}, {Text: "Folded", Fold: true}}, got)
	assert.Equal(t, literals, OperationLiterals(ContentSearchFilter{}, literals))
}
