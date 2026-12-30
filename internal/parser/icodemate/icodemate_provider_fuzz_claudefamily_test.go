package icodemate

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

// IcodeMate has two storage families. This target drives the terminal
// CLI's Claude-format projects root; the VS Code extension's OpenCode
// storage shares the OpenCode format parser.
var fuzzIcodemate = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentIcodemate,
	Path:       "app/" + fuzztest.SessionID + ".jsonl",
	Seeds: []fuzztest.Seed{
		{File: "claude/valid_session.jsonl", Want: "Fix the login bug"},
		{File: "claude/tool_call_pending.jsonl", Want: "Read auth.ts"},
	},
}

func FuzzProviderIcodeMate(f *testing.F) { fuzztest.Run(f, fuzzIcodemate) }
