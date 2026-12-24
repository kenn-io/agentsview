package amp

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzAmp = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentAmp,
	Path:       "T-019ca26f-aaaa-bbbb-cccc-dddddddddddd.json",
	Seeds: []fuzztest.Seed{
		{File: "amp/thread_basic.json", Want: "Add a created_at column to the users table."},
		{File: "amp/thread_tools.json", Want: "Read main.go and tell me what it does."},
	},
}

func FuzzProviderAmp(f *testing.F) { fuzztest.Run(f, fuzzAmp) }
