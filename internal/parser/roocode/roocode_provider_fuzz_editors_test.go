package roocode

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzRooCode = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentRooCode,
	Path:       "tasks/" + fuzztest.SessionID + "/ui_messages.json",
	Companions: map[string]string{
		"tasks/" + fuzztest.SessionID + "/history_item.json": `{"id":"` +
			fuzztest.SessionID + `","number":1,"ts":1688836851000,` +
			`"task":"Fuzz task","tokensIn":1200,"tokensOut":80,"totalCost":0.002,` +
			`"workspace":"/home/user/code/app","mode":"code","status":"completed"}`,
	},
	Seeds: []fuzztest.Seed{
		{File: "roocode/ui_messages.json", Want: "I'll start by reading the form component."},
	},
}

func FuzzProviderRooCode(f *testing.F) { fuzztest.Run(f, fuzzRooCode) }
