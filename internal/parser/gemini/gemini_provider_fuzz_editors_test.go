package gemini

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzGemini = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentGemini,
	Path:       "tmp/app/chats/session-2024-01-01T10-00-0e4ba1a2.json",
	Seeds: []fuzztest.Seed{
		{File: "gemini/standard_session.json", Want: "Fix the login bug"},
		{File: "gemini/tool_calls_with_results.json", Want: "Read the planning doc"},
	},
}

func FuzzProviderGemini(f *testing.F) { fuzztest.Run(f, fuzzGemini) }
