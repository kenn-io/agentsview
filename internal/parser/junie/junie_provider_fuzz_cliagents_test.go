package junie

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzJunie = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentJunie,
	Path:       "session-260101-120000-abcd/events.jsonl",
	Companions: map[string]string{
		"index.jsonl": `{"sessionId":"session-260101-120000-abcd","createdAt":1704067200000,"updatedAt":1704067207000,"projectDir":"/home/user/code/app","taskName":"Signup validation","status":"completed"}` + "\n",
	},
	Seeds: []fuzztest.Seed{
		{File: "junie/events.jsonl", Want: "Add input validation to the signup form"},
	},
}

func FuzzProviderJunie(f *testing.F) { fuzztest.Run(f, fuzzJunie) }
