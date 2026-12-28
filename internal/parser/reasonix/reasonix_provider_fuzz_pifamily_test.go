package reasonix

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/fuzztest"
)

var fuzzReasonix = fuzztest.Target{
	NewFactory: NewProviderFactory,
	Agent:      parser.AgentReasonix,
	Path:       "projects/app/sessions/session-1.jsonl",
	Companions: map[string]string{
		"projects/app/sessions/session-1.jsonl.meta": `{"id":"session-1",` +
			`"created_at":"2026-06-12T10:42:35Z","updated_at":"2026-06-12T10:58:03Z",` +
			`"workspace_root":"/home/user/code/app","topic_title":"Config summary"}`,
	},
	Seeds: []fuzztest.Seed{
		{File: "reasonix/session.jsonl", Want: "Read config.json and summarize it"},
	},
}

func FuzzProviderReasonix(f *testing.F) { fuzztest.Run(f, fuzzReasonix) }
