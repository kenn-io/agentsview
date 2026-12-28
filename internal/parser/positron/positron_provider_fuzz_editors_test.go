package positron

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzPositron = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentPositron,
	Path:       "workspaceStorage/abc123/chatSessions/" + fuzztest.SessionID + ".json",
	Seeds: []fuzztest.Seed{
		{File: "positron/session.json", Want: "Help me reshape this data frame to long format"},
		{File: "positron/terminal_tool.json", Want: "Run the R unit tests"},
	},
}

func FuzzProviderPositron(f *testing.F) { fuzztest.Run(f, fuzzPositron) }
