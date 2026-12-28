package grok

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzGrok = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentGrok,
	Path:       "%2Fhome%2Fuser%2Fcode%2Fapp/019f6000-0000-7000-8000-000000000001/chat_history.jsonl",
	Companions: map[string]string{
		"%2Fhome%2Fuser%2Fcode%2Fapp/019f6000-0000-7000-8000-000000000001/summary.json": `{"info":{"id":"019f6000-0000-7000-8000-000000000001","cwd":"/home/user/code/app"},"created_at":"2026-07-18T10:00:00Z","updated_at":"2026-07-18T10:30:00Z","current_model_id":"grok-4.5"}`,
	},
	Seeds: []fuzztest.Seed{
		{
			File: "grok-build/current/%2Fworkspace%2Fgrok-worktrees%2Fparser-audit/019f6000-0000-7000-8000-000000000001/chat_history.jsonl",
			Want: "Review parser compatibility",
		},
		{
			File: "grok-build/legacy/%2Fworkspace%2Fagentsview/019f6000-0000-7000-8000-000000000002/chat_history.jsonl",
			Want: "Check the old format",
		},
	},
}

func FuzzProviderGrok(f *testing.F) { fuzztest.Run(f, fuzzGrok) }
