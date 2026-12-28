package cursor

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestInferCursorSkillNameFromReadFile(t *testing.T) {
	t.Parallel()
	path := testkit.WriteTestSkill(t, "foo", "foo")

	_, _, toolCalls := extractAssistantContent(t.Context(), []string{
		"[Tool call] ReadFile",
		"  path=" + path,
	})

	require.Len(t, toolCalls, 1)
	assert.Equal(t, "ReadFile", toolCalls[0].ToolName)
	assert.Equal(t, "foo", toolCalls[0].SkillName)
}

func TestInferCursorSkillNameFromShellCommand(t *testing.T) {
	t.Parallel()
	path := testkit.WriteTestSkill(t, "foo", "foo")

	_, _, toolCalls := extractAssistantContent(t.Context(), []string{
		"[Tool call] Shell",
		"  command=cat " + path,
	})

	require.Len(t, toolCalls, 1)
	assert.Equal(t, "Shell", toolCalls[0].ToolName)
	assert.Equal(t, "foo", toolCalls[0].SkillName)
}

func TestInferCursorSkillNameIgnoresShellWriteCommand(t *testing.T) {
	t.Parallel()
	path := testkit.WriteTestSkill(t, "foo", "foo")

	_, _, toolCalls := extractAssistantContent(t.Context(), []string{
		"[Tool call] Shell",
		"  command=cp " + path + " /tmp/SKILL.md",
	})

	require.Len(t, toolCalls, 1)
	assert.Empty(t, toolCalls[0].SkillName)
}

func TestInferCursorSkillNameUsesFrontmatterName(t *testing.T) {
	t.Parallel()
	path := testkit.WriteTestSkill(t, "index", "data-analytics:index")

	_, _, toolCalls := extractAssistantContent(t.Context(), []string{
		"[Tool call] ReadFile",
		`  {"path":` + testkit.QuoteJSON(t, path) + `}`,
	})

	require.Len(t, toolCalls, 1)
	assert.Equal(t, "data-analytics:index", toolCalls[0].SkillName)
}

func TestInferCursorSkillNameIgnoresDiscoveryAndNonSkillPaths(t *testing.T) {
	path := testkit.WriteTestSkill(t, "foo", "foo")

	tests := []struct {
		name string
		line string
	}{
		{
			name: "glob discovery",
			line: "[Tool call] Glob\n  " +
				`{"target_directory":` + testkit.QuoteJSON(t, filepath.Dir(path)) +
				`,"glob_pattern":"**/SKILL.md"}`,
		},
		{
			name: "non skill path",
			line: `[Tool call] ReadFile
  path=` + filepath.Join(t.TempDir(), "README.md"),
		},
		{
			name: "empty input",
			line: "[Tool call] ReadFile",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, toolCalls := extractAssistantContent(t.Context(),
				splitTestLines(tt.line),
			)
			require.Len(t, toolCalls, 1)
			assert.Empty(t, toolCalls[0].SkillName)
		})
	}
}

func splitTestLines(s string) []string {
	return strings.Split(s, "\n")
}
