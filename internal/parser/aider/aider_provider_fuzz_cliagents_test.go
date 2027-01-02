package aider

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzAider = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentAider,
	Path:       "app/.aider.chat.history.md",
	Seeds: []fuzztest.Seed{
		{File: "aider/myrepo/.aider.chat.history.md", Want: "add a retry to the webhook"},
	},
}

func FuzzProviderAider(f *testing.F) { fuzztest.Run(f, fuzzAider) }
