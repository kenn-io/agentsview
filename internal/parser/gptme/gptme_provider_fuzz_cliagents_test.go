package gptme

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzGptme = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentGptme,
	Path:       "2026-06-13-write-hello-world/conversation.jsonl",
	Seeds: []fuzztest.Seed{
		{File: "gptme/2026-06-13-write-hello-world/conversation.jsonl", Want: "Write a hello world program in Python."},
	},
}

func FuzzProviderGptme(f *testing.F) { fuzztest.Run(f, fuzzGptme) }
