package cortex

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzCortex = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentCortex,
	Path:       "11111111-2222-3333-4444-555555555555.json",
	Seeds: []fuzztest.Seed{
		{File: "cortex/session_basic.json", Want: "Explain what the revenue query does"},
		{File: "cortex/session_tools.json", Want: "Read models/orders.sql"},
	},
}

func FuzzProviderCortex(f *testing.F) { fuzztest.Run(f, fuzzCortex) }
