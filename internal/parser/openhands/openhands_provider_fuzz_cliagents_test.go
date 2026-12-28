package openhands

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzOpenHands = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentOpenHands,
	Path:       "4c1b2f0e7d1a4f6b9a332b8f6e1d0a00/events/event-00000.json",
	Companions: map[string]string{
		"4c1b2f0e7d1a4f6b9a332b8f6e1d0a00/base_state.json": `{"id":"4c1b2f0e-7d1a-4f6b-9a33-2b8f6e1d0a00","agent":{"llm":{"model":"claude-sonnet-4-6"}}}`,
	},
	Seeds: []fuzztest.Seed{
		{File: "openhands/event_user_message.json", Want: "Find why the health check endpoint returns 500"},
		{File: "openhands/event_terminal_action.json", Want: "tail -n 40 /home/user/code/app/logs/server.log"},
	},
}

func FuzzProviderOpenHands(f *testing.F) { fuzztest.Run(f, fuzzOpenHands) }
