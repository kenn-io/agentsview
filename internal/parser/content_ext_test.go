package parser_test

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestExtractTextContent(t *testing.T) {
	tests := []struct {
		name          string
		json          string
		wantText      string
		wantThink     bool
		wantToolUse   bool
		wantToolCalls []parser.ParsedToolCall
	}{
		{
			"plain string",
			`"Hello world"`,
			"Hello world", false, false, nil,
		},
		{
			"text block array",
			`[{"type":"text","text":"Hi"}]`,
			"Hi", false, false, nil,
		},
		{
			"thinking block",
			`[{"type":"thinking","thinking":"Let me think..."}]`,
			"[Thinking]\nLet me think...\n[/Thinking]", true, false, nil,
		},
		{
			"tool_use block",
			`[{"type":"tool_use","name":"Read","input":{"file_path":"test.go"}}]`,
			"[Read: test.go]", false, true,
			[]parser.ParsedToolCall{{ToolName: "Read", Category: "Read"}},
		},
		{
			"mixed blocks",
			`[{"type":"text","text":"Looking at"},{"type":"tool_use","name":"Bash","input":{"command":"ls","description":"list files"}}]`,
			"Looking at\n[Bash: list files]\n$ ls", false, true,
			[]parser.ParsedToolCall{{ToolName: "Bash", Category: "Bash"}},
		},
		{
			"multiple tool_use blocks",
			`[{"type":"tool_use","name":"Read","input":{"file_path":"a.go"}},{"type":"tool_use","name":"Grep","input":{"pattern":"TODO"}}]`,
			"[Read: a.go]\n[Grep: TODO]", false, true,
			[]parser.ParsedToolCall{
				{ToolName: "Read", Category: "Read"},
				{ToolName: "Grep", Category: "Grep"},
			},
		},
		{
			"tool_use with id and input",
			`[{"type":"tool_use","id":"toolu_123","name":"Read","input":{"file_path":"main.go"}}]`,
			"[Read: main.go]", false, true,
			[]parser.ParsedToolCall{{ToolUseID: "toolu_123", ToolName: "Read", Category: "Read", InputJSON: `{"file_path":"main.go"}`}},
		},
		{
			"Skill tool extracts skill_name",
			`[{"type":"tool_use","id":"toolu_456","name":"Skill","input":{"skill":"superpowers:brainstorming"}}]`,
			"[Skill: superpowers:brainstorming]", false, true,
			[]parser.ParsedToolCall{{ToolUseID: "toolu_456", ToolName: "Skill", Category: "Tool", InputJSON: `{"skill":"superpowers:brainstorming"}`, SkillName: "superpowers:brainstorming"}},
		},
		{
			"Amp skill tool extracts skill_name",
			`[{"type":"tool_use","id":"toolu_789","name":"skill","input":{"name":"frontend-design"}}]`,
			"[Skill: frontend-design]", false, true,
			[]parser.ParsedToolCall{{ToolUseID: "toolu_789", ToolName: "skill", Category: "Tool", InputJSON: `{"name":"frontend-design"}`, SkillName: "frontend-design"}},
		},
		{
			"Amp skill tool supports legacy input.skill",
			`[{"type":"tool_use","id":"toolu_790","name":"skill","input":{"skill":"legacy-skill"}}]`,
			"[Skill: legacy-skill]", false, true,
			[]parser.ParsedToolCall{{ToolUseID: "toolu_790", ToolName: "skill", Category: "Tool", InputJSON: `{"skill":"legacy-skill"}`, SkillName: "legacy-skill"}},
		},
		{
			"Amp skill tool falls back to input.name when input.skill is empty",
			`[{"type":"tool_use","id":"toolu_791","name":"skill","input":{"skill":"","name":"frontend-design"}}]`,
			"[Skill: frontend-design]", false, true,
			[]parser.ParsedToolCall{{ToolUseID: "toolu_791", ToolName: "skill", Category: "Tool", InputJSON: `{"skill":"","name":"frontend-design"}`, SkillName: "frontend-design"}},
		},
		{
			"tool_use with empty name",
			`[{"type":"tool_use","name":"","input":{}}]`,
			"[Tool: ]", false, true, nil,
		},
		{
			"empty array",
			`[]`,
			"", false, false, nil,
		},
		{
			"unknown and empty blocks ignored",
			`[{"type":"unknown","value":"x"},{"type":"text","text":""},{"type":"thinking","thinking":""}]`,
			"", false, false, nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := gjson.Parse(tt.json)
			text, _, _, hasThinking, hasToolUse, tcs, _ := parser.ExtractTextContent(t.Context(), result)
			assert.Equal(t, tt.wantText, text, "text")
			assert.Equal(t, tt.wantThink, hasThinking, "hasThinking")
			assert.Equal(t, tt.wantToolUse, hasToolUse, "hasToolUse")
			parsertest.AssertToolCalls(t, tcs, tt.wantToolCalls)
		})
	}
}

func TestHostedSkillInferenceKeepsNamesLexical(t *testing.T) {
	parsertest.CheckHostedSkillNames(t, func(ctx context.Context, path string) string {
		_, _, _, _, _, calls, _ := parser.ExtractTextContent(ctx, gjson.Parse(
			`[{"type":"tool_use","id":"call-1","name":"Read","input":{"file_path":`+strconv.Quote(path)+`}}]`,
		))
		require.Len(t, calls, 1)
		return calls[0].SkillName
	})
}

func TestInferSkillNameValidatesReadToolPaths(t *testing.T) {
	parsertest.CheckSkillReadPaths(t, func(ctx context.Context, input string) string {
		return parser.InferToolSkillName(ctx, "Read", input)
	})
}
