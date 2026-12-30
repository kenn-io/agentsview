package workbuddy

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzWorkBuddy = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentWorkBuddy,
	Path:       "app/" + fuzztest.SessionID + ".jsonl",
	Seeds: []fuzztest.Seed{
		{File: "workbuddy/session.jsonl", Want: "Check which directory uses the most disk"},
	},
}

func FuzzProviderWorkBuddy(f *testing.F) { fuzztest.Run(f, fuzzWorkBuddy) }
