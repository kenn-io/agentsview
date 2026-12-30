package zencoder

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzZencoder = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentZencoder,
	Path:       "abc-123.jsonl",
	Seeds: []fuzztest.Seed{
		{File: "zencoder/session_basic.jsonl", Want: "Fix the off-by-one error in pagination."},
		{File: "zencoder/session_tools.jsonl", Want: "Read the pagination helper."},
	},
}

func FuzzProviderZencoder(f *testing.F) { fuzztest.Run(f, fuzzZencoder) }
