package iflow

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzIflow = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentIflow,
	Path:       "app/session-" + fuzztest.SessionID + ".jsonl",
	Seeds: []fuzztest.Seed{
		{File: "iflow/session-small.jsonl", Want: "Show the version in the about page"},
		{File: "iflow/session-5de701fc-7454-4858-a249-95cac4fd3b51.jsonl", Want: "DOCKER_API_VERSION"},
	},
}

func FuzzProviderIFlow(f *testing.F) { fuzztest.Run(f, fuzzIflow) }
