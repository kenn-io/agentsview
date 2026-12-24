package codex

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzCodex = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentCodex,
	Path:       "2024/01/01/rollout-2024-01-01T10-00-00-0e4ba1a2-6f43-4c47-9c35-4d1f2c3b8a10.jsonl",
	Seeds: []fuzztest.Seed{
		{File: "codex/standard_session.jsonl", Want: "Add rate limiting"},
		{File: "codex/function_calls.jsonl", Want: "Run the tests"},
	},
}

func FuzzProviderCodex(f *testing.F) { fuzztest.Run(f, fuzzCodex) }
