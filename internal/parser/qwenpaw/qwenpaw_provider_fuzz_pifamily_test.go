package qwenpaw

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzQwenPaw = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentQwenPaw,
	Path:       "default/sessions/default_1700000000000.json",
	Seeds: []fuzztest.Seed{
		{File: "qwenpaw/default/sessions/default_1700000000000.json", Want: "QwenPaw 的默认会话布局长什么样？"},
		{File: "qwenpaw/default/sessions/main_main.json", Want: "读一下 NOTES.md 的内容"},
	},
}

func FuzzProviderQwenPaw(f *testing.F) { fuzztest.Run(f, fuzzQwenPaw) }
