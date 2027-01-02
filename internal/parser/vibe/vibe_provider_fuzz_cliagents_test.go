package vibe

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzVibe = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentVibe,
	Path:       "session_20260613_100000_abc123de/messages.jsonl",
	Companions: map[string]string{
		"session_20260613_100000_abc123de/meta.json": `{"session_id":"abc123de-0000-0000-0000-000000000000","start_time":"2026-06-13T10:00:00Z","end_time":"2026-06-13T10:05:00Z","model":"mistral-medium-3.5","environment":{"working_directory":"/home/user/code/app"}}`,
	},
	Seeds: []fuzztest.Seed{
		{File: "vibe/session_basic/messages.jsonl", Want: "Create a Python function to sort a list"},
		{File: "vibe/session_with_tools/messages.jsonl", Want: "Read the README file"},
	},
}

func FuzzProviderVibe(f *testing.F) { fuzztest.Run(f, fuzzVibe) }
