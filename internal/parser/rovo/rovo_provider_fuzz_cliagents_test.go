package rovo

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzRovo = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentRovo,
	Path:       rovoFixtureID + "/" + rovoSessionFile,
	Seeds: []fuzztest.Seed{
		{File: "data-version-corpus/rovo/" + rovoFixtureID + "/" + rovoSessionFile, Want: "Add a retry limit to fetchWithRetry"},
	},
}

func FuzzProviderRovo(f *testing.F) { fuzztest.Run(f, fuzzRovo) }
