package tau

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzTau = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentTau,
	Path:       "project-a/7f43089ed2b74b6797cc8fb13d5cac03.jsonl",
	Seeds: []fuzztest.Seed{
		{File: "tau/issue-session.jsonl", Want: "add ruff ty to pyproject.toml"},
	},
}

func FuzzProviderTau(f *testing.F) { fuzztest.Run(f, fuzzTau) }
