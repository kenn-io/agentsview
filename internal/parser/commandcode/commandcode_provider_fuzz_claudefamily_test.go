package commandcode

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzCommandCode = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentCommandCode,
	Path:       "home-user-code-app/" + fuzztest.SessionID + ".jsonl",
	Seeds: []fuzztest.Seed{
		{File: "commandcode/v2_session.jsonl", Want: "Inspect the server logs for startup errors"},
		{File: "commandcode/v3_session.jsonl", Want: "Find why the build is slow"},
	},
}

func FuzzProviderCommandCode(f *testing.F) { fuzztest.Run(f, fuzzCommandCode) }
