package claude

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzClaude = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentClaude,
	Path:       "-home-user-code-app/0e4ba1a2-6f43-4c47-9c35-4d1f2c3b8a10.jsonl",
	Seeds: []fuzztest.Seed{
		{File: "claude/valid_session.jsonl", Want: "Fix the login bug"},
		{File: "claude/tool_call_pending.jsonl", Want: "Read auth.ts"},
	},
}

func FuzzProviderClaude(f *testing.F) { fuzztest.Run(f, fuzzClaude) }
