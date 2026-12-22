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

	got, path, _, loc := OperationBody(string(body), "apply_patch", regexp.MustCompile("fixture content"))
	require.NotNil(t, loc)
	assert.Equal(t, "fixture.txt", path)
	assert.Contains(t, got, "+*** Begin Patch\n+fixture content")
}

func TestOperationLiteralsKeepTextJSONLeavesAlone(t *testing.T) {
	literals := []RegexText{{Text: "plain-text_1"}, {Text: `say "hi"`}, {Text: `C:\dir`}, {Text: "a/b"}, {Text: "<tag>"}, {Text: "tab\tstop"}, {Text: "café"}, {Text: "Folded", Fold: true}}
	got := OperationLiterals(ContentSearchFilter{Operation: "write"}, literals)
	assert.Equal(t, []RegexText{{Text: "plain-text_1"}, {Text: "say "}, {Text: "dir"}, {Text: "tag"}, {Text: "tab"}, {Text: "stop"}, {Text: "caf"}, {Text: "Folded", Fold: true}}, got)
	assert.Equal(t, literals, OperationLiterals(ContentSearchFilter{}, literals))
}
