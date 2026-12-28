package openclaude

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzOpenClaude = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentOpenClaude,
	Path:       "-home-user-code-app/" + fuzztest.SessionID + ".jsonl",
	Seeds: []fuzztest.Seed{
		{File: "claude/valid_session.jsonl", Want: "Fix the login bug"},
		{File: "claude/tool_call_pending.jsonl", Want: "Read auth.ts"},
	},
}

func FuzzProviderOpenClaude(f *testing.F) { fuzztest.Run(f, fuzzOpenClaude) }
