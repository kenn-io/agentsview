package deepseektui

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzDeepSeekTUI = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentDeepSeekTUI,
	Path:       "session_fuzz.json",
	Seeds: []fuzztest.Seed{
		{File: "deepseek-tui/session_tools.json", Want: "Read main.go and tell me what it does"},
		{File: "deepseek-tui/session_basic.json", Want: "Inspect the server logs"},
	},
}

func FuzzProviderDeepSeekTUI(f *testing.F) { fuzztest.Run(f, fuzzDeepSeekTUI) }
