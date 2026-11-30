package parser

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSkillResultCacheFrontmatterFallbackAndEnvelopes(t *testing.T) {
	nixWriteText := "/nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md/SKILL.md"
	nixBareHash := "/nix/store/k9258qyqyaq0dayx5mflzknlg07p7fjs/SKILL.md"

	plainFM := "---\nname: nix-deploy\ndescription: Deploy via Nix\n---\n# Deploy\n"
	codexExecFM := "Chunk ID: a1b2c3\nWall time: 0.01 seconds\nProcess exited with code 0\nOriginal token count: 42\nOutput:\n" + plainFM
	codexFinalFM := "Chunk ID: a1b2c3\nProcess exited with code 0\nFinal output:\n" + plainFM
	codexCustomFM := "Exit code: 0\nWall time: 0 seconds\nOutput:\n" + plainFM
	codexJSONFM := `{"output":"---\nname: nix-deploy\ndescription: test\n---\n","metadata":{"exit_code":0}}`
	claudeReadFM := "     1→---\n     2→name: nix-deploy\n     3→description: test\n     4→---\n     5→# Body\n"
	openCodeFileFM := "<file>\n00001| ---\n00002| name: nix-deploy\n00003| \n00004| ---\n</file>"
	openCodeXMLFM := "<path>" + nixWriteText + "</path>\n<type>file</type>\n<content>1: ---\n2: name: nix-deploy\n3: ---\n</content>"
	catNumFM := "     1\t---\n     2\tname: \"nix-deploy\"\n     3\t---\n"

	tests := []struct {
		name      string
		toolName  string
		inputJSON string
		result    string
		want      string
	}{
		{
			name:      "codex cat nix writeTextDir with Output header",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"cat ` + nixWriteText + `"}`,
			result:    codexExecFM,
			want:      "nix-deploy",
		},
		{
			name:      "codex cat nix bare hash with Final output header",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"cat ` + nixBareHash + `"}`,
			result:    codexFinalFM,
			want:      "nix-deploy",
		},
		{
			name:      "codex custom output envelope",
			toolName:  "shell_command",
			inputJSON: `{"command":"head -n 40 ` + nixWriteText + `"}`,
			result:    codexCustomFM,
			want:      "nix-deploy",
		},
		{
			name:      "codex legacy JSON output envelope",
			toolName:  "shell",
			inputJSON: `{"command":"cat ` + nixWriteText + `"}`,
			result:    codexJSONFM,
			want:      "nix-deploy",
		},
		{
			name:      "claude Read with 1-based arrow line numbers",
			toolName:  "Read",
			inputJSON: `{"file_path":"` + nixWriteText + `"}`,
			result:    claudeReadFM,
			want:      "nix-deploy",
		},
		{
			name:      "opencode read with file tag and pipe line numbers",
			toolName:  "read",
			inputJSON: `{"file_path":"` + nixWriteText + `"}`,
			result:    openCodeFileFM,
			want:      "nix-deploy",
		},
		{
			name:      "opencode read with path/type/content XML wrapper",
			toolName:  "read_file",
			inputJSON: `{"path":"` + nixWriteText + `"}`,
			result:    openCodeXMLFM,
			want:      "nix-deploy",
		},
		{
			name:      "cat -n with tab line numbers",
			toolName:  "bash",
			inputJSON: `{"command":"cat -n ` + nixWriteText + `"}`,
			result:    catNumFM,
			want:      "nix-deploy",
		},
		{
			name:      "sed 1,40p from line 1",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"sed -n '1,40p' ` + nixWriteText + `"}`,
			result:    codexExecFM,
			want:      "nix-deploy",
		},
		{
			name:      "cat piped to head preserves frontmatter",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"cat ` + nixWriteText + ` | head -n 40"}`,
			result:    codexExecFM,
			want:      "nix-deploy",
		},
		{
			name:      "cat piped to nl -ba preserves frontmatter",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"cat ` + nixWriteText + ` | nl -ba"}`,
			result:    catNumFM,
			want:      "nix-deploy",
		},
		{
			name:      "cd followed by cat preserves frontmatter",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"cd /work && cat ` + nixWriteText + `"}`,
			result:    codexExecFM,
			want:      "nix-deploy",
		},
		{
			name:      "assignment prefix followed by cd and cat preserves frontmatter",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"x=1; cd /work; cat ` + nixWriteText + `"}`,
			result:    codexExecFM,
			want:      "nix-deploy",
		},
		{
			name:      "stderr redirect does not block frontmatter",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"cat ` + nixWriteText + ` 2>/dev/null"}`,
			result:    codexExecFM,
			want:      "nix-deploy",
		},
		{
			name:      "unresolved single shell var read recovers from frontmatter",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"cat \"$p/SKILL.md\""}`,
			result:    codexExecFM,
			want:      "nix-deploy",
		},
		{
			name:      "truncated head frontmatter without closing delimiter still parses valid YAML",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"head -n 3 ` + nixWriteText + `"}`,
			result:    "---\nname: nix-deploy\ndescription: truncated here",
			want:      "nix-deploy",
		},
		{
			name:      "nested YAML name under metadata is skipped for top-level name",
			toolName:  "Read",
			inputJSON: `{"file_path":"` + nixWriteText + `"}`,
			result:    "---\nmetadata:\n  name: wrong-nested\nname: top-level-skill\n---\n",
			want:      "top-level-skill",
		},
		// Rejections:
		{
			name:      "codex non-zero exit code rejected",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"cat ` + nixWriteText + `"}`,
			result:    "Chunk ID: a\nProcess exited with code 1\nOutput:\n" + plainFM,
			want:      "",
		},
		{
			name:      "codex legacy JSON non-zero exit code rejected",
			toolName:  "shell",
			inputJSON: `{"command":"cat ` + nixWriteText + `"}`,
			result:    `{"output":"---\nname: nix-deploy\n---\n","metadata":{"exit_code":1}}`,
			want:      "",
		},
		{
			name:      "claude Read with offset > 1 rejected for frontmatter",
			toolName:  "Read",
			inputJSON: `{"file_path":"` + nixWriteText + `","offset":50}`,
			result:    "    50→---\n    51→name: fake-example\n    52→---\n",
			want:      "",
		},
		{
			name:      "line-numbered output starting past line 1 rejected even without offset param",
			toolName:  "Read",
			inputJSON: `{"file_path":"` + nixWriteText + `"}`,
			result:    "    50→---\n    51→name: fake-example\n    52→---\n",
			want:      "",
		},
		{
			name:      "for loop reading multiple skills rejected",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"for s in a b; do cat \"$P/$s/SKILL.md\"; done"}`,
			result:    codexExecFM,
			want:      "",
		},
		{
			name:      "glob path inside shell var rejected",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"cat \"$DIR/*/SKILL.md\""}`,
			result:    codexExecFM,
			want:      "",
		},
		{
			name:      "two distinct SKILL.md paths in one command rejected",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"cat ` + nixWriteText + ` ` + nixBareHash + `"}`,
			result:    codexExecFM,
			want:      "",
		},
		{
			name:      "non-skill file operand alongside SKILL.md rejects frontmatter",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"cat /tmp/other.md ` + nixWriteText + `"}`,
			result:    codexExecFM,
			want:      "",
		},
		{
			name:      "prior stdout-producing command rejects frontmatter",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"echo header; cat ` + nixWriteText + `"}`,
			result:    codexExecFM,
			want:      "",
		},
		{
			name:      "stdout redirect rejects frontmatter",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"cat ` + nixWriteText + ` > /tmp/out.md"}`,
			result:    codexExecFM,
			want:      "",
		},
		{
			name:      "cat piped to grep rejects frontmatter",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"cat ` + nixWriteText + ` | grep name"}`,
			result:    codexExecFM,
			want:      "",
		},
		{
			name:      "sed skipping line 1 rejects frontmatter",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"sed -n '50,80p' ` + nixWriteText + `"}`,
			result:    codexExecFM,
			want:      "",
		},
		{
			name:      "sed in-place edit rejected",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"sed -i 's/a/b/' ` + nixWriteText + `"}`,
			result:    codexExecFM,
			want:      "",
		},
		{
			name:      "grep rejected for frontmatter parsing",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"grep name ` + nixWriteText + `"}`,
			result:    codexExecFM,
			want:      "",
		},
		{
			name:      "tail rejected for frontmatter parsing",
			toolName:  "exec_command",
			inputJSON: `{"cmd":"tail -n 20 ` + nixWriteText + `"}`,
			result:    codexExecFM,
			want:      "",
		},
		{
			name:      "pi invalid skill URI never falls back to tool result",
			toolName:  "read",
			inputJSON: `{"path":"skill://0.3/references/SKILL.md"}`,
			result:    plainFM,
			want:      "",
		},
		{
			name:      "invalid frontmatter name rejected",
			toolName:  "Read",
			inputJSON: `{"file_path":"` + nixWriteText + `"}`,
			result:    "---\nname: 0.3\n---\n",
			want:      "",
		},
		{
			name:      "horizontal rule followed by prose is not frontmatter",
			toolName:  "Read",
			inputJSON: `{"file_path":"` + nixWriteText + `"}`,
			result:    "---\nThis is regular prose without a colon\nname: accidental\n",
			want:      "",
		},
		{
			name:      "non-read tool Write ignored",
			toolName:  "Write",
			inputJSON: `{"file_path":"` + nixWriteText + `"}`,
			result:    plainFM,
			want:      "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cache SkillResultCache
			assert.Equal(t, tt.want, cache.ResolveToolCall(tt.toolName, tt.inputJSON, tt.result))
		})
	}
}

func TestSkillResultCacheReusesConcretePathsAndNeverCachesShellVars(t *testing.T) {
	nixPath := "/nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md/SKILL.md"
	var cache SkillResultCache

	// First call parses frontmatter and caches the concrete Nix store path.
	assert.Equal(t, "nix-deploy", cache.ResolveToolCall(
		"exec_command",
		`{"cmd":"cat `+nixPath+`"}`,
		"Process exited with code 0\nOutput:\n---\nname: nix-deploy\n---\n",
	))
	assert.Equal(t, 1, cache.Len())

	// Follow-up grep, tail, sed 50,80p, and offset Read have no frontmatter
	// in their output, yet resolve via the per-session path cache.
	assert.Equal(t, "nix-deploy", cache.ResolveToolCall(
		"exec_command", `{"cmd":"grep usage `+nixPath+`"}`, "42:usage details",
	))
	assert.Equal(t, "nix-deploy", cache.ResolveToolCall(
		"exec_command", `{"cmd":"tail -n 20 `+nixPath+`"}`, "end of file",
	))
	assert.Equal(t, "nix-deploy", cache.ResolveToolCall(
		"exec_command", `{"cmd":"sed -n '50,80p' `+nixPath+`"}`, "middle of file",
	))
	assert.Equal(t, "nix-deploy", cache.ResolveToolCall(
		"Read", `{"file_path":"`+nixPath+`","offset":80}`, "80→middle",
	))
	assert.Equal(t, "nix-deploy", cache.LookupForToolCall(
		"exec_command", `{"cmd":"d=/nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md; grep usage \"$d/SKILL.md\""}`,
	))

	// Unresolved shell variables recover from their own output but are never
	// cached under "$p/SKILL.md" for later calls.
	assert.Equal(t, "dynamic-skill", cache.ResolveToolCall(
		"exec_command",
		`{"cmd":"cat \"$p/SKILL.md\""}`,
		"---\nname: dynamic-skill\n---\n",
	))
	assert.Equal(t, 1, cache.Len(), "unresolved shell path must not enter path cache")
	assert.Empty(t, cache.ResolveToolCall(
		"exec_command",
		`{"cmd":"cat \"$p/SKILL.md\""}`,
		"no frontmatter here",
	))
}

func TestBoundedSkillCacheEnforcesMaxEntries(t *testing.T) {
	c := boundedSkillCache{maxEntries: 3}
	for i := range 5 {
		c.store(fmt.Sprintf("/skills/s%d/SKILL.md", i), fmt.Sprintf("s%d", i))
	}
	assert.LessOrEqual(t, len(c.entries), 3)
	val, ok := c.load("/skills/s4/SKILL.md")
	assert.True(t, ok)
	assert.Equal(t, "s4", val)

	// Huge tool output past 64 KiB still stops cleanly without misparsing.
	huge := "---\ndescription: " + strings.Repeat("x", maxSkillFrontmatterSize) + "\nname: too-far\n---\n"
	assert.Empty(t, skillNameFromToolResult(huge))
}
