package deepseekharness

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

// The header's id and cwd must match the session and project
// directories, so the path mirrors the fixture header.
var fuzzDeepSeekHarness = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentDeepSeekHarness,
	Path:       "--home-user-code-app--/session-1/session.jsonl",
	Seeds: []fuzztest.Seed{
		{File: "deepseek-harness/session.jsonl", Want: "Open notes.txt and summarize it"},
	},
}

func FuzzProviderDeepSeekHarness(f *testing.F) { fuzztest.Run(f, fuzzDeepSeekHarness) }
