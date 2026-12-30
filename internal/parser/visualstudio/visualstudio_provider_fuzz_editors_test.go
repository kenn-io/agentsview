package visualstudio

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzVSCopilot = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentVSCopilot,
	Path:       "20260611T145205_d9b231f1_VSGitHubCopilot_traces.jsonl",
	Seeds: []fuzztest.Seed{
		{File: "visualstudio-copilot/chat_turn.jsonl", Want: "Inspect the project and run tests."},
		{File: "visualstudio-copilot/tool_span.jsonl", Want: "make lint"},
	},
}

func FuzzProviderVisualStudioCopilot(f *testing.F) { fuzztest.Run(f, fuzzVSCopilot) }
