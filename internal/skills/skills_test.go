package skills

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func renderedPaths(pkg []Rendered) []string {
	paths := make([]string, 0, len(pkg))
	for _, artifact := range pkg {
		paths = append(paths, filepath.ToSlash(artifact.RelativePath))
	}
	return paths
}

func artifactByBase(t *testing.T, pkg []Rendered, base string) Rendered {
	t.Helper()
	for _, artifact := range pkg {
		if filepath.Base(artifact.RelativePath) == base {
			return artifact
		}
	}
	require.FailNow(t, "no artifact named "+base+" in "+strings.Join(renderedPaths(pkg), ", "))
	return Rendered{}
}

func TestRenderPackage_HarnessArtifacts(t *testing.T) {
	claude, err := RenderPackage(HarnessClaude, "dev", Remote{})
	require.NoError(t, err)
	assert.Equal(t, []string{
		".claude/skills/agentsview-finding-history/SKILL.md",
		".claude/skills/agentsview-finding-history/LICENSE",
		".claude/agents/agentsview-search-conversations.md",
	}, renderedPaths(claude))

	agents, err := RenderPackage(HarnessAgents, "dev", Remote{})
	require.NoError(t, err)
	assert.Equal(t, []string{
		".agents/skills/agentsview-finding-history/SKILL.md",
		".agents/skills/agentsview-finding-history/LICENSE",
	}, renderedPaths(agents))
}

func TestRenderPluginPackage(t *testing.T) {
	standalone, err := RenderPackage(HarnessClaude, "0.1.0", Remote{})
	require.NoError(t, err)

	plugin, err := RenderPluginPackage("0.1.0")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"skills/agentsview-finding-history/SKILL.md",
		"skills/agentsview-finding-history/LICENSE",
		"agents/agentsview-search-conversations.md",
	}, renderedPaths(plugin))
	assert.Equal(t, artifactByBase(t, standalone, licenseFileName).Content,
		artifactByBase(t, plugin, licenseFileName).Content)
	agent := artifactByBase(t, plugin, "agentsview-search-conversations.md").Content
	assert.Contains(t, strings.Split(agent, "\n"), "tools: mcp__plugin_agentsview-memory_agentsview__search_content, mcp__plugin_agentsview-memory_agentsview__get_messages, mcp__plugin_agentsview-memory_agentsview__resolve_project, mcp__agentsview__search_content, mcp__agentsview__get_messages, mcp__agentsview__resolve_project")
	assert.Contains(t, agent, "Choose exactly one server for this task")
	assert.Contains(t, agent, "Use only the chosen server for every search and message read")
	assert.Contains(t, agent, "`mcp__plugin_agentsview-memory_agentsview__search_content` when registered; otherwise use `mcp__agentsview__search_content`")
	assert.Contains(t, agent, "`mcp__plugin_agentsview-memory_agentsview__get_messages` or `mcp__agentsview__get_messages` using the same server as the search")
	standaloneAgent := artifactByBase(t, standalone, "agentsview-search-conversations.md").Content
	assert.NotContains(t, standaloneAgent, "mcp__plugin_")
	assert.NotContains(t, standaloneAgent, "Choose exactly one server for this task")
}

func TestRenderPackage_ProtectsLicenseEdits(t *testing.T) {
	pkg, err := RenderPackage(HarnessAgents, "dev", Remote{})
	require.NoError(t, err)
	license := artifactByBase(t, pkg, licenseFileName)

	assert.Equal(t, StateCurrent, Classify([]byte(license.Content), license))
	assert.Equal(t, StateModified,
		Classify([]byte(license.Content+"\nlocal edit\n"), license))
	assert.Equal(t, StateForeign, Classify([]byte("MIT License\n"), license))
}

func TestRenderPackage_ProtectsSearchAgentEdits(t *testing.T) {
	pkg, err := RenderPackage(HarnessClaude, "dev", Remote{})
	require.NoError(t, err)
	agent := artifactByBase(t, pkg, "agentsview-search-conversations.md")

	assert.Equal(t, StateCurrent, Classify([]byte(agent.Content), agent))
	assert.Equal(t, StateModified,
		Classify([]byte(agent.Content+"\nlocal edit\n"), agent))
}

func TestRenderRecallWorkflowContract(t *testing.T) {
	rendered, err := RenderPackage(HarnessAgents, "dev", Remote{})
	require.NoError(t, err)
	require.NotEmpty(t, rendered)
	skill := rendered[0].Content

	assert.Contains(t, skill, "Search before guessing")
	assert.Contains(t, skill, "For `effective_mode: hybrid_keyword`, disclose keyword-only")
	assert.Contains(t, skill, "For `effective_mode: hybrid_semantic`, disclose meaning-only")
	assert.Contains(t, skill, "inspect the current code first")
	assert.Contains(t, skill, "already answered in this conversation")
	assert.Contains(t, skill, "search_content")
	assert.Contains(t, skill, "get_messages")
	assert.Contains(t, skill, "limit: 10")
	assert.Contains(t, skill, "include_active: true")
	assert.Contains(t, skill, "include_one_shot: true")
	assert.Contains(t, skill, "include_automated: false")
	assert.Contains(t, skill, "`include_automated: true` only when")
	assert.NotRegexp(t, `(?m)^agentsview session search .*--include-automated`, skill)
	assert.Contains(t, skill, "Add `--include-automated`")
	assert.Contains(t, skill, "current_session_id")
	assert.Contains(t, skill, "Never invent a project filter")
	assert.Contains(t, skill, "top 2-5")
	assert.Contains(t, skill, "next_from")
	assert.Contains(t, skill, "subordinate")
	assert.Contains(t, skill, "user accepted")
	assert.Contains(t, skill, "verify the agent in effect")
	assert.Contains(t, skill, "without that header")
	assert.Contains(t, skill, "not registered in this session")
	assert.NotContains(t, skill, ".claude/agents")
	assert.Contains(t, skill, "Do not fall back on authentication or wrong-target errors")
	assert.NotContains(t, skill, "Copyright (c) 2025 Jesse Vincent")
	assert.NotContains(t, skill, "mcp__plugin_episodic-memory")
	assert.NotContains(t, skill, "50-100x")

	for _, tc := range []struct {
		name string
		full bool
	}{{"full MCP", true}, {"memory MCP", false}} {
		t.Run(tc.name, func(t *testing.T) {
			guide, err := MCPGuide(tc.full)
			require.NoError(t, err)
			// Compare sentences independent of their Markdown line wrapping.
			text := strings.Join(strings.Fields(guide), " ")
			for _, want := range []string{
				"include_automated: false", "hit ordinal as `around`", "`mode: substring`", "`pattern`", "body_cursor",
				"include the hit role in the get_messages roles array when it is eligible (for example, tool)",
				"Verify that the returned ordinal contains the match before citing it",
				"If the matching message cannot be read, disclose the gap",
			} {
				assert.Contains(t, text, want)
			}
			assert.NotContains(t, guide, "name: agentsview-finding-history")
			assert.NotContains(t, guide, "## CLI fallback")
			assert.NotContains(t, guide, "Before delegating")
			if tc.full {
				for _, want := range []string{"get_tool_calls with session_id", "result_cursor", "Several calls can share the same message ordinal", "match the saved input or result text", "report the uncertainty", "later transcript", "linkage as unverified"} {
					assert.Contains(t, text, want)
				}
			} else {
				assert.Contains(t, text, "other tool results as unread evidence")
				assert.NotContains(t, text, "get_tool_calls")
				assert.NotContains(t, text, "linkage as unverified")
			}
		})
	}

	license := artifactByBase(t, rendered, licenseFileName).Content
	assert.Contains(t, license, "Copyright (c) 2025 Jesse Vincent")
	assert.Contains(t, license, "Permission is hereby granted")
	assert.Contains(t, license, "7e06519357777badd7a115d2014a7ef845904310")
	assert.False(t, strings.HasPrefix(license, "---\n"))
	assert.Equal(t, StateCurrent,
		Classify([]byte(license), artifactByBase(t, rendered, licenseFileName)))
}

// TestRenderClaudeSkillDelegationGuard pins the Claude-specific delegation
// guard: only the Claude harness renders the project agent directory into the
// guard text.
func TestRenderClaudeSkillDelegationGuard(t *testing.T) {
	claude, err := RenderPackage(HarnessClaude, "dev", Remote{})
	require.NoError(t, err)
	require.NotEmpty(t, claude)
	skill := claude[0].Content

	assert.Contains(t, skill, "the project's")
	assert.Contains(t, skill, ".claude/agents/` directory")
	assert.Contains(t, skill, "without that header")
	assert.Contains(t, skill, "registered as `agentsview`")

	plugin, err := RenderPluginPackage("dev")
	require.NoError(t, err)
	pluginSkill := artifactByBase(t, plugin, "SKILL.md").Content
	assert.Contains(t, pluginSkill, "Use the `agentsview-memory:agentsview-search-conversations` agent")
	assert.Contains(t, pluginSkill, "the agent and AgentsView memory tools are available")
	assert.Contains(t, pluginSkill, "If the agent reports that it could not search,\n   follow the remaining steps directly instead of delegating.")
	assert.NotContains(t, pluginSkill, "Before delegating, verify the agent")
}

func TestRenderClaudeSearchAgentContract(t *testing.T) {
	rendered, err := RenderPackage(HarnessClaude, "dev", Remote{})
	require.NoError(t, err)
	agent := artifactByBase(t, rendered, "agentsview-search-conversations.md").Content

	assert.Contains(t, agent, "For `effective_mode: hybrid_keyword`, disclose keyword-only")
	assert.Contains(t, agent, "For `effective_mode: hybrid_semantic`, disclose meaning-only")
	assert.Contains(t, agent, "name: agentsview-search-conversations")
	assert.Contains(t, agent, "model: haiku")
	// The subagent reads untrusted archived transcripts. Claude Code treats
	// `tools` as the complete set, and an allowlist cannot wildcard the MCP
	// server segment, so the agent names the documented `agentsview` server
	// and only its read-only search and message tools. A deny list would
	// leave every other registered MCP server callable.
	assert.Contains(t, agent,
		"tools: mcp__agentsview__search_content, mcp__agentsview__get_messages, mcp__agentsview__resolve_project")
	assert.NotContains(t, agent, "disallowedTools:")
	assert.NotContains(t, agent, "Ignore tools from every other")
	assert.Contains(t, agent, "`mcp__agentsview__search_content`")
	assert.Contains(t, agent, "`mcp__agentsview__get_messages`")
	assert.Contains(t, agent, "incomplete evidence")
	assert.Contains(t, agent, "### Summary")
	assert.Contains(t, agent, "### Sources")
	assert.Contains(t, agent, "### For Follow-Up")
	assert.Contains(t, agent, "1,000 words")
	assert.Contains(t, agent, "Read in detail")
	assert.Contains(t, agent, "Summary only")
	assert.Contains(t, agent, "Skimmed")
	assert.Contains(t, agent, "ordinal range")
	assert.Contains(t, agent, "include_active: true")
	assert.Contains(t, agent, "include_one_shot: true")
	assert.Contains(t, agent, "include_automated: false")
	assert.Contains(t, agent, "`include_automated: true` only when")
	assert.Contains(t, agent, "current_session_id")
	assert.Contains(t, agent, "Never invent a project filter")
	assert.NotContains(t, agent, "% match")
	assert.NotContains(t, agent, "Copyright (c) 2025 Jesse Vincent")
}

// search_content leaves out one-shot and recently active sessions unless asked,
// so the search defaults must come before an agent picks the literal GitHub
// lookup or a hybrid search. The read rules must cover hits from both.
func TestRenderGitHubLookupSharesSearchAndReadRules(t *testing.T) {
	claude, err := RenderPackage(HarnessClaude, "dev", Remote{})
	require.NoError(t, err)
	agents, err := RenderPackage(HarnessAgents, "dev", Remote{})
	require.NoError(t, err)
	plugin, err := RenderPluginPackage("dev")
	require.NoError(t, err)
	guide, err := MCPGuide(true)
	require.NoError(t, err)

	const agentFile = "agentsview-search-conversations.md"
	for _, tc := range []struct{ name, content string }{
		{"Claude skill", artifactByBase(t, claude, "SKILL.md").Content},
		{"Claude agent", artifactByBase(t, claude, agentFile).Content},
		{"Agents skill", artifactByBase(t, agents, "SKILL.md").Content},
		{"plugin skill", artifactByBase(t, plugin, "SKILL.md").Content},
		{"plugin agent", artifactByBase(t, plugin, agentFile).Content},
		{"MCP guide", guide},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps, lookup, found := strings.Cut(tc.content, "### Literal GitHub lookup")
			require.True(t, found)
			shared, choice, found := strings.Cut(steps, "`owner/repo#N`")
			require.True(t, found)

			for _, setting := range []string{
				"scope: all", "limit: 10", "include_active: true",
				"include_one_shot: true", "include_automated: false", "current_session_id",
			} {
				assert.Contains(t, shared, setting)
			}
			assert.NotContains(t, shared, "mode: hybrid")
			assert.Contains(t, choice, "mode: hybrid")
			for _, rule := range []string{
				"expected_revision", "source_changed", "body_cursor", "max_chars_per_message",
			} {
				assert.Contains(t, choice, rule)
			}

			literal := strings.Index(lookup, "mode: substring")
			fallback := strings.Index(lookup, "mode: hybrid")
			require.GreaterOrEqual(t, literal, 0)
			assert.Greater(t, fallback, literal)
		})
	}
}

// Local SQLite search already ranks messages holding some of the query words,
// so only skills aimed at a remote daemon keep the shorter substring retry.
func TestRenderSubstringRetryOnlyForRemote(t *testing.T) {
	const retry = "try short `mode: substring` queries"
	for _, tc := range []struct {
		remote Remote
		want   bool
	}{
		{Remote{}, false},
		{Remote{Server: "https://example.invalid"}, true},
	} {
		rendered, err := RenderPackage(HarnessClaude, "dev", tc.remote)
		require.NoError(t, err)
		for _, base := range []string{"SKILL.md", "agentsview-search-conversations.md"} {
			content := strings.Join(strings.Fields(artifactByBase(t, rendered, base).Content), " ")
			assert.Equal(t, tc.want, strings.Contains(content, retry), "%s remote=%q", base, tc.remote.Server)
		}
	}
}

func TestRemoteArgs(t *testing.T) {
	assert.Empty(t, Remote{}.Args())
	assert.Equal(t, " --server https://example.invalid",
		Remote{Server: "https://example.invalid"}.Args())
	assert.Equal(t, " --server https://example.invalid --server-token-file token",
		Remote{Server: "https://example.invalid", TokenFile: "token"}.Args())
}

func TestRenderBakesServerArgsAndRemoteLine(t *testing.T) {
	remote := Remote{Server: "https://example.invalid", TokenFile: "token"}
	rendered, err := Render(HarnessClaude, "dev", remote)
	require.NoError(t, err)

	assert.Contains(t, rendered.Content, "--server https://example.invalid")
	assert.Contains(t, rendered.Content, "--server-token-file token")
	assert.Contains(t, rendered.Content, "--exclude-session <this-session-id>")
	assert.NotContains(t, rendered.Content, "--fts --in")
	assert.Equal(t, remote, ParseRemote(rendered.Content))
	assert.Equal(t, StateCurrent, Classify([]byte(rendered.Content), rendered))
}

func TestRenderWithoutRemoteOmitsServerFlags(t *testing.T) {
	rendered, err := Render(HarnessClaude, "dev", Remote{})
	require.NoError(t, err)
	assert.NotContains(t, rendered.Content, "--limit 8 --server")
	assert.NotContains(t, rendered.Content, "--json --server")
	assert.True(t, ParseRemote(rendered.Content).Empty())
	assert.Contains(t, rendered.Content, "silently searches local SQLite")
}

func TestParseRemoteIgnoresMalformedLine(t *testing.T) {
	assert.True(t, ParseRemote(skillFileWithRemoteLine("not-json")).Empty())
}

// skillFileWithRemoteLine builds the first four lines of an installed skill
// file with an arbitrary install-remote payload, so ParseRemote can be
// exercised on files it did not render itself.
func skillFileWithRemoteLine(payload string) string {
	return "---\n# generated-by: agentsview dev hash:" + strings.Repeat("a", 64) +
		" — do not edit; re-run `agentsview skills install`\n" +
		installRemotePrefix + payload + "\nname: x\n"
}

func TestRemoteArgsQuotesUnsafeValues(t *testing.T) {
	tests := []struct {
		name   string
		remote Remote
		want   string
	}{
		{
			name:   "safe values stay bare",
			remote: Remote{Server: "https://example.invalid", TokenFile: "~/.tok"},
			want:   " --server https://example.invalid --server-token-file ~/.tok",
		},
		{
			name:   "space is quoted",
			remote: Remote{Server: "https://example.invalid", TokenFile: "/My Tokens/tok"},
			want:   " --server https://example.invalid --server-token-file '/My Tokens/tok'",
		},
		{
			name:   "shell metacharacters are quoted",
			remote: Remote{Server: "https://example.invalid;rm -rf /"},
			want:   ` --server 'https://example.invalid;rm -rf /'`,
		},
		{
			name:   "embedded single quote is escaped",
			remote: Remote{Server: `a'b`},
			want:   ` --server 'a'\''b'`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.remote.Args())
		})
	}
}

func TestRemoteValidateRejectsControlCharacters(t *testing.T) {
	require.NoError(t, Remote{Server: "https://example.invalid"}.Validate())
	require.Error(t, Remote{Server: "https://example.invalid\nname: evil"}.Validate())
	require.Error(t, Remote{Server: "ok", TokenFile: "tok\ttab"}.Validate())

	_, err := Render(HarnessClaude, "dev", Remote{Server: "a\nb"})
	assert.Error(t, err, "Render must refuse a remote that would break the file")
}

// TestParseRemoteDropsControlCharacters covers a hand-edited file whose JSON
// is well formed but decodes to a value that would not survive re-rendering.
func TestParseRemoteDropsControlCharacters(t *testing.T) {
	body := skillFileWithRemoteLine(`{"server":"https://example.invalid\nname: evil"}`)
	assert.True(t, ParseRemote(body).Empty())
}
