package qwen

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzQwen = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentQwen,
	Path:       "-home-user-code-app/chats/" + fuzztest.SessionID + ".jsonl",
	Seeds: []fuzztest.Seed{
		{File: "qwen/session.jsonl", Want: "Find the failing test in the parser"},
	},
}

func FuzzProviderQwen(f *testing.F) { fuzztest.Run(f, fuzzQwen) }
