package copilot

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzCopilot = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentCopilot,
	Path:       "session-state/" + fuzztest.SessionID + "/events.jsonl",
	Seeds: []fuzztest.Seed{
		{File: "copilot/basic.jsonl", Want: "Fix the login bug"},
		{File: "copilot/tool_calls.jsonl", Want: "The config file contains a key-value pair."},
	},
}

func FuzzProviderCopilot(f *testing.F) { fuzztest.Run(f, fuzzCopilot) }
