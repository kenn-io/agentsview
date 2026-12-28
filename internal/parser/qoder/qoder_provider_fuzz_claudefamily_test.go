package qoder

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzQoder = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentQoder,
	Path:       "-home-user-code-app/" + fuzztest.SessionID + ".jsonl",
	Seeds: []fuzztest.Seed{
		{File: "qoder/session.jsonl", Want: "Rename the config loader"},
		{File: "claude/valid_session.jsonl", Want: "Fix the login bug"},
	},
}

func FuzzProviderQoder(f *testing.F) { fuzztest.Run(f, fuzzQoder) }
