package cline

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzCline = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentCline,
	Path:       "data/sessions/1789000000000_abcde/1789000000000_abcde.messages.json",
	Companions: map[string]string{
		"data/sessions/1789000000000_abcde/1789000000000_abcde.json": `{"version":1,` +
			`"session_id":"1789000000000_abcde","source":"cli",` +
			`"started_at":"2026-09-10T10:00:00.000Z","ended_at":"2026-09-10T10:05:00.000Z",` +
			`"status":"completed","model":"deepseek/deepseek-v4-flash",` +
			`"cwd":"/home/user/code/app","prompt":"Fuzz prompt",` +
			`"metadata":{"title":"Fuzz prompt"}}`,
	},
	Seeds: []fuzztest.Seed{
		{File: "cline/sample_session/sample_session.messages.json", Want: "Reading the spectrometer optics file..."},
		{File: "cline/command_error.messages.json", Want: "error: missing DATABASE_URL"},
	},
}

func FuzzProviderCline(f *testing.F) { fuzztest.Run(f, fuzzCline) }
