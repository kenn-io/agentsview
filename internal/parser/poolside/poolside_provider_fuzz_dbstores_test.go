package poolside

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzPoolside = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentPoolside,
	Path:       "trajectories/trajectory-standalone_0e4ba1a2-6f43-4c47-9c35-4d1f2c3b8a10.ndjson",
	Seeds: []fuzztest.Seed{
		{File: "poolside/trajectory.ndjson", Want: "Read the config file"},
		{File: "poolside/simple.ndjson", Want: "Hello, can you help me?"},
	},
}

func FuzzProviderPoolside(f *testing.F) { fuzztest.Run(f, fuzzPoolside) }
