package evener

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

// The header's session_id must match the file name.
var fuzzEvener = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentEvener,
	Path:       "projects/app/sessions/session.transcript.jsonl",
	Companions: map[string]string{
		"projects/app/sessions/session.meta.json": `{"id":"session","name":"Working directory"}`,
	},
	Seeds: []fuzztest.Seed{
		{File: "evener/session.transcript.jsonl", Want: "Print the working directory"},
	},
}

func FuzzProviderEvener(f *testing.F) { fuzztest.Run(f, fuzzEvener) }
