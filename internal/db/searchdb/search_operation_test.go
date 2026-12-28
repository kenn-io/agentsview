package searchdb

import (
	"encoding/json/v2"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestOperationPatchMatchesOnlyEditedFile(t *testing.T) {
	const patch = "*** Begin Patch\n*** Add File: a\n+first\n*** Add File: b\n+second\n*** End Patch"
	match := RegexMatcher(regexp.MustCompile("second"))
	for _, tc := range []struct{ tool, key string }{{"apply_patch", "input"}, {"apply_patch", "patchText"}, {"patch", "patchText"}} {
		input, err := json.Marshal(map[string]string{tc.key: patch})
		require.NoError(t, err)
		for _, path := range []string{"a", "b"} {
			body, err := json.Marshal(map[string]string{"input": string(input), "path": path})
			require.NoError(t, err)
			m := db.ContentMatch{ToolName: tc.tool}
			_, _, _, ok := match.Match(db.ContentSearchFilter{Operation: "write"}, &m, 1, string(body))
			assert.Equal(t, path == "b", ok, "%s %s %s", tc.tool, tc.key, path)
		}
	}
}

func TestOperationBodyFileChangeContainingPatch(t *testing.T) {
	input, err := json.Marshal(map[string]string{
		"path": "fixture.txt",
		"kind": "update",
		"diff": "+*** Begin Patch\n+fixture content",
	})
	require.NoError(t, err)
	body, err := json.Marshal(map[string]string{"input": string(input), "path": "fixture.txt"})
	require.NoError(t, err)

	m := db.ContentMatch{ToolName: "apply_patch"}
	got, _, _, ok := RegexMatcher(regexp.MustCompile("fixture content")).Match(db.ContentSearchFilter{Operation: "write"}, &m, 1, string(body))
	require.True(t, ok)
	assert.Equal(t, "fixture.txt", m.FilePath)
	assert.Contains(t, got, "+*** Begin Patch\n+fixture content")
}

func TestOperationLiteralsKeepTextJSONLeavesAlone(t *testing.T) {
	literals := []db.RegexText{{Text: "plain-text_1"}, {Text: `say "hi"`}, {Text: `C:\dir`}, {Text: "a/b"}, {Text: "<tag>"}, {Text: "tab\tstop"}, {Text: "café"}, {Text: "Folded", Fold: true}}
	got := OperationLiterals(db.ContentSearchFilter{Operation: "write"}, literals)
	assert.Equal(t, []db.RegexText{{Text: "plain-text_1", Decoded: true}, {Text: "say ", Decoded: true}, {Text: "dir", Decoded: true}, {Text: "tag", Decoded: true}, {Text: "tab", Decoded: true}, {Text: "stop", Decoded: true}, {Text: "caf", Decoded: true}, {Text: "Folded", Fold: true, Decoded: true}}, got)
	assert.Equal(t, literals, OperationLiterals(db.ContentSearchFilter{}, literals))
}

func TestOperationSearchFindsEscapedTextThroughIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "escaped", "proj", func(s *db.Session) { s.UserMessageCount = 2 })
	calls := []db.ToolCall{{ToolName: "Write", Category: "Write", InputJSON: `{"content":"\u006eeedle"}`, FilePath: "escaped.txt"}}
	for range 8 { // Enough other rows that search reads the index's candidates.
		calls = append(calls, db.ToolCall{ToolName: "Write", Category: "Write", InputJSON: `{"content":"other"}`})
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "escaped", []db.Message{{SessionID: "escaped", Role: "assistant", HasToolUse: true, ToolCalls: calls}}))

	f := db.ContentSearchFilter{Pattern: "needle", Operation: "write", Sources: []string{"tool_input"}, Limit: 10}
	candidates, err := coretest.TestSubstringCandidates(t, d.DB, t.Context(), f, []string{f.Pattern})
	require.NoError(t, err)
	require.NotEmpty(t, candidates.ToolInput.SQL, "the index must narrow this search")
	page, err := d.SearchContent(t.Context(), f)
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	assert.Equal(t, "escaped.txt", page.Matches[0].FilePath)
}
