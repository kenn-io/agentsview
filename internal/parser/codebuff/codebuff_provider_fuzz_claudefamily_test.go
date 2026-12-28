package codebuff

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

// No run-state.json companion: its agentType is what turns a session
// into Freebuff, which would fail the agent invariant by design.
var fuzzCodebuff = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentCodebuff,
	Path:       "app/chats/2026-07-15T20-01-32.065Z/chat-messages.json",
	Seeds: []fuzztest.Seed{
		{File: "codebuff/chat-messages.json", Want: "Add input validation to the signup form"},
	},
}

func FuzzProviderCodebuff(f *testing.F) { fuzztest.Run(f, fuzzCodebuff) }
