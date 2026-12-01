package parser

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestHostedSkillInferenceKeepsNamesLexical(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parse func(*testing.T, context.Context, string) string
	}{
		{"claude", func(t *testing.T, ctx context.Context, path string) string {
			t.Helper()

			_, _, _, _, _, calls, _ := ExtractTextContent(ctx, gjson.Parse(
				`[{"type":"tool_use","id":"call-1","name":"Read","input":{"file_path":`+strconv.Quote(path)+`}}]`,
			))
			require.Len(t, calls, 1)
			return calls[0].SkillName
		}},
		{"goose", func(t *testing.T, ctx context.Context, path string) string {
			t.Helper()

			call, ok := gooseParseToolCall(ctx, gjson.Parse(
				`{"id":"call-1","toolCall":{"status":"success","value":{"name":"Read","arguments":{"file_path":`+strconv.Quote(path)+`}}}}`,
			))
			require.True(t, ok)
			return call.SkillName
		}},
		{"zcode", func(t *testing.T, ctx context.Context, path string) string {
			t.Helper()

			call, ok := zcodeParseToolCall(ctx, gjson.Parse(
				`{"id":"call-1","name":"Read","input":{"file_path":`+strconv.Quote(path)+`}}`,
			))
			require.True(t, ok)
			return call.SkillName
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTestSkill(t, "visible-folder", "server-only-frontmatter-name")
			// Populate the local cache first: hosted parsing must not expose
			// either freshly read frontmatter or a previous local lookup.
			assert.Equal(t, "server-only-frontmatter-name", tc.parse(t, t.Context(), path))
			assert.Equal(t, "visible-folder", tc.parse(t, WithoutFilesystemProjectDiscovery(t.Context()), path))
		})
	}
}

func TestInferCursorSkillNameFromReadFile(t *testing.T) {
	path := writeTestSkill(t, "foo", "foo")

	_, _, toolCalls := extractAssistantContent(t.Context(), []string{
		"[Tool call] ReadFile",
		"  path=" + path,
	})

	require.Len(t, toolCalls, 1)
	assert.Equal(t, "ReadFile", toolCalls[0].ToolName)
	assert.Equal(t, "foo", toolCalls[0].SkillName)
}

func TestInferCursorSkillNameFromShellCommand(t *testing.T) {
	path := writeTestSkill(t, "foo", "foo")

	_, _, toolCalls := extractAssistantContent(t.Context(), []string{
		"[Tool call] Shell",
		"  command=cat " + path,
	})

	require.Len(t, toolCalls, 1)
	assert.Equal(t, "Shell", toolCalls[0].ToolName)
	assert.Equal(t, "foo", toolCalls[0].SkillName)
}

func TestInferCursorSkillNameIgnoresShellWriteCommand(t *testing.T) {
	path := writeTestSkill(t, "foo", "foo")

	_, _, toolCalls := extractAssistantContent(t.Context(), []string{
		"[Tool call] Shell",
		"  command=cp " + path + " /tmp/SKILL.md",
	})

	require.Len(t, toolCalls, 1)
	assert.Empty(t, toolCalls[0].SkillName)
}

func TestInferCursorSkillNameUsesFrontmatterName(t *testing.T) {
	path := writeTestSkill(t, "index", "data-analytics:index")

	_, _, toolCalls := extractAssistantContent(t.Context(), []string{
		"[Tool call] ReadFile",
		`  {"path":` + quoteJSON(t, path) + `}`,
	})

	require.Len(t, toolCalls, 1)
	assert.Equal(t, "data-analytics:index", toolCalls[0].SkillName)
}

func TestInferCursorSkillNameIgnoresDiscoveryAndNonSkillPaths(t *testing.T) {
	path := writeTestSkill(t, "foo", "foo")

	tests := []struct {
		name string
		line string
	}{
		{
			name: "glob discovery",
			line: "[Tool call] Glob\n  " +
				`{"target_directory":` + quoteJSON(t, filepath.Dir(path)) +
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

func TestInferCodexSkillNameFromReadCommands(t *testing.T) {
	path := writeTestSkill(t, "foo", "foo")

	for _, cmd := range []string{
		"cat " + path,
		"sed -n '1,220p' " + path,
		"head -40 " + path,
		"tail -40 " + path,
		"rg name " + path,
		"grep name " + path,
		"cd /tmp && sed -n '1,220p' " + path,
	} {
		t.Run(cmd, func(t *testing.T) {
			got := inferCodexSkillName(t.Context(),
				"exec_command",
				`{"cmd":`+quoteJSON(t, cmd)+`}`,
			)
			assert.Equal(t, "foo", got)
		})
	}
}

func TestInferCodexSkillNameIgnoresWriteCommands(t *testing.T) {
	path := writeTestSkill(t, "foo", "foo")

	for _, cmd := range []string{
		"cp " + path + " /tmp/SKILL.md",
		"mv " + path + " /tmp/SKILL.md",
		"mkdir -p " + filepath.Dir(path),
		"git add " + path,
		"sed -i '' 's/a/b/' " + path,
		"sed -ni 's/a/b/' " + path,
		"sed -Ei 's/a/b/' " + path,
		"echo hi && sed -i '' 's/a/b/' " + path,
		"cat > " + path,
	} {
		t.Run(cmd, func(t *testing.T) {
			got := inferCodexSkillName(t.Context(),
				"exec_command",
				`{"cmd":`+quoteJSON(t, cmd)+`}`,
			)
			assert.Empty(t, got)
		})
	}
}

func TestInferCodexSkillNameMixedWriteThenRead(t *testing.T) {
	// A write segment earlier in the command must not suppress a real
	// skill read in a later segment; each segment is classified on its
	// own leading verb rather than rejecting the whole command.
	path := writeTestSkill(t, "foo", "data-analytics:foo")

	for _, cmd := range []string{
		"mkdir -p out && cat " + path,
		"git add -A && sed -n '1,40p' " + path,
		"touch marker; grep name " + path,
	} {
		t.Run(cmd, func(t *testing.T) {
			got := inferCodexSkillName(t.Context(),
				"exec_command",
				`{"cmd":`+quoteJSON(t, cmd)+`}`,
			)
			assert.Equal(t, "data-analytics:foo", got)
		})
	}
}

func TestInferCodexSkillNameIgnoresGlobDiscovery(t *testing.T) {
	for _, cmd := range []string{
		"rg --files -g '**/SKILL.md'",
		"cat **/SKILL.md",
		"sed -n '1,40p' skills/*/SKILL.md",
		"grep name skills/?ndex/SKILL.md",
		"head -40 skills/[ab]/SKILL.md",
	} {
		t.Run(cmd, func(t *testing.T) {
			got := inferCodexSkillName(t.Context(),
				"exec_command",
				`{"cmd":`+quoteJSON(t, cmd)+`}`,
			)
			assert.Empty(t, got)
		})
	}
}

func TestInferCodexSkillNameBareSkillFileWithWorkdir(t *testing.T) {
	path := writeTestSkill(t, "data-analytics", "data-analytics:index")
	workdir := filepath.Dir(path)

	got := inferCodexSkillName(t.Context(),
		"exec_command",
		`{"cmd":`+quoteJSON(t, "cat SKILL.md")+
			`,"workdir":`+quoteJSON(t, workdir)+`}`,
	)
	assert.Equal(t, "data-analytics:index", got)
}

func TestInferCodexSkillNameBareSkillFileUsesFallbackCwd(t *testing.T) {
	path := writeTestSkill(t, "data-analytics", "data-analytics:index")
	cwd := filepath.Dir(path)

	got := inferCodexSkillNameWithBase(t.Context(),
		"exec_command",
		`{"cmd":`+quoteJSON(t, "sed -n '1,40p' SKILL.md")+`}`,
		cwd,
	)
	assert.Equal(t, "data-analytics:index", got)
}

func TestInferCodexSkillNameBareSkillPatternWithoutFileIgnored(t *testing.T) {
	// "grep SKILL.md notes.txt" uses SKILL.md as a search pattern, not
	// a file. With a workdir that holds no SKILL.md the bare token must
	// not be resolved to the workdir name and miscounted as usage.
	workdir := t.TempDir()

	got := inferCodexSkillName(t.Context(),
		"exec_command",
		`{"cmd":`+quoteJSON(t, "grep SKILL.md notes.txt")+
			`,"workdir":`+quoteJSON(t, workdir)+`}`,
	)
	assert.Empty(t, got)
}

func TestInferCodexSkillNameBareSkillSearchPatternIgnoredEvenWithFile(t *testing.T) {
	// grep/rg take the search pattern as their first operand, so a bare
	// "SKILL.md" there is the pattern, not a file to read. It must not be
	// inferred even when the workdir holds a readable SKILL.md.
	path := writeTestSkill(t, "data-analytics", "data-analytics:index")
	workdir := filepath.Dir(path)

	for _, cmd := range []string{
		"grep SKILL.md notes.txt",
		"rg SKILL.md",
		"rg SKILL.md notes.txt",
		"rg -t md SKILL.md",            // SKILL.md is the pattern; md is -t's value
		"grep -A 3 SKILL.md notes.txt", // SKILL.md is the pattern; 3 is -A's value
		"grep -e SKILL.md notes.txt",   // SKILL.md is the -e pattern value
	} {
		t.Run(cmd, func(t *testing.T) {
			got := inferCodexSkillName(t.Context(),
				"exec_command",
				`{"cmd":`+quoteJSON(t, cmd)+
					`,"workdir":`+quoteJSON(t, workdir)+`}`,
			)
			assert.Empty(t, got)
		})
	}
}

func TestInferCodexSkillNameSearchCommandReadsFileOperand(t *testing.T) {
	// When a pattern precedes SKILL.md (or -e/-f supplies the pattern),
	// SKILL.md is a file operand and a workdir-local read is inferred.
	path := writeTestSkill(t, "data-analytics", "data-analytics:index")
	workdir := filepath.Dir(path)

	for _, cmd := range []string{
		"grep name SKILL.md",
		"rg pattern SKILL.md",
		"cat SKILL.md | grep name",
		"grep -e foo SKILL.md",
		"grep -i name SKILL.md",
	} {
		t.Run(cmd, func(t *testing.T) {
			got := inferCodexSkillName(t.Context(),
				"exec_command",
				`{"cmd":`+quoteJSON(t, cmd)+
					`,"workdir":`+quoteJSON(t, workdir)+`}`,
			)
			assert.Equal(t, "data-analytics:index", got)
		})
	}
}

func TestInferCodexSkillNameSearchQuotedPatternIgnored(t *testing.T) {
	// A quoted multi-word search pattern containing SKILL.md must not be
	// split into fields and read as a file, even with a workdir SKILL.md.
	path := writeTestSkill(t, "data-analytics", "data-analytics:index")
	workdir := filepath.Dir(path)

	for _, cmd := range []string{
		`grep "foo SKILL.md" notes.txt`,
		`rg 'see SKILL.md for details'`,
		`grep -e "read the SKILL.md" notes.txt`,
	} {
		t.Run(cmd, func(t *testing.T) {
			got := inferCodexSkillName(t.Context(),
				"exec_command",
				`{"cmd":`+quoteJSON(t, cmd)+
					`,"workdir":`+quoteJSON(t, workdir)+`}`,
			)
			assert.Empty(t, got)
		})
	}
}

func TestInferCodexSkillNameIgnoresNonReadSegments(t *testing.T) {
	// A read command elsewhere in the line must not let SKILL.md in an
	// unrelated segment (echo, ls, ...) be inferred as a read.
	path := writeTestSkill(t, "data-analytics", "data-analytics:index")
	workdir := filepath.Dir(path)

	for _, cmd := range []string{
		"grep foo notes.txt && echo SKILL.md",
		"cat notes.txt && echo see SKILL.md",
		"grep foo notes.txt; ls SKILL.md",
	} {
		t.Run(cmd, func(t *testing.T) {
			got := inferCodexSkillName(t.Context(),
				"exec_command",
				`{"cmd":`+quoteJSON(t, cmd)+
					`,"workdir":`+quoteJSON(t, workdir)+`}`,
			)
			assert.Empty(t, got)
		})
	}
}

func TestInferCodexSkillNameIgnoresRedirectTargets(t *testing.T) {
	// A redirect destination (>, >>, 2> ...) is written, not read, so a
	// SKILL.md target must not be inferred even with a workdir file. The
	// operator may be attached to the target (>SKILL.md) or to the source
	// token (file>), so whitespace around it cannot be relied upon.
	path := writeTestSkill(t, "data-analytics", "data-analytics:index")
	workdir := filepath.Dir(path)

	for _, cmd := range []string{
		"cat foo > SKILL.md",
		"grep name file > SKILL.md",
		"cat foo >> SKILL.md",
		"cat foo 2> SKILL.md",
		"cat foo >SKILL.md",
		"cat foo >>SKILL.md",
		"cat file> SKILL.md",
		"grep name file 2>SKILL.md",
		"cat foo >skills/data-analytics/SKILL.md",
	} {
		t.Run(cmd, func(t *testing.T) {
			got := inferCodexSkillName(t.Context(),
				"exec_command",
				`{"cmd":`+quoteJSON(t, cmd)+
					`,"workdir":`+quoteJSON(t, workdir)+`}`,
			)
			assert.Empty(t, got)
		})
	}
}

func TestInferCodexSkillNameReadsFileDespiteQuotedRedirectChar(t *testing.T) {
	// A quoted ">" is a literal search pattern, not a redirect operator,
	// so the SKILL.md file operand is still read.
	path := writeTestSkill(t, "data-analytics", "data-analytics:index")

	got := inferCodexSkillName(t.Context(),
		"exec_command",
		`{"cmd":`+quoteJSON(t, `grep ">" `+path)+`}`,
	)
	assert.Equal(t, "data-analytics:index", got)
}

func TestInferCodexSkillNameReadsSourceDespiteRedirect(t *testing.T) {
	// SKILL.md is the input being read; output is redirected elsewhere,
	// so the read is still inferred.
	path := writeTestSkill(t, "data-analytics", "data-analytics:index")

	got := inferCodexSkillName(t.Context(),
		"exec_command",
		`{"cmd":`+quoteJSON(t, "cat "+path+" > out.txt")+`}`,
	)
	assert.Equal(t, "data-analytics:index", got)
}

func TestInferCodexSkillNameSearchCommandStillReadsPathOperand(t *testing.T) {
	// A path-qualified SKILL.md operand to grep/rg is a real file read
	// (the pattern is a separate token), so it is still inferred.
	path := writeTestSkill(t, "data-analytics", "data-analytics:index")

	got := inferCodexSkillName(t.Context(),
		"exec_command",
		`{"cmd":`+quoteJSON(t, "grep name "+path)+`}`,
	)
	assert.Equal(t, "data-analytics:index", got)
}

func TestParseCodexSessionInfersSkillName(t *testing.T) {
	path := writeTestSkill(t, "index", "data-analytics:index")
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("skill-read", "/tmp", "user", tsEarly),
		testjsonl.CodexMsgJSON("user", "use the dashboard skill", tsEarlyS1),
		testjsonl.CodexFunctionCallArgsJSON("exec_command", map[string]any{
			"cmd": "sed -n '1,220p' '" + path + "'",
		}, tsEarlyS5),
	)

	_, msgs := runCodexParserTest(t, "skill-read.jsonl", content, false)

	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "data-analytics:index", msgs[1].ToolCalls[0].SkillName)
}

func TestParseCodexSessionInfersSkillNameFromSessionCwd(t *testing.T) {
	path := writeTestSkill(t, "index", "data-analytics:index")
	cwd := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("skill-read", cwd, "user", tsEarly),
		testjsonl.CodexMsgJSON("user", "use the dashboard skill", tsEarlyS1),
		testjsonl.CodexFunctionCallArgsJSON("exec_command", map[string]any{
			"cmd": "sed -n '1,220p' skills/index/SKILL.md",
		}, tsEarlyS5),
	)

	_, msgs := runCodexParserTest(t, "skill-read.jsonl", content, false)

	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "data-analytics:index", msgs[1].ToolCalls[0].SkillName)
}

func TestParseCodexSessionFromInfersSkillNameFromSeededCwd(t *testing.T) {
	path := writeTestSkill(t, "index", "data-analytics:index")
	cwd := filepath.Dir(filepath.Dir(filepath.Dir(path)))

	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("inc-skill", cwd, "codex_cli_rs", tsEarly),
		testjsonl.CodexMsgJSON("user", "use the dashboard skill", tsEarlyS1),
	)
	file := createTestFile(t, "incremental-skill.jsonl", initial)
	_, msgs, err := parseCodexTestSession(t, file, "local", false)
	require.NoError(t, err)

	info, err := os.Stat(file)
	require.NoError(t, err)
	offset := info.Size()

	appended := testjsonl.CodexFunctionCallArgsJSON(
		"exec_command", map[string]any{
			"cmd": "sed -n '1,220p' skills/index/SKILL.md",
		}, tsLateS5)
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	newMsgs, _, _, err := parseCodexTestSessionFrom(t, file, offset, len(msgs), false)
	require.NoError(t, err)
	require.Len(t, newMsgs, 1)
	require.Len(t, newMsgs[0].ToolCalls, 1)
	assert.Equal(t, "data-analytics:index", newMsgs[0].ToolCalls[0].SkillName)
}

func TestExtractTextContentInfersCursorJSONLSkillName(t *testing.T) {
	path := writeTestSkill(t, "planning-and-task-breakdown", "planning-and-task-breakdown")
	content := gjson.Parse(
		`[{"type":"tool_use","id":"tu_read","name":"Read","input":{"path":` +
			quoteJSON(t, path) + `}}]`,
	)

	_, _, _, _, _, toolCalls, _ := ExtractTextContent(t.Context(), content)

	require.Len(t, toolCalls, 1)
	assert.Equal(t, "Read", toolCalls[0].ToolName)
	assert.Equal(t, "planning-and-task-breakdown", toolCalls[0].SkillName)
}

func TestExtractTextContentInfersCursorJSONLSkillNameFromFrontmatter(t *testing.T) {
	path := writeTestSkill(t, "index", "data-analytics:index")
	content := gjson.Parse(
		`[{"type":"tool_use","id":"tu_read_file","name":"ReadFile","input":{"path":` +
			quoteJSON(t, path) + `}}]`,
	)

	_, _, _, _, _, toolCalls, _ := ExtractTextContent(t.Context(), content)

	require.Len(t, toolCalls, 1)
	assert.Equal(t, "ReadFile", toolCalls[0].ToolName)
	assert.Equal(t, "data-analytics:index", toolCalls[0].SkillName)
}

func TestExtractTextContentInfersSkillNameFromPathWithSpaces(t *testing.T) {
	path := writeTestSkill(t, "my index", "data-analytics:index")
	require.Contains(t, path, " ")

	content := gjson.Parse(
		`[{"type":"tool_use","id":"tu_read","name":"Read","input":{"path":` +
			quoteJSON(t, path) + `}}]`,
	)

	_, _, _, _, _, toolCalls, _ := ExtractTextContent(t.Context(), content)

	require.Len(t, toolCalls, 1)
	assert.Equal(t, "data-analytics:index", toolCalls[0].SkillName)
}

func TestExtractTextContentInfersCursorJSONLSkillNameFromShellRead(t *testing.T) {
	path := writeTestSkill(t, "qa", "qa")
	content := gjson.Parse(
		`[{"type":"tool_use","id":"tu_shell","name":"Shell","input":{"command":` +
			quoteJSON(t, "cd /tmp && sed -n '1,120p' "+path) + `}}]`,
	)

	_, _, _, _, _, toolCalls, _ := ExtractTextContent(t.Context(), content)

	require.Len(t, toolCalls, 1)
	assert.Equal(t, "Shell", toolCalls[0].ToolName)
	assert.Equal(t, "qa", toolCalls[0].SkillName)
}

func TestExtractTextContentDoesNotInferCursorJSONLNonUsage(t *testing.T) {
	path := writeTestSkill(t, "foo", "foo")
	templatePath := filepath.Join(t.TempDir(), "SKILL.md.tmpl")
	require.NoError(t, os.WriteFile(templatePath, []byte("template"), 0o644))

	tests := []struct {
		name     string
		toolName string
		input    string
	}{
		{
			name:     "glob discovery",
			toolName: "Glob",
			input:    `{"glob_pattern":"**/SKILL.md"}`,
		},
		{
			name:     "write skill file",
			toolName: "Write",
			input:    `{"path":` + quoteJSON(t, path) + `,"contents":"---"}`,
		},
		{
			name:     "str replace skill file",
			toolName: "StrReplace",
			input:    `{"path":` + quoteJSON(t, path) + `,"old_string":"a","new_string":"b"}`,
		},
		{
			name:     "apply patch skill file",
			toolName: "ApplyPatch",
			input:    `{"path":` + quoteJSON(t, path) + `,"patch":"*** Begin Patch"}`,
		},
		{
			name:     "template file",
			toolName: "Read",
			input:    `{"path":` + quoteJSON(t, templatePath) + `}`,
		},
		{
			name:     "shell write command",
			toolName: "Shell",
			input:    `{"command":` + quoteJSON(t, "cp "+path+" /tmp/SKILL.md") + `}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := gjson.Parse(
				`[{"type":"tool_use","id":"tu","name":` +
					quoteJSON(t, tt.toolName) + `,"input":` + tt.input + `}]`,
			)

			_, _, _, _, _, toolCalls, _ := ExtractTextContent(t.Context(), content)

			require.Len(t, toolCalls, 1)
			assert.Empty(t, toolCalls[0].SkillName)
		})
	}
}

func TestInferCodexSkillNameResolvesRelativePathAgainstWorkdir(t *testing.T) {
	path := writeTestSkill(t, "index", "data-analytics:index")
	workdir := filepath.Dir(filepath.Dir(filepath.Dir(path)))

	got := inferCodexSkillName(t.Context(),
		"exec_command",
		`{"cmd":`+quoteJSON(t, "sed -n '1,220p' skills/index/SKILL.md")+
			`,"workdir":`+quoteJSON(t, workdir)+`}`,
	)

	assert.Equal(t, "data-analytics:index", got)
}

func TestInferCodexSkillNameWorkdirOverridesFallbackBase(t *testing.T) {
	path := writeTestSkill(t, "index", "data-analytics:index")
	workdir := filepath.Dir(filepath.Dir(filepath.Dir(path)))

	got := inferCodexSkillNameWithBase(t.Context(),
		"exec_command",
		`{"cmd":`+quoteJSON(t, "cat skills/index/SKILL.md")+
			`,"workdir":`+quoteJSON(t, workdir)+`}`,
		"/nonexistent/fallback",
	)

	assert.Equal(t, "data-analytics:index", got)
}

func TestInferCodexSkillNameUsesFallbackBaseWhenNoWorkdir(t *testing.T) {
	path := writeTestSkill(t, "index", "data-analytics:index")
	fallback := filepath.Dir(filepath.Dir(filepath.Dir(path)))

	got := inferCodexSkillNameWithBase(t.Context(),
		"exec_command",
		`{"cmd":`+quoteJSON(t, "cat skills/index/SKILL.md")+`}`,
		fallback,
	)

	assert.Equal(t, "data-analytics:index", got)
}

func TestInferCodexSkillNameRelativePathNoWorkdirUsesParentFallback(t *testing.T) {
	// Frontmatter name ("data-analytics:index") differs from the
	// parent dir ("index"). Without a workdir the relative path
	// cannot be resolved, so the frontmatter read is skipped and
	// the parent-dir fallback is used instead of reading an
	// unrelated SKILL.md under the process cwd.
	writeTestSkill(t, "index", "data-analytics:index")

	got := inferCodexSkillName(t.Context(),
		"exec_command",
		`{"cmd":`+quoteJSON(t, "cat skills/index/SKILL.md")+`}`,
	)

	assert.Equal(t, "index", got)
}

func TestExpandSkillHome(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)

	tests := []struct {
		name string
		in   string
		want string
	}{
		{"bare tilde", "~", home},
		{
			"tilde slash", "~/.claude/skills/foo/SKILL.md",
			filepath.Join(home, ".claude/skills/foo/SKILL.md"),
		},
		{"absolute unchanged", "/abs/SKILL.md", "/abs/SKILL.md"},
		{"relative unchanged", "skills/foo/SKILL.md", "skills/foo/SKILL.md"},
		{"tilde user not expanded", "~bob/SKILL.md", "~bob/SKILL.md"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, expandSkillHome(tt.in))
		})
	}
}

func TestResolveSkillPath(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	absSkillPath := filepath.Join(t.TempDir(), "a", "b", "SKILL.md")
	baseDir := filepath.Join(t.TempDir(), "repo")
	relativeSkillPath := filepath.Join("s", "SKILL.md")

	tests := []struct {
		name         string
		path         string
		baseDir      string
		wantPath     string
		wantReadable bool
	}{
		{"absolute", absSkillPath, "", absSkillPath, true},
		{
			"tilde expands", "~/s/SKILL.md", "",
			filepath.Join(home, "s/SKILL.md"), true,
		},
		{
			"relative joined to base", relativeSkillPath, baseDir,
			filepath.Join(baseDir, relativeSkillPath), true,
		},
		{"relative no base", relativeSkillPath, "", relativeSkillPath, false},
		{
			"relative with relative base", relativeSkillPath, "rel",
			relativeSkillPath, false,
		},
		{
			"tilde base expands", relativeSkillPath, "~/repo",
			filepath.Join(home, "repo", relativeSkillPath), true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotPath, gotReadable := resolveSkillPath(tt.path, tt.baseDir)
			assert.Equal(t, tt.wantPath, gotPath)
			assert.Equal(t, tt.wantReadable, gotReadable)
		})
	}
}

func TestSkillNameFromFrontmatterBoundsReadSize(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "huge")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "SKILL.md")
	// Frontmatter terminator sits past the read cap, so the name
	// cannot be parsed and resolution falls back to the parent dir.
	var sb strings.Builder
	sb.WriteString("---\n")
	sb.WriteString("description: ")
	sb.WriteString(strings.Repeat("x", maxSkillFrontmatterSize))
	sb.WriteString("\nname: too-far\n---\n")
	require.NoError(t, os.WriteFile(path, []byte(sb.String()), 0o644))

	assert.Equal(t, "huge", skillNameFromPath(t.Context(), path, ""))
}

func TestInferSkillNameShellCommandsAndNixStore(t *testing.T) {
	tests := []struct {
		name string
		cmd  string
		want string
	}{
		{
			name: "simple variable assignment substituted",
			cmd:  "d=~/.claude/plugins/cache/x/kenn/0.2.29/skills/scrub-private-data; cat $d/SKILL.md",
			want: "scrub-private-data",
		},
		{
			name: "braced variable assignment substituted",
			cmd:  "d=/a/b/foo; cat ${d}/SKILL.md",
			want: "foo",
		},
		{
			name: "double-quoted variable assignment substituted",
			cmd:  `d="/a/b/foo"; cat "$d/SKILL.md"`,
			want: "foo",
		},
		{
			name: "leading AND variable assignment substituted",
			cmd:  "d=/a/b/foo && cat $d/SKILL.md",
			want: "foo",
		},
		{
			name: "pipeline after pure assignment prefix substituted",
			cmd:  `d=/a/b/foo; cat "$d/SKILL.md" | head -n 20`,
			want: "foo",
		},
		{
			name: "newline-separated variable assignment substituted",
			cmd:  "d=/a/b/foo\ncat $d/SKILL.md",
			want: "foo",
		},
		{
			name: "chained variable assignment substituted",
			cmd:  "base=/a/b; d=$base/foo; cat $d/SKILL.md",
			want: "foo",
		},
		{
			name: "single-quoted variable stays unresolved",
			cmd:  "d=/a/b/foo; cat '$d/SKILL.md'",
			want: "",
		},
		{
			name: "variable overwritten by command substitution rejected",
			cmd:  "d=/a/b/foo; d=$(ls /skills); cat $d/SKILL.md",
			want: "",
		},
		{
			name: "variable overwritten by loop header rejected",
			cmd:  "d=/a/b/foo; for d in x y; do echo $d; cat $d/SKILL.md; done",
			want: "",
		},
		{
			name: "unset variable rejected",
			cmd:  "d=/a/b/foo; unset d; cat $d/SKILL.md",
			want: "",
		},
		{
			name: "unresolved $s rejected",
			cmd:  "cat $s/SKILL.md",
			want: "",
		},
		{
			name: "unresolved $d rejected",
			cmd:  "cat $d/SKILL.md",
			want: "",
		},
		{
			name: "unresolved $D rejected",
			cmd:  "cat $D/SKILL.md",
			want: "",
		},
		{
			name: "unresolved $p rejected",
			cmd:  "cat $p/SKILL.md",
			want: "",
		},
		{
			name: "for loop variable rejected",
			cmd:  "for s in a b; do cat $P/$s/SKILL.md; done",
			want: "",
		},
		{
			name: "for loop variable in separate segment rejected",
			cmd:  "P=/skills; for s in a b; do echo $s; cat $P/$s/SKILL.md; done",
			want: "",
		},
		{
			name: "partial variable interpolation rejected",
			cmd:  "cat $P/principle-$s/SKILL.md",
			want: "",
		},
		{
			name: "partial variable interpolation with assigned base rejected",
			cmd:  "P=/skills; cat $P/principle-$s/SKILL.md",
			want: "",
		},
		{
			name: "braced unresolved variable rejected",
			cmd:  "cat ${SKILL_DIR}/SKILL.md",
			want: "",
		},
		{
			name: "quoted command substitution pipe rejected",
			cmd:  `cat "$(ls /skills | head -1)/SKILL.md"`,
			want: "",
		},
		{
			name: "quoted command substitution before literal skill dir",
			cmd:  `cat "$(ls /skills | head -n 1)/foo/SKILL.md"`,
			want: "foo",
		},
		{
			name: "unquoted command substitution rejected",
			cmd:  "cat $(ls /skills | head -1)/SKILL.md",
			want: "",
		},
		{
			name: "unquoted command substitution before literal skill dir",
			cmd:  "cat $(ls /skills | head -1)/foo/SKILL.md",
			want: "foo",
		},
		{
			name: "backtick command substitution rejected",
			cmd:  "cat `ls /skills | head -1`/SKILL.md",
			want: "",
		},
		{
			name: "backtick command substitution before literal skill dir",
			cmd:  "cat `ls /skills | head -1`/foo/SKILL.md",
			want: "foo",
		},
		{
			name: "unresolved HOME before literal skill dir",
			cmd:  "cat $HOME/.claude/skills/foo/SKILL.md",
			want: "foo",
		},
		{
			name: "quoted braced variable before literal skill dir",
			cmd:  `cat "${CODEX_HOME}/skills/foo/SKILL.md"`,
			want: "foo",
		},
		{
			name: "root variable cleared by an earlier command",
			cmd:  "S=/src/skills; gh pr view 60; sed -n 26,32p $S/skills/foo/SKILL.md",
			want: "foo",
		},
		{
			name: "bare version 0.3 rejected",
			cmd:  "cat /skills/0.3/SKILL.md",
			want: "",
		},
		{
			name: "bare version 1.2.3 rejected",
			cmd:  "cat /skills/1.2.3/SKILL.md",
			want: "",
		},
		{
			name: "nix store writeTextDir SKILL.md rejected",
			cmd:  "cat /nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md/SKILL.md",
			want: "",
		},
		{
			name: "nix store named dir strips mistyped hash",
			cmd:  "cat /nix/store/zvn44cry56jxg9lqb6b9jb6cdwkbk9-hm_sqlopt/SKILL.md",
			want: "hm_sqlopt",
		},
		{
			name: "nix store bare hash rejected",
			cmd:  "cat /nix/store/k9258qyqyaq0dayx5mflzknlg07p7fjs/SKILL.md",
			want: "",
		},
		{
			name: "nix store empty rest after dash rejected",
			cmd:  "cat /nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-/SKILL.md",
			want: "",
		},
		{
			name: "nix store bare version rest rejected",
			cmd:  "cat /nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-0.3/SKILL.md",
			want: "",
		},
		{
			name: "nix store nested skill directory preserved",
			cmd:  "cat /nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-my-pkg/skills/foo/SKILL.md",
			want: "foo",
		},
		{
			name: "leading dot directory rejected",
			cmd:  "cat /skills/.hidden/SKILL.md",
			want: "",
		},
		{
			name: "leading dash directory rejected",
			cmd:  "cat /skills/-bad/SKILL.md",
			want: "",
		},
		{
			name: "leading underscore directory rejected",
			cmd:  "cat /skills/_bad/SKILL.md",
			want: "",
		},
		{
			name: "space in directory rejected",
			cmd:  `cat "/skills/has space/SKILL.md"`,
			want: "",
		},
		{
			name: "valid alphanumeric and punctuation names kept",
			cmd:  "cat /skills/python3.11/SKILL.md",
			want: "python3.11",
		},
		{
			name: "leading digit skill name kept",
			cmd:  "cat /skills/2fa/SKILL.md",
			want: "2fa",
		},
		{
			name: "conditional OR assignment clears tracked bindings",
			cmd:  `d=/skills/old; true || d=/skills/new; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "conditional AND assignment after general command clears tracked bindings",
			cmd:  `d=/skills/old; false && d=/skills/new; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "conditional AND chain after non-assignment does not guess",
			cmd:  `test -d /skills && d=/skills/new && cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "pipeline clears tracked bindings",
			cmd:  `d=/skills/old; d=/skills/new | cat; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "pipeline assignment on unset variable does not persist",
			cmd:  `d=/skills/new | cat; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "background assignment clears tracked bindings",
			cmd:  `d=/skills/old; d=/skills/new & cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "background AND list clears tracked bindings",
			cmd:  `d=/skills/old; d=/skills/new && : & cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "background assignment on unset variable does not persist",
			cmd:  `d=/skills/new & cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "subshell clears tracked bindings",
			cmd:  `d=/skills/old; (true; d=/skills/new; true); cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "conditional brace group clears tracked bindings",
			cmd:  `d=/skills/old; false && { true; d=/skills/new; }; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "compound redirection side effect clears tracked bindings",
			cmd:  `d=/skills/old; { cat "$d/SKILL.md"; } >"$((d=1))"`,
			want: "",
		},
		{
			name: "newline after AND clears tracked bindings",
			cmd:  "d=/skills/old; false &&\nd=/skills/new; cat \"$d/SKILL.md\"",
			want: "",
		},
		{
			name: "indexed array assignment clears tracked bindings",
			cmd:  `d=/skills/old; d[0]=/skills/new; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "multi-element array assignment clears tracked bindings",
			cmd:  `d=/skills/old; d=(/skills/new /skills/other); cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "if statement clears tracked bindings",
			cmd:  `d=/skills/old; if d=/skills/new; then :; fi; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "unset in conditional if body clears tracked bindings",
			cmd:  `d=/skills/old; if true; then unset d; fi; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "nested if inside then clears tracked bindings",
			cmd:  `d=/skills/old; if false; then if true; then :; fi; d=/skills/new; fi; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "function call clears tracked bindings",
			cmd:  `d=/skills/old; f() { :; d=/skills/new; }; f; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "command substitution assignment clears tracked bindings",
			cmd:  `d=/skills/old; x=$(false) && d=/skills/new; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "failing self command substitution before AND leaves binding unresolved",
			cmd:  `d=$(false) && d=/skills/new; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "empty quoted heredoc delimiter skips body",
			cmd:  "tee run.sh <<''\ncat /skills/foo/SKILL.md\n\n",
			want: "",
		},
		{
			name: "empty quoted heredoc delimiter resumes after blank terminator",
			cmd:  "tee run.sh <<''\ncat /skills/foo/SKILL.md\n\ncat /skills/bar/SKILL.md",
			want: "bar",
		},
		{
			name: "declaration builtins do not guess across mutations",
			cmd:  `d=/skills/old; export d=/skills/new d+=suffix; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "invalid export flag does not attribute new value",
			cmd:  `d=/skills/old; export -Z d=/skills/new; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "declaration with arithmetic side effect does not attribute stale value",
			cmd:  `d=/skills/old; export x=$((d=1)) p=$d; cat "$p/SKILL.md"`,
			want: "",
		},
		{
			name: "heredoc delimiter with embedded hash ignores body",
			cmd:  "tee script <<EOF#tag\ncat /skills/foo/SKILL.md\nEOF\ncat /skills/bar/SKILL.md\nEOF#tag",
			want: "",
		},
		{
			name: "heredoc delimiter with embedded hash resumes after exact match",
			cmd:  "tee script <<EOF#tag\ncat /skills/foo/SKILL.md\nEOF#tag\ncat /skills/bar/SKILL.md",
			want: "bar",
		},
		{
			name: "double-quoted heredoc delimiter skips body and resumes",
			cmd:  "tee script <<\"EOF\"\ncat /skills/foo/SKILL.md\nEOF\ncat /skills/bar/SKILL.md",
			want: "bar",
		},
		{
			name: "double-quoted heredoc delimiter with escaped quote fails closed on body",
			cmd:  "tee script <<\"E\\\"OF\"\ncat /skills/foo/SKILL.md\nE\"OF",
			want: "",
		},
		{
			name: "heredoc delimiter path is not a file operand",
			cmd:  "cat << '/skills/foo/SKILL.md'\nhello\n/skills/foo/SKILL.md",
			want: "",
		},
		{
			name: "here-string path is not a file operand",
			cmd:  `cat <<< /skills/foo/SKILL.md`,
			want: "",
		},
		{
			name: "input file redirection is inferred",
			cmd:  `cat < /skills/foo/SKILL.md`,
			want: "foo",
		},
		{
			name: "dynamic unset clears tracked bindings",
			cmd:  `d=/skills/old; n=d; unset "$n"; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "arithmetic left shift is not treated as heredoc",
			cmd:  "(( bits = 1 << 2 ))\ncat /skills/foo/SKILL.md",
			want: "foo",
		},
		{
			name: "indexed arithmetic mutation clears tracked bindings",
			cmd:  `d=/skills/old; ((d[0]=1)); cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "earlier complete read line retained before later syntax error",
			cmd:  "cat /skills/foo/SKILL.md\n)",
			want: "foo",
		},
		{
			name: "assignment-only AND chain preserves bindings for following read",
			cmd:  `base=/skills && d=$base/foo; cat "$d/SKILL.md"`,
			want: "foo",
		},
		{
			name: "prefix binding resolves read starting an AND chain",
			cmd:  `d=/skills/foo; cat "$d/SKILL.md" && true`,
			want: "foo",
		},
		{
			name: "pipeline after assignment prefix retains literal read in env-prefixed stage",
			cmd:  `x=1; printf '' | LC_ALL=C cat /skills/foo/SKILL.md`,
			want: "foo",
		},
		{
			name: "unknown simple param assignment keeps unrelated bindings",
			cmd:  `d=/skills/foo; x=$HOME; cat "$d/SKILL.md"`,
			want: "foo",
		},
		{
			name: "unknown simple param assignment in AND chain allows subsequent assignment",
			cmd:  `x=$HOME && d=/skills/foo; cat "$d/SKILL.md"`,
			want: "foo",
		},
		{
			name: "unknown simple param assignment invalidates its own target",
			cmd:  `d=/skills/foo; d=$HOME; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "parameter slice arithmetic mutation clears tracked bindings",
			cmd:  `s=abc; d=/skills/old; x=${s: d=1}; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "parameter index arithmetic mutation clears tracked bindings",
			cmd:  `d=/skills/foo; x=${BASH_VERSINFO[d=0]}; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "readonly bash variable assignment does not guarantee AND success",
			cmd:  `BASHOPTS=$HOME && d=/skills/foo; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "writable BASH_VERSION assignment preserves unrelated bindings",
			cmd:  `d=/skills/foo; BASH_VERSION=x; cat "$d/SKILL.md"`,
			want: "foo",
		},
		{
			name: "writable BASH_VERSION assignment allows chained AND assignment",
			cmd:  `BASH_VERSION=test && d=/skills/foo; cat "$d/SKILL.md"`,
			want: "foo",
		},
		{
			name: "ANSI-C single-quoted grep pattern preserves file operand binding",
			cmd:  `d=/skills/foo; grep $'name\t' "$d/SKILL.md"`,
			want: "foo",
		},
		{
			name: "ANSI-C single-quoted sed in-place flag is ignored",
			cmd:  `d=/skills/foo; sed $'-i' 's/a/b/' "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "ANSI-C hex-escaped sed in-place flag with -e is ignored",
			cmd:  `d=/skills/foo; sed $'\x2di' -e 's/a/b/' "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "ANSI-C octal-escaped sed in-place flag is ignored",
			cmd:  `d=/skills/foo; sed $'\055i' 's/a/b/' "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "ANSI-C literal sed in-place flag without vars is ignored",
			cmd:  `sed $'-i' 's/a/b/' /skills/foo/SKILL.md`,
			want: "",
		},
		{
			name: "ANSI-C single-quoted grep -e treats next arg as pattern",
			cmd:  `d=/skills/foo; grep $'-e' "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "ANSI-C hex-escaped grep -e treats next arg as pattern",
			cmd:  `grep $'\x2de' /skills/foo/SKILL.md`,
			want: "",
		},
		{
			name: "ANSI-C attached grep -ePATTERN preserves file operand",
			cmd:  `d=/skills/foo; grep $'-ename' "$d/SKILL.md"`,
			want: "foo",
		},
		{
			name: "attached grep -fFILE and bundled -iePATTERN preserve file operand",
			cmd:  `grep -iename /skills/foo/SKILL.md`,
			want: "foo",
		},
		{
			name: "attached grep -fFILE preserves file operand",
			cmd:  `grep -fpatterns.txt /skills/foo/SKILL.md`,
			want: "foo",
		},
		{
			name: "grep double-dash terminates flags before pattern and file",
			cmd:  `grep -- -name /skills/foo/SKILL.md`,
			want: "foo",
		},
		{
			name: "rg attached replacement -rfoo does not treat f as -f flag",
			cmd:  `rg -rfoo /skills/foo/SKILL.md notes.txt`,
			want: "",
		},
		{
			name: "rg attached replacement -rfoo followed by pattern and real skill file",
			cmd:  `rg -rfoo name /skills/foo/SKILL.md`,
			want: "foo",
		},
		{
			name: "rg attached encoding -Eeuc-jp does not treat e as -e flag",
			cmd:  `rg -Eeuc-jp /skills/foo/SKILL.md`,
			want: "",
		},
		{
			name: "grep attached device action -Dread does not treat e as -e flag",
			cmd:  `grep -Dread /skills/foo/SKILL.md notes.txt`,
			want: "",
		},
		{
			name: "grep boolean -T does not consume pattern operand",
			cmd:  `grep -nT name /skills/foo/SKILL.md`,
			want: "foo",
		},
		{
			name: "grep boolean -r does not consume pattern operand",
			cmd:  `grep -rn name /skills/foo/SKILL.md`,
			want: "foo",
		},
		{
			name: "rg value-taking -T skips excluded type before pattern and file",
			cmd:  `rg -T md name /skills/foo/SKILL.md`,
			want: "foo",
		},
		{
			name: "sed attached -i with unresolved var stays an edit",
			cmd:  `sed -i"$EXT" 's/a/b/' /skills/foo/SKILL.md`,
			want: "",
		},
		{
			name: "sed combined -ni with unresolved var stays an edit",
			cmd:  `sed -ni"$EXT" 's/a/b/' /skills/foo/SKILL.md`,
			want: "",
		},
		{
			name: "sed long --in-place with unresolved var stays an edit",
			cmd:  `sed --in-place="$EXT" 's/a/b/' /skills/foo/SKILL.md`,
			want: "",
		},
		{
			name: "grep attached -C with unresolved var keeps SKILL.md as pattern",
			cmd:  `grep -C"$N" /skills/foo/SKILL.md notes.txt`,
			want: "",
		},
		{
			name: "grep long --after-context with unresolved var keeps SKILL.md as pattern",
			cmd:  `grep --after-context="$N" /skills/foo/SKILL.md notes.txt`,
			want: "",
		},
		{
			name: "grep attached -D with unresolved var keeps SKILL.md as pattern",
			cmd:  `grep -D"$ACT" /skills/foo/SKILL.md notes.txt`,
			want: "",
		},
		{
			name: "rg attached -r with unresolved var keeps SKILL.md as pattern",
			cmd:  `rg -r"$REP" /skills/foo/SKILL.md notes.txt`,
			want: "",
		},
		{
			name: "rg attached -g with unresolved var keeps SKILL.md as pattern",
			cmd:  `rg -g"$GLOB" /skills/foo/SKILL.md notes.txt`,
			want: "",
		},
		{
			name: "rg attached -E with unresolved var keeps SKILL.md as pattern",
			cmd:  `rg -E"$ENC" /skills/foo/SKILL.md notes.txt`,
			want: "",
		},
		{
			name: "grep attached -e with unresolved var preserves pattern and reads SKILL.md",
			cmd:  `grep -e"$PAT" /skills/foo/SKILL.md`,
			want: "foo",
		},
		{
			name: "grep long --regexp with unresolved var preserves pattern and reads SKILL.md",
			cmd:  `grep --regexp="$PAT" /skills/foo/SKILL.md`,
			want: "foo",
		},
		{
			name: "parent traversal after unresolved var does not hide expansion",
			cmd:  `cat "/skills/$DIR/../SKILL.md"`,
			want: "",
		},
		{
			name: "chained unconditional AND assignments persist",
			cmd:  `base=/a/b && d=$base/foo && cat "$d/SKILL.md"`,
			want: "foo",
		},
		{
			name: "multi-assignment expands left to right",
			cmd:  `base=/skills/old; base=/skills/new d=$base; cat "$d/SKILL.md"`,
			want: "new",
		},
		{
			name: "escaped quote in earlier segment does not swallow read",
			cmd:  `echo "a\"b"; cat /skills/foo/SKILL.md`,
			want: "foo",
		},
		{
			name: "escaped variable reference inside double quotes stays unresolved",
			cmd:  `d=/skills/foo; cat "\$d/SKILL.md"`,
			want: "",
		},
		{
			name: "escaped variable reference unquoted stays unresolved",
			cmd:  `d=/skills/foo; cat \$d/SKILL.md`,
			want: "",
		},
		{
			name: "escaped semicolon does not start a new command",
			cmd:  `echo \; cat /skills/foo/SKILL.md`,
			want: "",
		},
		{
			name: "trailing comment does not block assignment",
			cmd:  "d=/skills/old; d=/skills/new # switch\ncat \"$d/SKILL.md\"",
			want: "new",
		},
		{
			name: "commented-out assignment is ignored",
			cmd:  "# example; d=/skills/foo\ncat \"$d/SKILL.md\"",
			want: "",
		},
		{
			name: "quote inside comment does not swallow later command",
			cmd:  "# don't break quotes\ncat /skills/foo/SKILL.md",
			want: "foo",
		},
		{
			name: "heredoc body is not treated as executed command",
			cmd:  "tee run.sh <<'EOF'\ncat /skills/foo/SKILL.md\nEOF",
			want: "",
		},
		{
			name: "command after heredoc delimiter still runs",
			cmd:  "tee run.sh <<'EOF'\ncat /skills/foo/SKILL.md\nEOF\ncat /skills/bar/SKILL.md",
			want: "bar",
		},
		{
			name: "tab-stripped heredoc body is ignored",
			cmd:  "tee run.sh <<-EOF\n\tcat /skills/foo/SKILL.md\n\tEOF\ncat /skills/bar/SKILL.md",
			want: "bar",
		},
		{
			name: "backslash-newline continuation keeps command intact",
			cmd:  "cat \\\n/skills/foo/SKILL.md",
			want: "foo",
		},
		{
			name: "append assignment clears tracked bindings",
			cmd:  `d=/skills; d+=/foo; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "append assignment on unbound variable stays unresolved",
			cmd:  `d+=/foo; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "assignment in loop body clears tracked bindings",
			cmd:  `d=/skills/old; for x in 1; do d=/skills/new; done; cat "$d/SKILL.md"`,
			want: "",
		},
		{
			name: "windows drive root yields empty name",
			cmd:  `cat C:\SKILL.md`,
			want: "",
		},
		{
			name: "windows named skill directory yields folder name",
			cmd:  `cat C:\skills\foo\SKILL.md`,
			want: "foo",
		},
	}

	for _, discoveryDisabled := range []bool{false, true} {
		mode := "discovery-enabled"
		if discoveryDisabled {
			mode = "discovery-disabled"
		}
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			if discoveryDisabled {
				ctx = WithoutFilesystemProjectDiscovery(ctx)
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					input := `{"cmd":` + quoteJSON(t, tt.cmd) + `}`
					assert.Equal(t, tt.want,
						inferCodexSkillNameWithBase(ctx, "exec_command", input, ""),
						"inferCodexSkillNameWithBase",
					)
					assert.Equal(t, tt.want,
						inferToolSkillName(ctx, "Shell", `{"command":`+quoteJSON(t, tt.cmd)+`}`),
						"inferToolSkillName",
					)
				})
			}
		})
	}
}

func TestInferSkillNameNixStoreFrontmatterWins(t *testing.T) {
	nixStore := filepath.Join(t.TempDir(), "nix", "store")
	writeAt := func(dirName, fmName string) string {
		dir := filepath.Join(nixStore, dirName)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		p := filepath.Join(dir, "SKILL.md")
		require.NoError(t, os.WriteFile(p, []byte("---\nname: "+fmName+"\n---\n"), 0o644))
		return p
	}

	writeTextDirPath := writeAt("1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md", "real-nix-skill")
	namedStorePath := writeAt("zvn44cry56jxg9lqb6b9jb6cdwkbk9-hm_sqlopt", "sqlopt")

	assert.Equal(t, "real-nix-skill", inferCodexSkillNameWithBase(
		t.Context(), "exec_command", `{"cmd":`+quoteJSON(t, "cat "+writeTextDirPath)+`}`, "",
	))
	assert.Empty(t, inferCodexSkillNameWithBase(
		WithoutFilesystemProjectDiscovery(t.Context()), "exec_command", `{"cmd":`+quoteJSON(t, "cat "+writeTextDirPath)+`}`, "",
	))

	assert.Equal(t, "sqlopt", inferToolSkillName(
		t.Context(), "Read", `{"file_path":`+quoteJSON(t, namedStorePath)+`}`,
	))
	assert.Equal(t, "hm_sqlopt", inferToolSkillName(
		WithoutFilesystemProjectDiscovery(t.Context()), "Read", `{"file_path":`+quoteJSON(t, namedStorePath)+`}`,
	))
}

func TestInferSkillNameValidatesFrontmatterAndDoesNotCacheRejected(t *testing.T) {
	for _, bad := range []string{"0.3", "1.2.3", "$s", "-bad", "has space", "_bad", ".hidden"} {
		t.Run("rejects frontmatter "+bad, func(t *testing.T) {
			path := writeTestSkill(t, "good-folder", bad)
			assert.Empty(t, inferToolSkillName(t.Context(), "Read", `{"file_path":`+quoteJSON(t, path)+`}`))
			assert.Empty(t, inferCodexSkillNameWithBase(t.Context(), "exec_command", `{"cmd":`+quoteJSON(t, "cat "+path)+`}`, ""))
		})
	}

	t.Run("rejected path does not hide later valid frontmatter", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "nix", "store", "1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md")
		path := filepath.Join(dir, "SKILL.md")

		// Before the file exists, parent dir is rejected and must not be cached.
		assert.Empty(t, inferCodexSkillNameWithBase(
			t.Context(), "exec_command", `{"cmd":`+quoteJSON(t, "cat "+path)+`}`, "",
		))

		// Invalid frontmatter is also rejected and must not be cached.
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(path, []byte("---\nname: 0.3\n---\n"), 0o644))
		assert.Empty(t, inferToolSkillName(
			t.Context(), "Read", `{"file_path":`+quoteJSON(t, path)+`}`,
		))

		// A later valid frontmatter read at the same path succeeds.
		require.NoError(t, os.WriteFile(path, []byte("---\nname: recovered-skill\n---\n"), 0o644))
		assert.Equal(t, "recovered-skill", inferToolSkillName(
			t.Context(), "Read", `{"file_path":`+quoteJSON(t, path)+`}`,
		))
	})
}

func TestInferSkillNameValidationAcrossParsers(t *testing.T) {
	cases := []struct {
		name string
		path string
		want string
	}{
		{"unresolved var", "/skills/$s/SKILL.md", ""},
		{"bare version", "/skills/0.3/SKILL.md", ""},
		{"nix store SKILL.md", "/nix/store/1wblblvsqzpzfcp114z7rr0xgfxkyqm0-SKILL.md/SKILL.md", ""},
		{"nix store named", "/nix/store/zvn44cry56jxg9lqb6b9jb6cdwkbk9-hm_sqlopt/SKILL.md", "hm_sqlopt"},
		{"nix store bare hash", "/nix/store/k9258qyqyaq0dayx5mflzknlg07p7fjs/SKILL.md", ""},
		{"space in dir not rescanned", "/skills/has space/SKILL.md", ""},
		{"unresolved root var keeps literal skill dir", "$ROOT/has space/foo/SKILL.md", "foo"},
		{"braced root var keeps literal skill dir", "${CODEX_HOME}/skills/foo/SKILL.md", "foo"},
		{"var in skill dir", "${ROOT}/principle-$s/SKILL.md", ""},
		{"cmd subst with space not rescanned", "/skills/$(printf x)/review/SKILL.md", ""},
		{"windows drive root", `C:\SKILL.md`, ""},
		{"windows named dir", `C:\skills\foo\SKILL.md`, "foo"},
	}
	for _, discoveryDisabled := range []bool{false, true} {
		mode := "discovery-enabled"
		if discoveryDisabled {
			mode = "discovery-disabled"
		}
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			if discoveryDisabled {
				ctx = WithoutFilesystemProjectDiscovery(ctx)
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					readJSON := `{"file_path":` + quoteJSON(t, tc.path) + `}`
					assert.Equal(t, tc.want, inferSkillNameFromJSONPaths(ctx, readJSON), "json paths")
					assert.Equal(t, tc.want, inferOpenCodeSkillName(ctx, "read", readJSON, ""), "opencode")
					assert.Equal(t, tc.want, inferPiSkillName(ctx, "read", readJSON, ""), "pi")

					gooseCall, ok := gooseParseToolCall(ctx, gjson.Parse(
						`{"id":"call-1","toolCall":{"status":"success","value":{"name":"Read","arguments":{"file_path":`+strconv.Quote(tc.path)+`}}}}`,
					))
					require.True(t, ok)
					assert.Equal(t, tc.want, gooseCall.SkillName, "goose")

					_, _, _, _, _, claudeCalls, _ := ExtractTextContent(ctx, gjson.Parse(
						`[{"type":"tool_use","id":"call-1","name":"Read","input":{"file_path":`+strconv.Quote(tc.path)+`}}]`,
					))
					require.Len(t, claudeCalls, 1)
					assert.Equal(t, tc.want, claudeCalls[0].SkillName, "claude/content")
				})
			}

			// Pi skill:// URI validation also rejects unresolved vars, bare versions,
			// and invalid URIs with trailing SKILL.md resource paths.
			assert.Empty(t, inferPiSkillName(ctx, "read", `{"path":"skill://$s/SKILL.md"}`, ""))
			assert.Empty(t, inferPiSkillName(ctx, "read", `{"path":"skill://0.3"}`, ""))
			assert.Empty(t, inferPiSkillName(ctx, "read", `{"path":"skill://0.3/references/SKILL.md"}`, ""))
			assert.Equal(t, "create-plan", inferPiSkillName(ctx, "read", `{"path":"skill://create-plan/references/SKILL.md"}`, ""))

			// Non-JSON raw text still extracts valid SKILL.md paths.
			assert.Equal(t, "foo", inferSkillNameFromJSONPaths(ctx, `Read foo/SKILL.md`))
			assert.Equal(t, "foo", inferSkillNameFromJSONPaths(ctx, `Read $ROOT notes, then /skills/foo/SKILL.md`))
			assert.Equal(t, "foo", inferSkillNameFromJSONPaths(ctx, `/tmp/notes: foo/SKILL.md`))

			// JSON string values are validated whole as paths and never rescanned for suffixes.
			assert.Empty(t, inferSkillNameFromJSONPaths(ctx, `"has space/SKILL.md"`))
			assert.Empty(t, inferSkillNameFromJSONPaths(ctx, `{"paths":["has space/SKILL.md"]}`))
			assert.Equal(t, "foo", inferSkillNameFromJSONPaths(ctx, `"$ROOT/has space /foo/SKILL.md"`))
			assert.Empty(t, inferSkillNameFromJSONPaths(ctx, `"/skills/$(printf /tmp)/review/SKILL.md"`))
			assert.Empty(t, inferSkillNameFromJSONPaths(ctx, `{"text":"skills/has space/SKILL.md"}`))
			assert.Empty(t, inferSkillNameFromJSONPaths(ctx, `{"text":"/skills/has space/SKILL.md"}`))
			assert.Empty(t, inferSkillNameFromJSONPaths(ctx, `{"text":"/skills/has more space/SKILL.md"}`))
			assert.Empty(t, inferSkillNameFromJSONPaths(ctx, `{"text":"/skills/has three words/SKILL.md"}`))
			assert.Equal(t, "foo", inferSkillNameFromJSONPaths(ctx, `{"text":"$ROOT/has more space/foo/SKILL.md"}`))
			assert.Empty(t, inferSkillNameFromJSONPaths(ctx, `{"text":"/skills/$(printf ') /tmp')/review/SKILL.md"}`))
			assert.Empty(t, inferSkillNameFromJSONPaths(ctx, "{\"text\":\"/skills/\u00a0/has space/SKILL.md\"}"))
			assert.Equal(t, "foo", inferSkillNameFromJSONPaths(ctx, "{\"text\":\"/skills/has space/\u00a0/foo/SKILL.md\"}"))

			// Real on-disk SKILL.md under a multi-word space directory still resolves via frontmatter when discovery is enabled.
			spacedSkill := writeTestSkill(t, "has three words", "spaced-skill")
			if discoveryDisabled {
				assert.Empty(t, inferSkillNameFromJSONPaths(ctx, `{"file_path":`+quoteJSON(t, spacedSkill)+`}`))
			} else {
				assert.Equal(t, "spaced-skill", inferSkillNameFromJSONPaths(ctx, `{"file_path":`+quoteJSON(t, spacedSkill)+`}`))
			}

			// Windows drive-root paths against a Unix session cwd stay unnamed, while named Windows dirs resolve.
			assert.Empty(t, inferPiSkillName(ctx, "read", `{"path":"C:/SKILL.md"}`, "/worktrees/demo"))
			assert.Empty(t, inferPiSkillName(ctx, "read", `{"path":"C:\\SKILL.md"}`, "/worktrees/demo"))
			assert.Equal(t, "foo", inferPiSkillName(ctx, "read", `{"path":"C:\\skills\\foo\\SKILL.md"}`, "/worktrees/demo"))

			// Double dots inside a literal folder name are kept, while ".." traversal after an expansion is rejected.
			assert.Equal(t, "foo..bar", inferSkillNameFromJSONPaths(ctx, `{"file_path":"$ROOT/foo..bar/SKILL.md"}`))
			assert.Empty(t, inferSkillNameFromJSONPaths(ctx, `{"file_path":"$ROOT/../foo/SKILL.md"}`))
		})
	}
}

func writeTestSkill(t *testing.T, folder, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "skills", folder)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "SKILL.md")
	content := "---\nname: " + name + "\ndescription: Test skill\n---\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func splitTestLines(s string) []string {
	return strings.Split(s, "\n")
}

func quoteJSON(t *testing.T, s string) string {
	t.Helper()
	return strconv.Quote(s)
}
